package agent

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/rs/zerolog"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
)

// pollParams is what agent-a reports in a poll at the given uptime.
func pollParams(uptime int64) model.AgentParams {
	return model.AgentParams{
		ID:            "agent-a",
		Name:          "Agent A",
		UptimeSeconds: uptime,
		Capabilities: []model.RunnerCapability{{
			Name:      "subprocess",
			Labels:    map[string]string{"zone": "eu"},
			Workloads: []model.GroupVersionKind{{Group: "solti.io", Version: "v1", Kind: "Subprocess"}},
		}},
	}
}

// Heartbeat says what a poll changed in the stored row: whether a field
// operators watch differs (Visible), and whether the agent reconnected
// (Reconnected): it is new, was not active, or reports less uptime than before.
func TestHeartbeatReportsWhatThePollChanged(t *testing.T) {
	setStatus := func(s enum.AgentStatus) func(*testing.T, *inmemory.Store, *Service) {
		return func(t *testing.T, store *inmemory.Store, _ *Service) {
			t.Helper()
			ag, err := store.GetAgent(context.Background(), "agent-a")
			if err != nil {
				t.Fatal(err)
			}
			ag.MarkStatus(s)
			if err = store.UpsertAgent(context.Background(), ag); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		stored bool                                        // the agent has a row before the poll
		before func(*testing.T, *inmemory.Store, *Service) // changes the row
		poll   func(*model.AgentParams)                    // changes the poll, which is pollParams(130) otherwise
		labels map[string]string                           // labels the poll carries itself
		keeps  map[string]string                           // labels the row has afterwards
		want   UpsertResult
	}{
		{name: "new agent", want: UpsertResult{Visible: true, Reconnected: true}},
		{name: "heartbeat", stored: true},
		{name: "heartbeat at the same uptime", stored: true, poll: func(p *model.AgentParams) { p.UptimeSeconds = 100 }},
		{name: "operator labels survive a heartbeat", stored: true, before: func(t *testing.T, _ *inmemory.Store, svc *Service) {
			t.Helper()
			if _, err := svc.PatchLabels(context.Background(), PatchLabels{ID: "agent-a", Labels: map[string]string{"env": "prod"}}); err != nil {
				t.Fatal(err)
			}
		}, keeps: map[string]string{"env": "prod"}},
		{name: "name", stored: true, poll: func(p *model.AgentParams) { p.Name = "Renamed" }, want: UpsertResult{Visible: true}},
		{name: "runner added", stored: true, poll: func(p *model.AgentParams) {
			p.Capabilities = append(p.Capabilities, model.RunnerCapability{Name: "container"})
		}, want: UpsertResult{Visible: true}},
		{name: "runner label", stored: true, poll: func(p *model.AgentParams) { p.Capabilities[0].Labels["zone"] = "us" }, want: UpsertResult{Visible: true}},
		{name: "runner workload", stored: true, poll: func(p *model.AgentParams) { p.Capabilities[0].Workloads[0].Kind = "Wasm" }, want: UpsertResult{Visible: true}},
		{name: "label the poll carries", stored: true, labels: map[string]string{"zone": "eu"}, want: UpsertResult{Visible: true}},
		{name: "inactive agent polls", stored: true, before: setStatus(enum.AgentStatusInactive), want: UpsertResult{Visible: true, Reconnected: true}},
		{name: "disconnected agent polls", stored: true, before: setStatus(enum.AgentStatusDisconnected), want: UpsertResult{Visible: true, Reconnected: true}},
		{name: "agent restarted", stored: true, poll: func(p *model.AgentParams) { p.UptimeSeconds = 5 }, want: UpsertResult{Reconnected: true}},
		{name: "agent returns after lifecycle deleted it", stored: true, before: func(t *testing.T, store *inmemory.Store, _ *Service) {
			t.Helper()
			if err := store.DeleteAgent(context.Background(), "agent-a"); err != nil {
				t.Fatal(err)
			}
		}, want: UpsertResult{Visible: true, Reconnected: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := storeWithMeta(t)
			svc := New(store, zerolog.New(io.Discard))
			if tc.stored {
				first, err := model.NewAgentFrom(pollParams(100))
				if err != nil {
					t.Fatal(err)
				}
				if _, err = svc.Heartbeat(ctx, HeartbeatInput{Agent: first}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.before != nil {
				tc.before(t, store, svc)
			}

			p := pollParams(130)
			if tc.poll != nil {
				tc.poll(&p)
			}
			next, err := model.NewAgentFrom(p)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.labels {
				next.LabelAdd(k, v)
			}
			got, err := svc.Heartbeat(ctx, HeartbeatInput{Agent: next})
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("Heartbeat = %+v, want %+v", got, tc.want)
			}

			// What the poll reported is stored, whether or not it shows.
			stored, err := store.GetAgent(ctx, "agent-a")
			if err != nil {
				t.Fatal(err)
			}
			if stored.UptimeSeconds() != p.UptimeSeconds || stored.LastSeenAt().Before(next.LastSeenAt()) {
				t.Fatalf("stored uptime %d, last seen %v, want those of the poll: %d, %v", stored.UptimeSeconds(), stored.LastSeenAt(), p.UptimeSeconds, next.LastSeenAt())
			}
			for k, v := range tc.keeps {
				if got, ok := stored.Label(k); !ok || got != v {
					t.Fatalf("label %s=%q of the row lost: %v", k, v, stored.LabelsAll())
				}
			}
		})
	}
}

// failingStore fails every transaction.
type failingStore struct {
	storage.Storage
	err error
}

func (f failingStore) WithTx(context.Context, func(storage.Storage) error) error { return f.err }

// A heartbeat that does not reach the store reports nothing, so that nobody
// sends a pulse for a row that was not written.
func TestHeartbeatFailureReportsNothing(t *testing.T) {
	ctx := context.Background()
	if got, err := New(inmemory.New(), zerolog.Nop()).Heartbeat(ctx, HeartbeatInput{}); !errors.Is(err, storage.ErrInvalidArgument) || got != (UpsertResult{}) {
		t.Fatalf("Heartbeat without an agent = %+v, %v, want nothing and ErrInvalidArgument", got, err)
	}
	a, err := model.NewAgentFrom(pollParams(100))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(failingStore{Storage: inmemory.New(), err: storage.ErrUnavailable}, zerolog.Nop())
	if got, err := svc.Heartbeat(ctx, HeartbeatInput{Agent: a}); !errors.Is(err, storage.ErrUnavailable) || got != (UpsertResult{}) {
		t.Fatalf("Heartbeat with the store down = %+v, %v, want nothing and ErrUnavailable", got, err)
	}
}

// failingUpsert runs transactions on the store it wraps, but fails the write of the
// agent inside them: by then the callback has worked out what the poll changed,
// and has the result in hand.
type failingUpsert struct {
	storage.Storage
	err    error
	writes int // the agent writes that failed
}

func (f *failingUpsert) WithTx(ctx context.Context, fn func(storage.Storage) error) error {
	return f.Storage.WithTx(ctx, func(tx storage.Storage) error {
		return fn(failingTx{Storage: tx, failed: f})
	})
}

type failingTx struct {
	storage.Storage
	failed *failingUpsert
}

func (f failingTx) UpsertAgent(context.Context, *model.Agent) error {
	f.failed.writes++
	return f.failed.err
}

// A heartbeat whose agent write fails inside the transaction reports nothing,
// though the callback had found that the poll changed something before the
// write: that a new agent is visible and reconnected, that a renamed one is
// visible. The row is not stored.
func TestHeartbeatFailureInsideTheTransactionReportsNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored bool // the agent has a row before the poll
		poll   func(*model.AgentParams)
	}{
		{name: "new agent"},
		{name: "renamed agent", stored: true, poll: func(p *model.AgentParams) { p.Name = "Renamed" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := storeWithMeta(t)
			if tc.stored {
				first, err := model.NewAgentFrom(pollParams(100))
				if err != nil {
					t.Fatal(err)
				}
				if _, err = New(store, zerolog.Nop()).Heartbeat(ctx, HeartbeatInput{Agent: first}); err != nil {
					t.Fatal(err)
				}
			}
			p := pollParams(130)
			if tc.poll != nil {
				tc.poll(&p)
			}
			next, err := model.NewAgentFrom(p)
			if err != nil {
				t.Fatal(err)
			}
			failing := &failingUpsert{Storage: store, err: storage.ErrUnavailable}

			got, err := New(failing, zerolog.Nop()).Heartbeat(ctx, HeartbeatInput{Agent: next})

			if failing.writes != 1 {
				t.Fatalf("the agent write failed %d times, want once: the callback must reach it", failing.writes)
			}
			if !errors.Is(err, storage.ErrUnavailable) || got != (UpsertResult{}) {
				t.Fatalf("Heartbeat = %+v, %v, want nothing and ErrUnavailable", got, err)
			}
			stored, err := store.GetAgent(ctx, "agent-a")
			switch {
			case tc.stored && (err != nil || stored.UptimeSeconds() != 100):
				t.Fatalf("the failed heartbeat changed the stored row: %v", err)
			case !tc.stored && !errors.Is(err, storage.ErrNotFound):
				t.Fatalf("the failed heartbeat stored a row: %v", err)
			}
		})
	}
}
