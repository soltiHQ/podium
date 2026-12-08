package sqlstore

import (
	"errors"
	"testing"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// ScanLogUsage counts the records from their rows' columns and reads no body:
// with every body corrupt it counts as before, where a listing, which decodes
// the bodies, fails.
func TestScanLogUsageReadsNoBody(t *testing.T) {
	ctx := t.Context()
	db := migrated(t)
	s := openStore(t, Options{Primary: db})
	at := time.Unix(1_700_000_000, 0)
	var rs []*model.LogRecord
	for i, p := range []model.LogRecordParams{
		{Kind: model.LogRunStarted},
		{Kind: model.LogChunk, Stream: 2, Seq: 7, Line: []byte("line")},
		{Kind: model.LogRunFinished},
	} {
		p.ID, p.AgentID, p.TaskUID, p.Generation, p.Attempt, p.ReceivedAt = uint64(i+1), "agent-a", "uid-1", 1, 1, at.Add(time.Duration(i)*time.Second)
		r, err := model.NewLogRecord(p)
		if err != nil {
			t.Fatal(err)
		}
		rs = append(rs, r)
	}
	if err := s.AppendLogRecords(ctx, rs); err != nil {
		t.Fatal(err)
	}
	want, err := s.ScanLogUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE podium_logs SET body = '\\x7b'"); err != nil {
		t.Fatalf("corrupt the bodies: %v", err)
	}
	got, err := s.ScanLogUsage(ctx)
	if err != nil {
		t.Fatalf("ScanLogUsage over corrupt bodies: %v", err)
	}
	run := got.Runs[rs[0].Run()]
	if got.Bytes != want.Bytes || got.Bytes != 3*model.LogRecordOverhead+4 || !got.Oldest.Equal(at) || len(got.Runs) != 1 ||
		run == nil || run.FirstID != 1 || run.LastID != 3 || !run.Started || !run.Finished || run.MaxSeq[2] != 7 || len(run.MaxSeq) != 1 {
		t.Fatalf("ScanLogUsage over corrupt bodies: %+v, run %+v; want %+v", got, run, want)
	}
	if _, err := s.ListRunLogRecords(ctx, rs[0].Run()); !errors.Is(err, storage.ErrInternal) {
		t.Fatalf("ListRunLogRecords over corrupt bodies: err = %v, want ErrInternal", err)
	}
}
