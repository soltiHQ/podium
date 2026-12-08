package agent

import (
	"context"
	"errors"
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
// the upsert, so that an agent deleted and enrolled again gets a revision above
// every one its old row had. A sync of an existing row keeps the row's revision
// and purge request, and stores the applied revision, store and time it
// reports. Without a store meta a new row is refused with
// storage.ErrNoStoreMeta, an ErrUnavailable, and nothing is written.
func TestUpsertNewAgentTakesNextRevision(t *testing.T) {
	ctx := context.Background()
	store := inmemory.New()
	svc := New(store, zerolog.Nop())
	sync := func(uptime int64) *model.Agent {
		t.Helper()
		a, err := model.NewAgentFrom(syncParams(uptime))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	stored := func() *model.Agent {
		t.Helper()
		a, err := store.GetAgent(ctx, "agent-a")
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	if _, err := svc.Upsert(ctx, sync(100)); !errors.Is(err, storage.ErrNoStoreMeta) || !errors.Is(err, storage.ErrUnavailable) || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Upsert of a new agent without a store meta: %v, want ErrNoStoreMeta, an ErrUnavailable and no ErrNotFound", err)
	}
	if _, err := store.GetAgent(ctx, "agent-a"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("the refused upsert stored a row: %v", err)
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
	if _, err := svc.Upsert(ctx, sync(100)); err != nil {
		t.Fatal(err)
	}
	if got := stored(); got.Revision() != 3 || got.PurgeOrphans() {
		t.Fatalf("the new row has revision %d and purge %v, want the store's next, 3, and no purge", got.Revision(), got.PurgeOrphans())
	}

	// The control plane asks for a purge and changes the desired state.
	row := stored()
	row.SetPurgeOrphans(true)
	if err := store.UpsertAgent(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := storage.BumpAgentRevision(ctx, store, "agent-a"); err != nil {
		t.Fatal(err)
	}
	next := sync(130)
	next.SetRevision(1)
	appliedAt := time.Unix(5000, 0)
	next.SetAppliedRevision(4)
	next.SetAppliedStoreID(meta.ID())
	next.SetAppliedAt(appliedAt)
	if _, err := svc.Upsert(ctx, next); err != nil {
		t.Fatal(err)
	}
	got := stored()
	if got.Revision() != 4 || !got.PurgeOrphans() {
		t.Fatalf("the sync left revision %d and purge %v, want the row's 4 and true", got.Revision(), got.PurgeOrphans())
	}
	if got.AppliedRevision() != 4 || got.AppliedStoreID() != meta.ID() || !got.AppliedAt().Equal(appliedAt) {
		t.Fatalf("the sync stored applied revision %d of store %q at %v, want the reported 4 of %q at %v",
			got.AppliedRevision(), got.AppliedStoreID(), got.AppliedAt(), meta.ID(), appliedAt)
	}

	if _, err := svc.Delete(ctx, "agent-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Upsert(ctx, sync(5)); err != nil {
		t.Fatal(err)
	}
	if got := stored(); got.Revision() != 5 || got.PurgeOrphans() {
		t.Fatalf("the row of the agent enrolled again has revision %d and purge %v, want the store's next, 5, and no purge", got.Revision(), got.PurgeOrphans())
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
	if _, err := svc.Upsert(ctx, a); err != nil {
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
