package raft

import (
	"testing"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// A node with LogSnapshotBytes takes a snapshot once the task log records its
// store appended since the last snapshot exceed that bound, whether a
// transaction or AppendLogRecords appended them, and counts again from the
// snapshot: records below the bound take none. NoteLogBytes counts as an append
// does.
func TestRaftSnapshotsAfterLogBytes(t *testing.T) {
	const bound = 64 << 10
	n := newLoopbackNode(t, newTestCA(t), "n1", reserveLoopbackAddrs(t, 1)[0])
	t.Cleanup(n.stop)
	n.start(t, n.self(), oneNodeTimeouts, func(c *Config) { c.LogSnapshotBytes = bound })
	waitFor(t, 5*time.Second, "n1 leads", n.profile.leadership.AmLeader)

	ctx := t.Context()
	store := n.profile.Store()
	snapshots := func() int {
		list, err := n.profile.snap.List()
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	next := uint64(1)
	// kib appends records of 1 KiB each, kib of them, half in a transaction and
	// half by AppendLogRecords.
	kib := func(count int) {
		t.Helper()
		rs := make([]*model.LogRecord, count)
		for i := range rs {
			r, err := model.NewLogRecord(model.LogRecordParams{
				ID: next, AgentID: "agent-a", TaskUID: "uid-1", Generation: 1, Attempt: 1, Kind: model.LogChunk,
				Stream: 1, Seq: next, Line: make([]byte, 1024-model.LogRecordOverhead), ReceivedAt: time.Now(),
			})
			if err != nil {
				t.Fatal(err)
			}
			rs[i], next = r, next+1
		}
		half := count / 2
		if err := store.WithTx(ctx, func(tx storage.Storage) error { return tx.AppendLogRecords(ctx, rs[:half]) }); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendLogRecords(ctx, rs[half:]); err != nil {
			t.Fatal(err)
		}
	}

	kib(32)
	if got := snapshots(); got != 0 {
		t.Fatalf("%d snapshots after 32 KiB of log records, want none below %d bytes", got, bound)
	}
	kib(40)
	waitFor(t, 10*time.Second, "a snapshot after 72 KiB of log records", func() bool { return snapshots() == 1 })

	kib(32)
	if got, pending := snapshots(), n.profile.logSnapshots.pending.Load(); got != 1 || pending != 32<<10 {
		t.Fatalf("%d snapshots and %d bytes counted after 32 KiB more, want the count to start again at the snapshot", got, pending)
	}
	n.profile.NoteLogBytes(40 << 10)
	waitFor(t, 10*time.Second, "a second snapshot", func() bool { return snapshots() == 2 })
}
