package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
)

// storeWithMeta is an empty in-memory store that has its store meta, as the
// app gives every store.
func storeWithMeta(t *testing.T) *inmemory.Store {
	t.Helper()
	store := inmemory.New()
	if _, err := storage.EnsureStoreMeta(context.Background(), store, time.Now()); err != nil {
		t.Fatal(err)
	}
	return store
}

// A new row of an agent takes the store's next revision, in the transaction of
// the heartbeat, so that an agent deleted and enrolled again gets a revision
// above every one its old row had. A heartbeat of an existing row keeps the
// row's revision, purge request and what the agent reported applied, which
// Report owns. Without a store meta a new row is refused with
// storage.ErrNoStoreMeta, an ErrUnavailable, and nothing is written.
func TestHeartbeatNewAgentTakesNextRevision(t *testing.T) {
	ctx := context.Background()
	store := inmemory.New()
	svc := New(store, zerolog.Nop())
	poll := func(uptime int64) HeartbeatInput {
		t.Helper()
		a, err := model.NewAgentFrom(syncParams(uptime))
		if err != nil {
			t.Fatal(err)
		}
		return HeartbeatInput{Agent: a}
	}
	stored := func() *model.Agent {
		t.Helper()
		a, err := store.GetAgent(ctx, "agent-a")
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	if _, err := svc.Heartbeat(ctx, poll(100)); !errors.Is(err, storage.ErrNoStoreMeta) || !errors.Is(err, storage.ErrUnavailable) || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Heartbeat of a new agent without a store meta: %v, want ErrNoStoreMeta, an ErrUnavailable and no ErrNotFound", err)
	}
	if _, err := store.GetAgent(ctx, "agent-a"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("the refused heartbeat stored a row: %v", err)
	}

	meta, err := storage.EnsureStoreMeta(ctx, store, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := storage.BumpAgentRevision(ctx, store, "agent-other"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.Heartbeat(ctx, poll(100)); err != nil {
		t.Fatal(err)
	}
	if got := stored(); got.Revision() != 3 || got.PurgeOrphans() {
		t.Fatalf("the new row has revision %d and purge %v, want the store's next, 3, and no purge", got.Revision(), got.PurgeOrphans())
	}

	// The control plane asks for a purge and changes the desired state, and
	// the agent reports what it applied.
	row := stored()
	row.SetPurgeOrphans(true)
	appliedAt := time.Unix(5000, 0)
	row.SetAppliedRevision(4)
	row.SetAppliedStoreID(meta.ID())
	row.SetAppliedAt(appliedAt)
	if err := store.UpsertAgent(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := storage.BumpAgentRevision(ctx, store, "agent-a"); err != nil {
		t.Fatal(err)
	}
	next := poll(130)
	next.Agent.SetRevision(1)
	next.Agent.SetAppliedRevision(9)
	next.Agent.SetAppliedStoreID("another-store")
	if _, err := svc.Heartbeat(ctx, next); err != nil {
		t.Fatal(err)
	}
	got := stored()
	if got.Revision() != 4 || !got.PurgeOrphans() {
		t.Fatalf("the heartbeat left revision %d and purge %v, want the row's 4 and true", got.Revision(), got.PurgeOrphans())
	}
	if got.AppliedRevision() != 4 || got.AppliedStoreID() != meta.ID() || !got.AppliedAt().Equal(appliedAt) {
		t.Fatalf("the heartbeat left applied revision %d of store %q at %v, want the row's 4 of %q at %v",
			got.AppliedRevision(), got.AppliedStoreID(), got.AppliedAt(), meta.ID(), appliedAt)
	}
	if got.UptimeSeconds() != 130 {
		t.Fatalf("the heartbeat stored uptime %d, want the poll's 130", got.UptimeSeconds())
	}

	if _, err := svc.Delete(ctx, "agent-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Heartbeat(ctx, poll(5)); err != nil {
		t.Fatal(err)
	}
	if got := stored(); got.Revision() != 5 || got.PurgeOrphans() || got.AppliedRevision() != 0 {
		t.Fatalf("the row of the agent enrolled again has revision %d, purge %v and applied revision %d, want the store's next, 5, no purge and none applied",
			got.Revision(), got.PurgeOrphans(), got.AppliedRevision())
	}
}

// New agents that heartbeat at once each take a revision of their own: N new
// rows written in parallel hold N distinct revisions, 1 to N, and the store
// meta's revision is N.
func TestConcurrentNewAgentsTakeDistinctRevisions(t *testing.T) {
	const agents = 32
	ctx := context.Background()
	store := storeWithMeta(t)
	svc := New(store, zerolog.Nop())
	var wg sync.WaitGroup
	errs := make(chan error, agents)
	for i := range agents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := syncParams(1)
			p.ID = fmt.Sprintf("agent-%02d", i)
			a, err := model.NewAgentFrom(p)
			if err == nil {
				_, err = svc.Heartbeat(ctx, HeartbeatInput{Agent: a})
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	seen := make(map[uint64]string, agents)
	for i := range agents {
		id := fmt.Sprintf("agent-%02d", i)
		a, err := store.GetAgent(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if other, dup := seen[a.Revision()]; dup {
			t.Fatalf("%s and %s hold the same revision %d", id, other, a.Revision())
		}
		if a.Revision() < 1 || a.Revision() > agents {
			t.Fatalf("%s holds revision %d, want one of 1 to %d", id, a.Revision(), agents)
		}
		seen[a.Revision()] = id
	}
	meta, err := store.GetStoreMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Revision() != agents {
		t.Fatalf("the store meta holds revision %d, want %d", meta.Revision(), agents)
	}
}

// A heartbeat sets the time by which the agent's next one is due: the poll's
// time plus the heartbeat the service expects (WithHeartbeat), so that the
// lifecycle runner looks at an agent only once it is due. Without one the
// stale time stays unset, and the runner looks at the agent at every tick.
func TestHeartbeatSetsTheStaleTime(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		opts      []Option
		heartbeat time.Duration
	}{
		{"with a heartbeat", []Option{WithHeartbeat(30 * time.Second)}, 30 * time.Second},
		{"without one", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := storeWithMeta(t)
			a, err := model.NewAgentFrom(syncParams(1))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := New(store, zerolog.Nop(), tc.opts...).Heartbeat(ctx, HeartbeatInput{Agent: a}); err != nil {
				t.Fatal(err)
			}
			got, err := store.GetAgent(ctx, a.ID())
			if err != nil {
				t.Fatal(err)
			}
			want := time.Time{}
			if tc.heartbeat > 0 {
				want = got.LastSeenAt().Add(tc.heartbeat)
			}
			if !got.StaleAt().Equal(want) {
				t.Fatalf("stale at %v, last seen %v, want %v", got.StaleAt(), got.LastSeenAt(), want)
			}
		})
	}
}

// Delete drops the tasks the agent reported, orphans included, with its row, and
// leaves the tasks of other agents.
func TestDeleteDropsReportedTasks(t *testing.T) {
	ctx := context.Background()
	store := storeWithMeta(t)
	svc := New(store, zerolog.Nop())
	a, err := model.NewAgentFrom(syncParams(100))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Heartbeat(ctx, HeartbeatInput{Agent: a}); err != nil {
		t.Fatal(err)
	}
	for _, task := range []struct{ agent, name, store string }{
		{"agent-a", "own", "store-1"}, {"agent-a", "orphan", "store-2"}, {"agent-b", "own", "store-1"},
	} {
		row, err := model.NewAgentTask(task.agent, task.name, "uid", 1, task.store, nil, "", time.Unix(2000, 0), time.Unix(1000, 0))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertAgentTask(ctx, row); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := svc.Delete(ctx, "agent-a"); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ListAgentTasks(ctx, "agent-a"); err != nil || len(got) != 0 {
		t.Fatalf("tasks of the deleted agent: %v, %v, want none", got, err)
	}
	if got, err := store.ListAgentTasks(ctx, "agent-b"); err != nil || len(got) != 1 {
		t.Fatalf("tasks of another agent: %v, %v, want its one", got, err)
	}
}
