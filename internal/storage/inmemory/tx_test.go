package inmemory

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/changefeed"
	"github.com/soltiHQ/control-plane/internal/storage"
)

func TestWithTx_CommitOnSuccess(t *testing.T) {
	s := New()
	ctx := context.Background()

	err := s.WithTx(ctx, func(tx storage.Storage) error {
		return tx.UpsertAgent(ctx, mkAgent(t, "a1"))
	})
	requireNoErr(t, err)

	got, err := s.GetAgent(ctx, "a1")
	requireNoErr(t, err)
	if got.ID() != "a1" {
		t.Fatalf("id: want a1, got %s", got.ID())
	}
}

func TestWithTx_RollbackOnError(t *testing.T) {
	s := New()
	ctx := context.Background()

	boom := errors.New("boom")
	err := s.WithTx(ctx, func(tx storage.Storage) error {
		_ = tx.UpsertAgent(ctx, mkAgent(t, "a1"))
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("want boom, got %v", err)
	}
	if _, err := s.GetAgent(ctx, "a1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestWithTx_PreexistingDataSurvivesRollback(t *testing.T) {
	s := New()
	ctx := context.Background()
	requireNoErr(t, s.UpsertAgent(ctx, mkAgent(t, "existing")))

	_ = s.WithTx(ctx, func(tx storage.Storage) error {
		_ = tx.UpsertAgent(ctx, mkAgent(t, "new"))
		_ = tx.DeleteAgent(ctx, "existing")
		return errors.New("abort")
	})

	if _, err := s.GetAgent(ctx, "existing"); err != nil {
		t.Fatalf("existing lost: %v", err)
	}
	if _, err := s.GetAgent(ctx, "new"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("new leaked: %v", err)
	}
}

func TestWithTx_NestedCallsDoNotDeadlock(t *testing.T) {
	s := New()
	ctx := context.Background()

	err := s.WithTx(ctx, func(tx storage.Storage) error {
		return tx.WithTx(ctx, func(tx2 storage.Storage) error {
			return tx2.UpsertAgent(ctx, mkAgent(t, "nested"))
		})
	})
	requireNoErr(t, err)

	if _, err := s.GetAgent(ctx, "nested"); err != nil {
		t.Fatalf("nested agent missing: %v", err)
	}
}

// mkLogRecord returns a line of output of a task of the agent agentID, with the
// ID id, received at fixedNow.
func mkLogRecord(t *testing.T, id uint64, agentID string) *model.LogRecord {
	t.Helper()
	r, err := model.NewLogRecord(model.LogRecordParams{
		ID: id, AgentID: agentID, TaskName: "task", TaskUID: "uid-" + agentID,
		Kind: model.LogChunk, Line: []byte("line"), ReceivedAt: fixedNow(),
	})
	requireNoErr(t, err)
	return r
}

// TestMemoryStoreNotifiesAfterCommitOnly checks what a store tells its sink. A
// transaction that fails, or whose context ends, and a write that fails tell it
// nothing. A transaction that commits tells it once, after the commit, with the
// store's gate released, the keys of its writes, a nested transaction's
// included, each once: changefeed.RevKey of each agent it upserted and
// changefeed.LogsKey of each agent it appended log records of. UpsertAgent and
// AppendLogRecords outside a transaction tell it their keys; other writes, the
// delete of an agent included, tell it nothing.
func TestMemoryStoreNotifiesAfterCommitOnly(t *testing.T) {
	ctx := context.Background()
	var (
		s     *Store
		calls [][]string
	)
	// committed reports whether a read of agent a1 returns within five seconds,
	// as it does once the gate is released, and finds the agent.
	committed := func() bool {
		read := make(chan error, 1)
		go func() {
			_, err := s.GetAgent(ctx, "a1")
			read <- err
		}()
		select {
		case err := <-read:
			return err == nil
		case <-time.After(5 * time.Second):
			return false
		}
	}
	s = New(WithSink(func(keys ...string) {
		if !committed() {
			t.Errorf("the sink was told %q before the commit was visible, or with the gate held", keys)
		}
		calls = append(calls, slices.Sorted(slices.Values(keys)))
	}))

	boom := errors.New("boom")
	err := s.WithTx(ctx, func(tx storage.Storage) error {
		requireNoErr(t, tx.UpsertAgent(ctx, mkAgent(t, "a1")))
		requireNoErr(t, tx.AppendLogRecords(ctx, []*model.LogRecord{mkLogRecord(t, 1, "a1")}))
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithTx: %v, want boom", err)
	}
	ended, cancel := context.WithCancel(ctx)
	err = s.WithTx(ended, func(tx storage.Storage) error {
		requireNoErr(t, tx.UpsertAgent(ctx, mkAgent(t, "a1")))
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WithTx whose context ended: %v, want context.Canceled", err)
	}
	if err := s.UpsertAgent(ctx, nil); !errors.Is(err, storage.ErrInvalidArgument) {
		t.Fatalf("UpsertAgent(nil): %v, want ErrInvalidArgument", err)
	}
	if err := s.AppendLogRecords(ctx, []*model.LogRecord{mkLogRecord(t, 0, "a1")}); !errors.Is(err, storage.ErrInvalidArgument) {
		t.Fatalf("AppendLogRecords of a record without an ID: %v, want ErrInvalidArgument", err)
	}
	if len(calls) != 0 {
		t.Fatalf("the sink was told %q by writes that did not commit", calls)
	}

	requireNoErr(t, s.WithTx(ctx, func(tx storage.Storage) error {
		requireNoErr(t, tx.UpsertAgent(ctx, mkAgent(t, "a1")))
		requireNoErr(t, tx.WithTx(ctx, func(tx storage.Storage) error { return tx.UpsertAgent(ctx, mkAgent(t, "a1")) }))
		requireNoErr(t, tx.AppendLogRecords(ctx, []*model.LogRecord{mkLogRecord(t, 1, "a1"), mkLogRecord(t, 2, "a2")}))
		requireNoErr(t, tx.AppendLogRecords(ctx, []*model.LogRecord{mkLogRecord(t, 3, "a1")}))
		requireNoErr(t, tx.UpsertUser(ctx, mkUser(t, "u1", "alice")))
		if len(calls) != 0 {
			t.Errorf("the sink was told %q before the commit", calls)
		}
		return nil
	}))
	want := [][]string{{changefeed.LogsKey("a1"), changefeed.LogsKey("a2"), changefeed.RevKey("a1")}}
	if !slices.EqualFunc(calls, want, slices.Equal) {
		t.Fatalf("a committed transaction told the sink %q, want %q", calls, want)
	}

	calls = nil
	requireNoErr(t, s.UpsertAgent(ctx, mkAgent(t, "a2")))
	requireNoErr(t, s.AppendLogRecords(ctx, []*model.LogRecord{mkLogRecord(t, 4, "a3")}))
	requireNoErr(t, s.DeleteAgent(ctx, "a2"))
	requireNoErr(t, s.DeleteLogRecords(ctx, []uint64{4}))
	want = [][]string{{changefeed.RevKey("a2")}, {changefeed.LogsKey("a3")}}
	if !slices.EqualFunc(calls, want, slices.Equal) {
		t.Fatalf("the writes outside a transaction told the sink %q, want %q", calls, want)
	}
}
