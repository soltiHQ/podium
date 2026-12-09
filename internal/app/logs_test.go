package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/cluster/memory"
	"github.com/soltiHQ/control-plane/internal/service/logs"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
)

// The logs runner resumes the logs service for its leadership term: the service
// appends once the term started, and refuses once the term ended.
func TestLogsRunnerResumesTheTerm(t *testing.T) {
	ctx := t.Context()
	store := inmemory.New()
	if _, err := storage.EnsureStoreMeta(ctx, store, time.Now()); err != nil {
		t.Fatal(err)
	}
	svc := logs.New(store, logs.Config{}, time.Now)
	line := func(seq uint64) []*model.LogRecord {
		r, err := model.NewLogRecord(model.LogRecordParams{AgentID: "agent-a", TaskUID: "uid-1", Kind: model.LogChunk, Seq: seq})
		if err != nil {
			t.Fatal(err)
		}
		return []*model.LogRecord{r}
	}
	if err := svc.Append(ctx, "agent-a", line(1)); !errors.Is(err, logs.ErrNotResumed) {
		t.Fatalf("Append before the term: err = %v, want ErrNotResumed", err)
	}

	r := logsRunner(zerolog.Nop(), memory.NewLeadership(), svc)
	ran := make(chan error, 1)
	go func() { ran <- r.Start(ctx) }()
	waitFor(t, 5*time.Second, "the logs runner resumes the logs", func() bool { return svc.Append(ctx, "agent-a", line(1)) == nil })
	if err := r.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-ran; err != nil {
		t.Fatalf("the runner ended with %v", err)
	}
	if err := svc.Append(ctx, "agent-a", line(2)); !errors.Is(err, logs.ErrNotResumed) {
		t.Fatalf("Append after the term: err = %v, want ErrNotResumed", err)
	}
}
