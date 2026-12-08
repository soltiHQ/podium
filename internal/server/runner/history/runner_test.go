package history

import (
	"context"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/cluster/memory"
	historysvc "github.com/soltiHQ/control-plane/internal/service/history"
	logssvc "github.com/soltiHQ/control-plane/internal/service/logs"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
)

func TestTickEnforcesRetention(t *testing.T) {
	s := inmemory.New()
	svc, err := historysvc.New(s, historysvc.Config{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Config{}, zerolog.Nop(), svc, logssvc.New(s, logssvc.Config{}, nil), memory.NewLeadership())
	if err != nil {
		t.Fatal(err)
	}
	record, err := model.NewExecutionRecord(model.ExecutionRecordParams{AgentID: "old", TaskName: "task", TaskUID: "u", Generation: 1, Attempt: 1, Status: "failed", CapturedAt: time.Now().Add(-14 * 24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertExecution(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	r.tick(context.Background())
	rows, err := storage.AllExecutions(context.Background(), s, nil)
	if err != nil || len(rows) != 0 {
		t.Fatalf("tick kept a row past retention: rows=%d err=%v", len(rows), err)
	}
}

// A tick prunes the task logs past their retention too.
func TestTickPrunesLogs(t *testing.T) {
	ctx := context.Background()
	s := inmemory.New()
	if _, err := storage.EnsureStoreMeta(ctx, s, time.Now()); err != nil {
		t.Fatal(err)
	}
	svc, err := historysvc.New(s, historysvc.Config{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-14 * 24 * time.Hour)
	logs := logssvc.New(s, logssvc.Config{}, func() time.Time { return at })
	if err := logs.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	line, err := model.NewLogRecord(model.LogRecordParams{AgentID: "old", TaskUID: "u", Kind: model.LogChunk, Line: []byte("line")})
	if err != nil {
		t.Fatal(err)
	}
	if err := logs.Append(ctx, "old", []*model.LogRecord{line}); err != nil {
		t.Fatal(err)
	}
	at = time.Now()
	r, err := New(Config{}, zerolog.Nop(), svc, logs, memory.NewLeadership())
	if err != nil {
		t.Fatal(err)
	}
	r.tick(ctx)
	if usage, err := s.ScanLogUsage(ctx); err != nil || usage.Bytes != 0 {
		t.Fatalf("tick kept a log record past retention: %d bytes, err=%v", usage.Bytes, err)
	}
}

func TestCollectorDefaultsAndInvalidBudgets(t *testing.T) {
	if err := (Config{}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (Config{TickInterval: -time.Second}).Validate(); err == nil {
		t.Fatal("a negative tick interval was accepted")
	}
}

// brief is a Leadership whose term is over as it starts: a runner takes
// leadership, does what it does on taking it, and never ticks.
type brief struct{}

func (brief) AmLeader() bool        { return true }
func (brief) CurrentLeader() string { return "" }
func (brief) WhenLeader(ctx context.Context, fn func(context.Context) error) error {
	term, cancel := context.WithCancel(ctx)
	cancel()
	return fn(term)
}

func TestTakingLeadershipRereadsHistoryWrittenMeanwhile(t *testing.T) {
	ctx := context.Background()
	s := inmemory.New()
	svc, err := historysvc.New(s, historysvc.Config{MaxRecords: 1})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := svc.Prune(ctx); err != nil || n != 0 {
		t.Fatalf("empty history: removed %d: %v", n, err)
	}
	// Another node leads for a while and writes three rows.
	for attempt := uint32(1); attempt <= 3; attempt++ {
		record, err := model.NewExecutionRecord(model.ExecutionRecordParams{AgentID: "a", TaskName: "t", TaskUID: "u", Generation: 1, Attempt: attempt, Status: "failed", CapturedAt: time.Now().Add(-time.Duration(attempt) * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertExecution(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := svc.Prune(ctx); err != nil || n != 0 {
		t.Fatalf("removed %d rows it had no way to know of: %v", n, err)
	}
	r, err := New(Config{}, zerolog.Nop(), svc, logssvc.New(s, logssvc.Config{}, nil), brief{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.Prune(ctx); err != nil || n != 2 {
		t.Fatalf("after the runner took leadership the service removed %d rows, want the 2 over its limit: %v", n, err)
	}
}
