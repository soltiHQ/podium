package storagecontract

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// logRecords checks the captured task output: records round-trip with every
// field and list by agent and task UID, or by run, in ID order; a listing by
// agent and task UID reads a range of IDs, the newest first when it asks; a
// record under a stored ID replaces it; a delete by IDs ignores the IDs no
// record has; a transaction reads its own appends and deletes, and rolls them
// back; and the usage counts the bytes, the oldest receipt, and per run the
// first and last IDs, the highest line of each stream and the start and end of
// the attempt.
func logRecords(t *testing.T, newStore storeFunc) {
	t.Run("append and tail by agent and uid after id", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		exit := int32(3)
		r1 := logRec(t, 1, "agent-a", "uid-1", 0)
		r2 := logRec(t, 2, "agent-a", "uid-1", 1, func(p *model.LogRecordParams) {
			p.Stream, p.Line, p.Truncated = 2, []byte{0, 0xff, 'x'}, true
		})
		r3 := logRec(t, 3, "agent-a", "uid-2", 2)
		r4 := logRec(t, 4, "agent-b", "uid-1", 3)
		r5 := logRec(t, 5, "agent-a", "uid-1", 4, func(p *model.LogRecordParams) {
			p.Kind, p.Stream, p.Seq, p.Line, p.ExitCode = model.LogRunFinished, 0, 0, nil, &exit
		})
		r6 := logRec(t, 6, "agent-a", "uid-1", 5, func(p *model.LogRecordParams) {
			p.Kind, p.Generation, p.Attempt, p.Stream, p.Seq, p.Line = model.LogLagged, 0, 0, 0, 0, nil
			p.Skipped, p.SkippedBytes = 7, 4096
		})
		r8 := logRec(t, 8, "agent-a", "uid-1", 6, func(p *model.LogRecordParams) {
			p.Kind, p.Generation, p.Stream, p.Seq, p.Line = model.LogRunStarted, 2, 0, 0, nil
		})
		must(t, s.AppendLogRecords(ctx, []*model.LogRecord{r5, r1, r3}))
		must(t, s.AppendLogRecords(ctx, []*model.LogRecord{r8, r2, r4, r6}))
		must(t, s.AppendLogRecords(ctx, nil))

		tail := func(agentID, uid string, after uint64, limit int) ([]*model.LogRecord, error) {
			return s.ListLogRecords(ctx, storage.LogQuery{AgentID: agentID, TaskUID: uid, AfterID: after, Limit: limit})
		}
		got, err := tail("agent-a", "uid-1", 0, 0)
		equalLogs(t, "ListLogRecords of agent-a uid-1", got, err, r1, r2, r5, r6, r8)
		got, err = tail("agent-a", "uid-1", 2, 0)
		equalLogs(t, "ListLogRecords after 2", got, err, r5, r6, r8)
		got, err = tail("agent-a", "uid-1", 2, 2)
		equalLogs(t, "ListLogRecords after 2, two of them", got, err, r5, r6)
		got, err = tail("agent-a", "uid-1", 3, 1)
		equalLogs(t, "ListLogRecords after 3, one of them", got, err, r5)
		got, err = tail("agent-a", "uid-2", 0, 0)
		equalLogs(t, "ListLogRecords of agent-a uid-2", got, err, r3)
		got, err = tail("agent-b", "uid-1", 0, 0)
		equalLogs(t, "ListLogRecords of agent-b uid-1", got, err, r4)
		for _, q := range []storage.LogQuery{
			{AgentID: "agent-a", TaskUID: "uid-1", AfterID: 8},
			{AgentID: "agent-c", TaskUID: "uid-1"},
		} {
			got, err := s.ListLogRecords(ctx, q)
			if err != nil || got == nil || len(got) != 0 {
				t.Errorf("ListLogRecords(%+v): %v, %v, want an empty, non-nil list", q, logIDs(got), err)
			}
		}

		// A record under a stored ID replaces it, in the listing of its own task.
		moved := logRec(t, 2, "agent-a", "uid-2", 7, func(p *model.LogRecordParams) { p.Line = []byte("moved") })
		must(t, s.AppendLogRecords(ctx, []*model.LogRecord{moved}))
		got, err = tail("agent-a", "uid-1", 0, 0)
		equalLogs(t, "ListLogRecords of agent-a uid-1 after the replacement", got, err, r1, r5, r6, r8)
		got, err = tail("agent-a", "uid-2", 0, 0)
		equalLogs(t, "ListLogRecords of agent-a uid-2 after the replacement", got, err, moved, r3)

		noReceipt := logRec(t, 9, "agent-a", "uid-1", 0, func(p *model.LogRecordParams) { p.ReceivedAt = time.Time{} })
		noID := logRec(t, 0, "agent-a", "uid-1", 0)
		valid := logRec(t, 10, "agent-a", "uid-1", 0)
		var zero model.LogRecord
		expect(t,
			outcome{"AppendLogRecords of nil", s.AppendLogRecords(ctx, []*model.LogRecord{nil}), storage.ErrInvalidArgument},
			outcome{"AppendLogRecords of the zero record", s.AppendLogRecords(ctx, []*model.LogRecord{&zero}), storage.ErrInvalidArgument},
			outcome{"AppendLogRecords without a receipt time", s.AppendLogRecords(ctx, []*model.LogRecord{noReceipt}), storage.ErrInvalidArgument},
			outcome{"AppendLogRecords of a valid record and one without an ID", s.AppendLogRecords(ctx, []*model.LogRecord{valid, noID}), storage.ErrInvalidArgument},
			outcome{"ListLogRecords of no agent", errOf(tail("", "uid-1", 0, 0)), storage.ErrInvalidArgument},
			outcome{"ListLogRecords of no task UID", errOf(tail("agent-a", "", 0, 0)), storage.ErrInvalidArgument},
			outcome{"ListLogRecords with a done context", errOf(s.ListLogRecords(doneContext(t), storage.LogQuery{AgentID: "agent-a", TaskUID: "uid-1"})), context.Canceled},
		)
		got, err = tail("agent-a", "uid-1", 0, 0)
		equalLogs(t, "ListLogRecords after the refused appends", got, err, r1, r5, r6, r8)

		// A listing holds MaxLogLimit records at most.
		many := make([]*model.LogRecord, storage.MaxLogLimit+1)
		for i := range many {
			many[i] = logRec(t, uint64(100+i), "agent-c", "uid-many", 0)
		}
		must(t, s.AppendLogRecords(ctx, many))
		for _, limit := range []int{0, -1, storage.MaxLogLimit + 1} {
			got, err := tail("agent-c", "uid-many", 0, limit)
			if err != nil || len(got) != storage.MaxLogLimit || got[0].ID() != 100 || got[len(got)-1].ID() != uint64(99+storage.MaxLogLimit) {
				t.Errorf("ListLogRecords with limit %d: %d records, err %v; want the first %d", limit, len(got), err, storage.MaxLogLimit)
			}
		}
		got, err = tail("agent-c", "uid-many", uint64(99+storage.MaxLogLimit), 0)
		equalLogs(t, "ListLogRecords of the last of many", got, err, many[storage.MaxLogLimit])
	})

	t.Run("tail before an id, newest first", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		var rs []*model.LogRecord // IDs 1, 3, 5, 7, 9 and 11
		for i := range 6 {
			rs = append(rs, logRec(t, uint64(2*i+1), "agent-a", "uid-1", i))
		}
		must(t, s.AppendLogRecords(ctx, append([]*model.LogRecord{
			logRec(t, 4, "agent-a", "uid-2", 0),
			logRec(t, 6, "agent-b", "uid-1", 0),
		}, rs...)))
		list := func(st storage.Storage, after, before uint64, descending bool, limit int) ([]*model.LogRecord, error) {
			return st.ListLogRecords(ctx, storage.LogQuery{
				AgentID: "agent-a", TaskUID: "uid-1", AfterID: after, BeforeID: before, Descending: descending, Limit: limit,
			})
		}
		got, err := list(s, 0, 0, true, 0)
		equalLogs(t, "ListLogRecords newest first", got, err, rs[5], rs[4], rs[3], rs[2], rs[1], rs[0])
		got, err = list(s, 0, 0, true, 2)
		equalLogs(t, "ListLogRecords of the newest two", got, err, rs[5], rs[4])
		got, err = list(s, 0, 9, true, 2)
		equalLogs(t, "ListLogRecords of the newest two before 9", got, err, rs[3], rs[2])
		got, err = list(s, 3, 9, true, 0)
		equalLogs(t, "ListLogRecords between 3 and 9, newest first", got, err, rs[3], rs[2])
		got, err = list(s, 3, 9, false, 0)
		equalLogs(t, "ListLogRecords between 3 and 9", got, err, rs[2], rs[3])
		got, err = list(s, 1, 10, false, 2)
		equalLogs(t, "ListLogRecords of the first two between 1 and 10", got, err, rs[1], rs[2])
		for _, q := range [][2]uint64{{0, 1}, {5, 7}, {9, 3}} {
			got, err := list(s, q[0], q[1], true, 0)
			if err != nil || got == nil || len(got) != 0 {
				t.Errorf("ListLogRecords between %d and %d, newest first: %v, %v, want an empty, non-nil list", q[0], q[1], logIDs(got), err)
			}
		}

		// A transaction reads its own appends and deletes newest first.
		added := logRec(t, 13, "agent-a", "uid-1", 7)
		err = s.WithTx(ctx, func(tx storage.Storage) error {
			must(t, tx.AppendLogRecords(ctx, []*model.LogRecord{added}))
			must(t, tx.DeleteLogRecords(ctx, []uint64{9, 11}))
			got, err := list(tx, 0, 0, true, 2)
			equalLogs(t, "ListLogRecords newest first inside the transaction", got, err, added, rs[3])
			got, err = list(tx, 0, 13, true, 0)
			equalLogs(t, "ListLogRecords before 13 inside the transaction", got, err, rs[3], rs[2], rs[1], rs[0])
			return errRollback
		})
		expect(t, outcome{"WithTx", err, errRollback})

		// A listing newest first holds the newest MaxLogLimit records at most.
		many := make([]*model.LogRecord, storage.MaxLogLimit+1)
		for i := range many {
			many[i] = logRec(t, uint64(100+i), "agent-c", "uid-many", 0)
		}
		must(t, s.AppendLogRecords(ctx, many))
		desc, err := s.ListLogRecords(ctx, storage.LogQuery{AgentID: "agent-c", TaskUID: "uid-many", Descending: true})
		if err != nil || len(desc) != storage.MaxLogLimit || desc[0].ID() != uint64(100+storage.MaxLogLimit) || desc[len(desc)-1].ID() != 101 {
			t.Errorf("ListLogRecords newest first of many: %d records, err %v; want the newest %d", len(desc), err, storage.MaxLogLimit)
		}
	})

	t.Run("run listing in id order", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		second := func(p *model.LogRecordParams) { p.Attempt = 2 }
		lagged := func(p *model.LogRecordParams) {
			p.Kind, p.Generation, p.Attempt, p.Stream, p.Seq, p.Line, p.Skipped = model.LogLagged, 0, 0, 0, 0, nil, 3
		}
		r1 := logRec(t, 1, "agent-a", "uid-1", 0)
		r2 := logRec(t, 2, "agent-a", "uid-1", 0, second)
		r3 := logRec(t, 3, "agent-a", "uid-1", 0)
		r4 := logRec(t, 4, "agent-b", "uid-1", 0)
		r5 := logRec(t, 5, "agent-a", "uid-1", 0, second)
		r6 := logRec(t, 6, "agent-a", "uid-1", 0, lagged)
		r7 := logRec(t, 7, "agent-a", "uid-1", 0)
		must(t, s.AppendLogRecords(ctx, []*model.LogRecord{r7, r2}))
		must(t, s.AppendLogRecords(ctx, []*model.LogRecord{r4, r3, r6, r1, r5}))

		run := func(agentID string, generation uint64, attempt uint32) string {
			return model.LogRunKey(agentID, "uid-1", generation, attempt)
		}
		got, err := s.ListRunLogRecords(ctx, run("agent-a", 1, 1))
		equalLogs(t, "ListRunLogRecords of attempt 1", got, err, r1, r3, r7)
		got, err = s.ListRunLogRecords(ctx, r2.Run())
		equalLogs(t, "ListRunLogRecords of attempt 2", got, err, r2, r5)
		got, err = s.ListRunLogRecords(ctx, run("agent-b", 1, 1))
		equalLogs(t, "ListRunLogRecords of agent-b", got, err, r4)
		got, err = s.ListRunLogRecords(ctx, run("agent-a", 0, 0))
		equalLogs(t, "ListRunLogRecords of the lagged records", got, err, r6)

		got, err = s.ListRunLogRecords(ctx, run("agent-a", 1, 3))
		if err != nil || got == nil || len(got) != 0 {
			t.Errorf("ListRunLogRecords of a run without records: %v, %v, want an empty, non-nil list", logIDs(got), err)
		}
		expect(t,
			outcome{"ListRunLogRecords of no run", errOf(s.ListRunLogRecords(ctx, "")), storage.ErrInvalidArgument},
			outcome{"ListRunLogRecords with a done context", errOf(s.ListRunLogRecords(doneContext(t), r1.Run())), context.Canceled},
		)
	})

	t.Run("delete by ids", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		rs := make([]*model.LogRecord, 6)
		for i := range rs {
			uid := "uid-1"
			if i%2 == 1 {
				uid = "uid-2"
			}
			rs[i] = logRec(t, uint64(i+1), "agent-a", uid, i)
		}
		must(t, s.AppendLogRecords(ctx, rs))
		expect(t,
			outcome{"DeleteLogRecords of present and absent IDs", s.DeleteLogRecords(ctx, []uint64{2, 5, 99}), nil},
			outcome{"DeleteLogRecords of no ID", s.DeleteLogRecords(ctx, nil), nil},
			outcome{"DeleteLogRecords of an ID deleted already", s.DeleteLogRecords(ctx, []uint64{2}), nil},
		)
		tail := func(st storage.Storage, uid string) ([]*model.LogRecord, error) {
			return st.ListLogRecords(ctx, storage.LogQuery{AgentID: "agent-a", TaskUID: uid})
		}
		got, err := tail(s, "uid-1")
		equalLogs(t, "ListLogRecords of uid-1 after the delete", got, err, rs[0], rs[2])
		got, err = tail(s, "uid-2")
		equalLogs(t, "ListLogRecords of uid-2 after the delete", got, err, rs[3], rs[5])
		got, err = s.ListRunLogRecords(ctx, rs[1].Run())
		equalLogs(t, "ListRunLogRecords of uid-2 after the delete", got, err, rs[3], rs[5])

		// A transaction reads its own appends and deletes, and rolls them back.
		added := logRec(t, 7, "agent-a", "uid-1", 7)
		err = s.WithTx(ctx, func(tx storage.Storage) error {
			must(t, tx.AppendLogRecords(ctx, []*model.LogRecord{added}))
			must(t, tx.DeleteLogRecords(ctx, []uint64{1}))
			got, err := tail(tx, "uid-1")
			equalLogs(t, "ListLogRecords inside the transaction", got, err, rs[2], added)
			got, err = tx.ListRunLogRecords(ctx, added.Run())
			equalLogs(t, "ListRunLogRecords inside the transaction", got, err, rs[2], added)
			return errRollback
		})
		expect(t, outcome{"WithTx", err, errRollback})
		got, err = tail(s, "uid-1")
		equalLogs(t, "ListLogRecords after the rollback", got, err, rs[0], rs[2])

		// A record appended and deleted in one transaction is gone once it commits.
		again := logRec(t, 8, "agent-a", "uid-2", 8)
		must(t, s.WithTx(ctx, func(tx storage.Storage) error {
			return errors.Join(
				tx.AppendLogRecords(ctx, []*model.LogRecord{added, again}),
				tx.DeleteLogRecords(ctx, []uint64{3, 8}),
			)
		}))
		got, err = tail(s, "uid-1")
		equalLogs(t, "ListLogRecords of uid-1 after the commit", got, err, rs[0], added)
		got, err = tail(s, "uid-2")
		equalLogs(t, "ListLogRecords of uid-2 after the commit", got, err, rs[3], rs[5])
	})

	t.Run("usage counts bytes and oldest", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		empty, err := s.ScanLogUsage(ctx)
		must(t, err)
		if empty.Bytes != 0 || !empty.Oldest.IsZero() || len(empty.Runs) != 0 {
			t.Errorf("ScanLogUsage of no record: %+v, want nothing counted", empty)
		}

		started := func(p *model.LogRecordParams) { p.Kind, p.Stream, p.Seq, p.Line = model.LogRunStarted, 0, 0, nil }
		finished := func(p *model.LogRecordParams) { p.Kind, p.Stream, p.Seq, p.Line = model.LogRunFinished, 0, 0, nil }
		line := func(stream uint32, seq uint64, text string) func(p *model.LogRecordParams) {
			return func(p *model.LogRecordParams) { p.Stream, p.Seq, p.Line = stream, seq, []byte(text) }
		}
		r1 := logRec(t, 1, "agent-a", "uid-1", 5, started)
		r2 := logRec(t, 2, "agent-a", "uid-1", 6, line(1, 1, "0123456789"))
		r3 := logRec(t, 3, "agent-a", "uid-1", 3, line(2, 2, "err"))
		r4 := logRec(t, 4, "agent-a", "uid-1", 7, line(1, 3, ""))
		r5 := logRec(t, 5, "agent-a", "uid-1", 8, finished)
		r6 := logRec(t, 6, "agent-a", "uid-1", 9, line(1, 9, "next"), func(p *model.LogRecordParams) { p.Generation = 2 })
		r7 := logRec(t, 7, "agent-a", "uid-1", 1, func(p *model.LogRecordParams) {
			p.Kind, p.Generation, p.Attempt, p.Stream, p.Seq, p.Line, p.Skipped = model.LogLagged, 0, 0, 0, 0, nil, 4
		})
		must(t, s.AppendLogRecords(ctx, []*model.LogRecord{r4, r2, r6}))
		must(t, s.AppendLogRecords(ctx, []*model.LogRecord{r1, r7, r3, r5}))

		const o = model.LogRecordOverhead
		first, next, lag := r1.Run(), r6.Run(), r7.Run()
		got, err := s.ScanLogUsage(ctx)
		must(t, err)
		equalUsage(t, "ScanLogUsage", got, storage.LogUsage{
			Bytes:  7*o + 10 + 3 + 4,
			Oldest: minute(1),
			Runs: map[string]*storage.RunLogUsage{
				first: {Bytes: 5*o + 10 + 3, Oldest: minute(3), FirstID: 1, LastID: 5, MaxSeq: map[uint32]uint64{1: 3, 2: 2}, Started: true, Finished: true},
				next:  {Bytes: o + 4, Oldest: minute(9), FirstID: 6, LastID: 6, MaxSeq: map[uint32]uint64{1: 9}},
				lag:   {Bytes: o, Oldest: minute(1), FirstID: 7, LastID: 7},
			},
		})

		// A transaction counts its own appends and deletes.
		later := logRec(t, 8, "agent-a", "uid-1", 10, line(1, 10, "later"), func(p *model.LogRecordParams) { p.Generation = 2 })
		err = s.WithTx(ctx, func(tx storage.Storage) error {
			must(t, tx.AppendLogRecords(ctx, []*model.LogRecord{later}))
			must(t, tx.DeleteLogRecords(ctx, []uint64{6, 7}))
			got, err := tx.ScanLogUsage(ctx)
			must(t, err)
			equalUsage(t, "ScanLogUsage inside a transaction", got, storage.LogUsage{
				Bytes:  6*o + 10 + 3 + 5,
				Oldest: minute(3),
				Runs: map[string]*storage.RunLogUsage{
					first: {Bytes: 5*o + 10 + 3, Oldest: minute(3), FirstID: 1, LastID: 5, MaxSeq: map[uint32]uint64{1: 3, 2: 2}, Started: true, Finished: true},
					next:  {Bytes: o + 5, Oldest: minute(10), FirstID: 8, LastID: 8, MaxSeq: map[uint32]uint64{1: 10}},
				},
			})
			return errRollback
		})
		expect(t, outcome{"WithTx", err, errRollback})

		// What a delete takes away is no longer counted: the start, the only line
		// of a stream, and every record of a run.
		must(t, s.DeleteLogRecords(ctx, []uint64{1, 3, 6, 7}))
		got, err = s.ScanLogUsage(ctx)
		must(t, err)
		equalUsage(t, "ScanLogUsage after the delete", got, storage.LogUsage{
			Bytes:  3*o + 10,
			Oldest: minute(6),
			Runs: map[string]*storage.RunLogUsage{
				first: {Bytes: 3*o + 10, Oldest: minute(6), FirstID: 2, LastID: 5, MaxSeq: map[uint32]uint64{1: 3}, Finished: true},
			},
		})
		expect(t, outcome{"ScanLogUsage with a done context", errOf(s.ScanLogUsage(doneContext(t))), context.Canceled})
	})
}

