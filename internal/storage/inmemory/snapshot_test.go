package inmemory

import (
	"slices"
	"testing"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// A raft snapshot of a store carries its store meta, its agent tasks and its log
// records: restored into a fresh store, each reads back as written, the records
// by task, by run and in the usage, and a later write to the source store does
// not reach the restored one.
func TestSnapshotRoundTripsStoreMetaAgentTasksAndLogs(t *testing.T) {
	ctx := t.Context()
	src := New()
	meta, err := storage.EnsureStoreMeta(ctx, src, time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	meta.NextRevision()
	meta.TakeLogIDs(3)
	if err := src.UpsertStoreMeta(ctx, meta); err != nil {
		t.Fatal(err)
	}
	task, err := model.NewAgentTask("agent-a", "job", "uid-1", 2, meta.ID(), nil, "refused", time.Unix(2000, 0), time.Unix(1500, 0))
	if err != nil {
		t.Fatal(err)
	}
	if err := src.UpsertAgentTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	records := make([]*model.LogRecord, 3)
	for i := range records {
		r, err := model.NewLogRecord(model.LogRecordParams{
			ID: uint64(i + 1), AgentID: "agent-a", TaskName: "job", TaskUID: "uid-1", Generation: 2, Attempt: uint32(1 + i/2),
			Kind: model.LogChunk, Stream: 1, Seq: uint64(i), Line: []byte{'l', byte('0' + i)}, ReceivedAt: time.Unix(3000, int64(i)),
		})
		if err != nil {
			t.Fatal(err)
		}
		records[i] = r
	}
	if err := src.AppendLogRecords(ctx, records); err != nil {
		t.Fatal(err)
	}

	dst := New()
	dst.RestoreFromSnapshot(src.SnapshotForRaft())
	later, err := model.NewLogRecord(model.LogRecordParams{
		ID: 4, AgentID: "agent-a", TaskUID: "uid-1", Generation: 2, Attempt: 2, Kind: model.LogChunk, Seq: 3, ReceivedAt: time.Unix(3001, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.AppendLogRecords(ctx, []*model.LogRecord{later}); err != nil {
		t.Fatal(err)
	}

	got, err := dst.GetStoreMeta(ctx)
	if err != nil || got.ID() != meta.ID() || got.Revision() != 1 || got.NextLogID() != 3 || !got.CreatedAt().Equal(meta.CreatedAt()) {
		t.Fatalf("store meta: %+v, %v; want ID %s, revision 1, log IDs up to 3", got, err, meta.ID())
	}
	tasks, err := dst.ListAgentTasks(ctx, "agent-a")
	if err != nil || len(tasks) != 1 || tasks[0].UID() != "uid-1" || tasks[0].Generation() != 2 || tasks[0].ApplyError() != "refused" {
		t.Fatalf("agent tasks: %v, %v; want job at generation 2", tasks, err)
	}
	logs, err := dst.ListLogRecords(ctx, storage.LogQuery{AgentID: "agent-a", TaskUID: "uid-1"})
	if err != nil || len(logs) != len(records) {
		t.Fatalf("log records: %d, %v; want the %d written", len(logs), err, len(records))
	}
	for i, r := range logs {
		if r.ID() != records[i].ID() || !slices.Equal(r.Line(), records[i].Line()) || r.Run() != records[i].Run() || !r.ReceivedAt().Equal(records[i].ReceivedAt()) {
			t.Errorf("log record %d reads back as %+v, want %+v", i, r.Params(), records[i].Params())
		}
	}
	run, err := dst.ListRunLogRecords(ctx, records[0].Run())
	if err != nil || len(run) != 2 || run[0].ID() != 1 || run[1].ID() != 2 {
		t.Fatalf("records of the first run: %v, %v; want 1 and 2", run, err)
	}
	usage, err := dst.ScanLogUsage(ctx)
	if err != nil || usage.Bytes != 3*(2+model.LogRecordOverhead) || len(usage.Runs) != 2 || usage.Runs[records[2].Run()].FirstID != 3 {
		t.Fatalf("usage: %+v, %v; want three records of 66 bytes in two runs", usage, err)
	}
}
