package raft

import (
	"testing"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// logSnapshotBound is the LogSnapshotBytes of the tests below.
const logSnapshotBound = 64 << 10

// kibRecords returns count log records of 1 KiB each (LogRecord.Size), with
// the IDs from first on.
func kibRecords(t *testing.T, first uint64, count int) []*model.LogRecord {
	t.Helper()
	rs := make([]*model.LogRecord, count)
	for i := range rs {
		id := first + uint64(i)
		r, err := model.NewLogRecord(model.LogRecordParams{
			ID: id, AgentID: "agent-a", TaskUID: "uid-1", Generation: 1, Attempt: 1, Kind: model.LogChunk,
			Stream: 1, Seq: id, Line: make([]byte, 1024-model.LogRecordOverhead), ReceivedAt: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		rs[i] = r
	}
	return rs
}

// snapshots returns how many snapshots the store of the running n holds.
func snapshots(t *testing.T, n *loopbackNode) int {
	t.Helper()
	list, err := n.profile.snap.List()
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

// A node with LogSnapshotBytes takes a snapshot once the task log records it
// applied since the last snapshot exceed that bound, whether a transaction or
// AppendLogRecords appended them, and counts again from the snapshot: records
// below the bound take none. NoteLogBytes counts as an applied record does.
func TestRaftSnapshotsAfterLogBytes(t *testing.T) {
	n := newLoopbackNode(t, newTestCA(t), "n1", reserveLoopbackAddrs(t, 1)[0])
	t.Cleanup(n.stop)
	n.start(t, n.self(), oneNodeTimeouts, func(c *Config) { c.LogSnapshotBytes = logSnapshotBound })
	waitFor(t, 10*time.Second, "n1 leads", n.profile.leadership.AmLeader)

	ctx := t.Context()
	store := n.profile.Store()
	next := uint64(1)
	// kib appends count records of 1 KiB, half in a transaction and half by
	// AppendLogRecords.
	kib := func(count int) {
		t.Helper()
		rs := kibRecords(t, next, count)
		next += uint64(count)
		half := count / 2
		if err := store.WithTx(ctx, func(tx storage.Storage) error { return tx.AppendLogRecords(ctx, rs[:half]) }); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendLogRecords(ctx, rs[half:]); err != nil {
			t.Fatal(err)
		}
	}

	kib(32)
	if got := snapshots(t, n); got != 0 {
		t.Fatalf("%d snapshots after 32 KiB of log records, want none below %d bytes", got, logSnapshotBound)
	}
	kib(40)
	waitFor(t, 10*time.Second, "a snapshot after 72 KiB of log records", func() bool { return snapshots(t, n) == 1 })

	kib(32)
	if got, pending := snapshots(t, n), n.profile.logSnapshots.pending.Load(); got != 1 || pending != 32<<10 {
		t.Fatalf("%d snapshots and %d bytes counted after 32 KiB more, want the count to start again at the snapshot", got, pending)
	}
	n.profile.NoteLogBytes(40 << 10)
	waitFor(t, 10*time.Second, "a second snapshot", func() bool { return snapshots(t, n) == 2 })
}

// The followers count the task log records they apply as the leader does, and
// each takes a snapshot of its own once they pass the bound: a snapshot
// compacts the raft log of its node alone.
func TestFollowersSnapshotAfterLogBytes(t *testing.T) {
	c := loopbackNodes(t, "n1", "n2", "n3")
	for _, n := range c.nodes {
		n.start(t, c.discovery(t), func(cfg *Config) { cfg.LogSnapshotBytes = logSnapshotBound })
	}
	ctx := t.Context()
	rs := kibRecords(t, 1, 72)
	for _, batch := range [][]*model.LogRecord{rs[:36], rs[36:]} {
		c.write(t, 10*time.Second, func(s storage.Storage) error { return s.AppendLogRecords(ctx, batch) })
	}
	for _, n := range c.nodes {
		waitFor(t, 10*time.Second, n.id+" takes a snapshot after 72 KiB of log records", func() bool { return snapshots(t, n) >= 1 })
	}
}