// logRec returns the record id of the task uid of the agent agentID, received m
// minutes after the epoch: by default the line "line <id>" of attempt 1 of
// generation 1 on stdout, with id as its sequence. Each edit changes the fields
// before the record is made.
func logRec(t *testing.T, id uint64, agentID, uid string, m int, edits ...func(*model.LogRecordParams)) *model.LogRecord {
	t.Helper()
	p := model.LogRecordParams{
		ID: id, AgentID: agentID, TaskName: "task-" + uid, TaskUID: uid,
		Generation: 1, Attempt: 1, Kind: model.LogChunk, Stream: 1, Seq: id, TsMs: 1_700_000_000_000 + int64(id),
		Line: fmt.Appendf(nil, "line %d", id), ReceivedAt: minute(m),
	}
	for _, edit := range edits {
		edit(&p)
	}
	r, err := model.NewLogRecord(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// logIDs returns the IDs of rs, in order.
func logIDs(rs []*model.LogRecord) []uint64 {
	ids := make([]uint64, len(rs))
	for i, r := range rs {
		ids[i] = r.ID()
	}
	return ids
}

// equalLogs fails t unless a read returned the records want, in order, each
// with every field of the one written.
func equalLogs(t *testing.T, what string, got []*model.LogRecord, err error, want ...*model.LogRecord) {
	t.Helper()
	if err != nil {
		t.Errorf("%s: %v", what, err)
		return
	}
	if !slices.Equal(logIDs(got), logIDs(want)) {
		t.Errorf("%s: records %v, want %v", what, logIDs(got), logIDs(want))
		return
	}
	for i := range want {
		f := fields{t, fmt.Sprintf("%s[%d]", what, i)}
		g, w := got[i], want[i]
		f.same("AgentID", g.AgentID(), w.AgentID())
		f.same("TaskName", g.TaskName(), w.TaskName())
		f.same("TaskUID", g.TaskUID(), w.TaskUID())
		f.same("Generation", g.Generation(), w.Generation())
		f.same("Attempt", g.Attempt(), w.Attempt())
		f.same("Kind", g.Kind(), w.Kind())
		f.same("Stream", g.Stream(), w.Stream())
		f.same("Seq", g.Seq(), w.Seq())
		f.same("TsMs", g.TsMs(), w.TsMs())
		f.same("Line", g.Line(), w.Line())
		f.same("Truncated", g.Truncated(), w.Truncated())
		f.same("ExitCode", g.ExitCode(), w.ExitCode())
		f.same("Skipped", g.Skipped(), w.Skipped())
		f.same("SkippedBytes", g.SkippedBytes(), w.SkippedBytes())
		f.instant("ReceivedAt", g.ReceivedAt(), w.ReceivedAt())
		f.same("Run", g.Run(), w.Run())
		f.same("Size", g.Size(), w.Size())
	}
}

// equalUsage compares a usage read with the one expected, times as instants.
func equalUsage(t *testing.T, what string, got, want storage.LogUsage) {
	t.Helper()
	f := fields{t, what}
	f.same("Bytes", got.Bytes, want.Bytes)
	f.instant("Oldest", got.Oldest, want.Oldest)
	keys, wantKeys := slices.Sorted(maps.Keys(got.Runs)), slices.Sorted(maps.Keys(want.Runs))
	if !slices.Equal(keys, wantKeys) {
		t.Errorf("%s: runs %q, want %q", what, keys, wantKeys)
		return
	}
	for _, k := range keys {
		g, w := got.Runs[k], want.Runs[k]
		f := fields{t, fmt.Sprintf("%s run %q", what, k)}
		f.same("Bytes", g.Bytes, w.Bytes)
		f.instant("Oldest", g.Oldest, w.Oldest)
		f.same("FirstID", g.FirstID, w.FirstID)
		f.same("LastID", g.LastID, w.LastID)
		if !reflect.DeepEqual(g.MaxSeq, w.MaxSeq) {
			t.Errorf("%s run %q: MaxSeq = %v, want %v", what, k, g.MaxSeq, w.MaxSeq)
		}
		f.same("Started", g.Started, w.Started)
		f.same("Finished", g.Finished, w.Finished)
	}
}
