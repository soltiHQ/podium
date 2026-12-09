package logs_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/cluster"
	"github.com/soltiHQ/control-plane/internal/cluster/discovery"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/raft"
	"github.com/soltiHQ/control-plane/internal/service/logs"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
)

const (
	kib = int64(1) << 10
	mib = int64(1) << 20
)

// epoch is when every test's clock starts.
var epoch = time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)

// clock is a time source a test moves.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: epoch} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// backends are the stores every test runs on, each opened empty with a store
// meta: memory, and a one-node raft cluster, whose transactions run on the
// overlay. A test that writes megabytes counts unit bytes as one: a MiB on
// memory, and 64 KiB on raft, where each commit writes the raft log to disk.
var backends = []struct {
	name string
	unit int64
	open func(t *testing.T) storage.Storage
}{
	{"memory", mib, func(*testing.T) storage.Storage { return inmemory.New() }},
	{"raft", 64 * kib, openRaft},
}

func openRaft(t *testing.T) storage.Storage {
	t.Helper()
	hub := event.NewHub(zerolog.Nop())
	t.Cleanup(hub.Close)
	p, err := raft.New(raft.Config{
		NodeID:                 "logs",
		BindAddr:               "127.0.0.1:0",
		DataDir:                filepath.Join(t.TempDir(), "raft"),
		ElectionTimeout:        50 * time.Millisecond,
		HeartbeatTimeout:       50 * time.Millisecond,
		AllowInsecureTransport: true,
	}, inmemory.New(), hub, discovery.NewStatic([]cluster.Peer{{ID: "logs", Address: "127.0.0.1:0"}}), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown() })
	for deadline := time.Now().Add(10 * time.Second); !p.Leadership().AmLeader(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the Raft node did not lead within ten seconds")
		}
	}
	return p.Store()
}

// eachBackend runs test on a store of each backend, which has its store meta,
// with the backend's unit.
func eachBackend(t *testing.T, test func(t *testing.T, store storage.Storage, unit int64)) {
	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			store := b.open(t)
			if _, err := storage.EnsureStoreMeta(t.Context(), store, epoch); err != nil {
				t.Fatal(err)
			}
			test(t, store, b.unit)
		})
	}
}

// resumed returns a service of store with cfg on c, resumed for the test.
func resumed(t *testing.T, store storage.Storage, cfg logs.Config, c *clock) *logs.Service {
	t.Helper()
	svc := logs.New(store, cfg, c.now)
	if err := svc.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	return svc
}

// task is the task uid-1 of agent-a.
const agentID, taskUID = "agent-a", "uid-1"

// rec returns a record of attempt attempt of generation 1 of the task: by
// default the line seq on stdout, of size bytes in all (LogRecord.Size).
func rec(t *testing.T, attempt uint32, seq uint64, size int64, edits ...func(*model.LogRecordParams)) *model.LogRecord {
	t.Helper()
	p := model.LogRecordParams{
		AgentID: agentID, TaskName: "job", TaskUID: taskUID, Generation: 1, Attempt: attempt,
		Kind: model.LogChunk, Stream: 1, Seq: seq, Line: make([]byte, size-model.LogRecordOverhead),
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

// lines returns count lines of attempt attempt, from sequence first on, each of
// size bytes.
func lines(t *testing.T, attempt uint32, first uint64, count int, size int64) []*model.LogRecord {
	t.Helper()
	out := make([]*model.LogRecord, count)
	for i := range out {
		out[i] = rec(t, attempt, first+uint64(i), size)
	}
	return out
}

// appendRun appends the lines of a run, count lines of size bytes, in batches
// of batch lines.
func appendRun(t *testing.T, svc *logs.Service, attempt uint32, count, batch int, size int64) {
	t.Helper()
	all := lines(t, attempt, 0, count, size)
	for start := 0; start < count; start += batch {
		if err := svc.Append(t.Context(), agentID, all[start:min(start+batch, count)]); err != nil {
			t.Fatal(err)
		}
	}
}

// runRecords returns the stored records of attempt attempt of generation 1 of
// the task.
func runRecords(t *testing.T, store storage.Storage, attempt uint32) []*model.LogRecord {
	t.Helper()
	got, err := store.ListRunLogRecords(t.Context(), model.LogRunKey(agentID, taskUID, 1, attempt))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func seqs(rs []*model.LogRecord) []uint64 {
	out := make([]uint64, len(rs))
	for i, r := range rs {
		out[i] = r.Seq()
	}
	return out
}

func span(first, count uint64) []uint64 {
	out := make([]uint64, count)
	for i := range out {
		out[i] = first + uint64(i)
	}
	return out
}

func bytesOf(rs []*model.LogRecord) int64 {
	var n int64
	for _, r := range rs {
		n += r.Size()
	}
	return n
}

func usage(t *testing.T, store storage.Storage) storage.LogUsage {
	t.Helper()
	u, err := store.ScanLogUsage(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func nextLogID(t *testing.T, store storage.Storage) uint64 {
	t.Helper()
	meta, err := store.GetStoreMeta(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return meta.NextLogID()
}

// Append gives the records of each call the next IDs of the store meta, in the
// order given, and the time of the call; a tail reads them in that order. A
// record of another agent fails the call, which then stores nothing.
func TestAppendAssignsIncreasingIDs(t *testing.T) {
	eachBackend(t, func(t *testing.T, store storage.Storage, _ int64) {
		ctx, c := t.Context(), newClock()
		svc := resumed(t, store, logs.Config{}, c)
		first := []*model.LogRecord{rec(t, 1, 3, 70), rec(t, 1, 7, 70), rec(t, 1, 9, 70)}
		if err := svc.Append(ctx, agentID, first); err != nil {
			t.Fatal(err)
		}
		c.add(time.Second)
		if err := svc.Append(ctx, agentID, []*model.LogRecord{rec(t, 2, 1, 80), rec(t, 1, 10, 70)}); err != nil {
			t.Fatal(err)
		}
		if err := svc.Append(ctx, agentID, nil); err != nil {
			t.Fatalf("an empty batch: %v", err)
		}

		got, err := svc.Tail(ctx, agentID, taskUID, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]uint64, len(got))
		for i, r := range got {
			ids[i] = r.ID()
		}
		if !slices.Equal(ids, []uint64{1, 2, 3, 4, 5}) || !slices.Equal(seqs(got), []uint64{3, 7, 9, 1, 10}) {
			t.Fatalf("tail: IDs %v, sequences %v; want IDs 1 to 5 in the order appended", ids, seqs(got))
		}
		for i, r := range got {
			if want := epoch.Add(time.Duration(i/3) * time.Second); !r.ReceivedAt().Equal(want) || r.AgentID() != agentID {
				t.Errorf("record %d received at %v by %q, want %v by %q", r.ID(), r.ReceivedAt(), r.AgentID(), want, agentID)
			}
		}
		if got, err := svc.Tail(ctx, agentID, taskUID, 3, 1); err != nil || len(got) != 1 || got[0].ID() != 4 {
			t.Fatalf("tail after 3, one record: %v, %v; want record 4", got, err)
		}
		if n := nextLogID(t, store); n != 5 {
			t.Fatalf("the store meta issued log IDs up to %d, want 5", n)
		}

		other := rec(t, 1, 11, 70, func(p *model.LogRecordParams) { p.AgentID = "agent-b" })
		for name, batch := range map[string][]*model.LogRecord{
			"another agent's record": {rec(t, 1, 11, 70), other},
			"a nil record":           {rec(t, 1, 11, 70), nil},
		} {
			if err := svc.Append(ctx, agentID, batch); !errors.Is(err, storage.ErrInvalidArgument) {
				t.Errorf("%s: err = %v, want ErrInvalidArgument", name, err)
			}
		}
		if err := svc.Append(ctx, "", []*model.LogRecord{rec(t, 1, 11, 70)}); !errors.Is(err, storage.ErrInvalidArgument) {
			t.Errorf("no agent: err = %v, want ErrInvalidArgument", err)
		}
		if n := nextLogID(t, store); n != 5 {
			t.Fatalf("the refused appends issued log IDs up to %d, want 5", n)
		}
	})
}

// 3 MiB of one run, with max_run_bytes 1 MiB, leaves the newest 1 MiB of it;
// another run of the task keeps all of its records.
func TestRunTailKeepsLastMaxRunBytes(t *testing.T) {
	eachBackend(t, func(t *testing.T, store storage.Storage, unit int64) {
		n := int(unit / kib)
		svc := resumed(t, store, logs.Config{MaxRunBytes: unit}, newClock())
		appendRun(t, svc, 1, 10, 10, kib)
		appendRun(t, svc, 2, 3*n, n/4, kib)

		kept := runRecords(t, store, 2)
		if b := bytesOf(kept); b > unit {
			t.Fatalf("the run holds %d bytes, over max_run_bytes", b)
		}
		if got := seqs(kept); !slices.Equal(got, span(uint64(2*n), uint64(n))) {
			t.Fatalf("the run kept %d lines, %v to %v; want the newest %d, %d to %d", len(got), got[0], got[len(got)-1], n, 2*n, 3*n-1)
		}
		if got := seqs(runRecords(t, store, 1)); !slices.Equal(got, span(0, 10)) {
			t.Fatalf("the other run kept lines %v, want all ten", got)
		}
		if u := usage(t, store); u.Bytes != int64(10+n)*kib {
			t.Fatalf("the logs hold %d bytes, want %d", u.Bytes, int64(10+n)*kib)
		}
	})
}

// With max_bytes 2 MiB, five runs of 1 MiB, one after the other, leave the
// newest two: the runs appended to least recently leave whole.
func TestTotalBudgetEvictsOldestRuns(t *testing.T) {
	eachBackend(t, func(t *testing.T, store storage.Storage, unit int64) {
		n := int(unit / kib)
		svc := resumed(t, store, logs.Config{MaxBytes: 2 * unit, MaxRunBytes: unit}, newClock())
		for attempt := uint32(1); attempt <= 5; attempt++ {
			appendRun(t, svc, attempt, n, n/4, kib)
		}
		if u := usage(t, store); u.Bytes > 2*unit {
			t.Fatalf("the logs hold %d bytes, over max_bytes", u.Bytes)
		}
		for attempt := uint32(1); attempt <= 3; attempt++ {
			if got := runRecords(t, store, attempt); len(got) != 0 {
				t.Errorf("run %d kept %d records, want none", attempt, len(got))
			}
		}
		for attempt := uint32(4); attempt <= 5; attempt++ {
			if got := seqs(runRecords(t, store, attempt)); !slices.Equal(got, span(0, uint64(n))) {
				t.Errorf("run %d kept %d records, want all %d", attempt, len(got), n)
			}
		}
	})
}

// The total budget evicts whole the runs appended to least recently: a run that
// started first and is still appended to stays, and one that started later and
// took no record since goes.
func TestTotalBudgetEvictsLeastRecentlyAppendedRuns(t *testing.T) {
	eachBackend(t, func(t *testing.T, store storage.Storage, unit int64) {
		ctx, n := t.Context(), int(unit/kib)
		svc := resumed(t, store, logs.Config{MaxBytes: 2 * unit, MaxRunBytes: unit}, newClock())
		for _, batch := range [][]*model.LogRecord{
			lines(t, 1, 0, n/2, kib),           // a long-lived run starts
			lines(t, 2, 0, n, kib),             // another run, whole
			lines(t, 1, uint64(n/2), n/4, kib), // the long-lived run goes on
			lines(t, 3, 0, n/2, kib),           // a third run passes the budget
		} {
			if err := svc.Append(ctx, agentID, batch); err != nil {
				t.Fatal(err)
			}
		}
		if got := seqs(runRecords(t, store, 1)); !slices.Equal(got, span(0, uint64(3*n/4))) {
			t.Errorf("the run still appended to kept %d lines, want all %d", len(got), 3*n/4)
		}
		if got := runRecords(t, store, 2); len(got) != 0 {
			t.Errorf("the run appended to least recently kept %d records, want none", len(got))
		}
		if got := seqs(runRecords(t, store, 3)); !slices.Equal(got, span(0, uint64(n/2))) {
			t.Errorf("the newest run kept %d lines, want all %d", len(got), n/2)
		}
		if u := usage(t, store); u.Bytes != int64(n/2+n/4+n/2)*kib {
			t.Errorf("the logs hold %d bytes, want %d", u.Bytes, int64(n/2+n/4+n/2)*kib)
		}
	})
}

// Prune drops the records received before the retention, and only those: a
// run received on both sides of it keeps its later records. A run gone is
// forgotten, so its records sent again are stored again.
func TestPruneDropsOlderThanRetention(t *testing.T) {
	eachBackend(t, func(t *testing.T, store storage.Storage, _ int64) {
		ctx, c := t.Context(), newClock()
		svc := resumed(t, store, logs.Config{Retention: 7 * 24 * time.Hour}, c)
		old := lines(t, 1, 0, 10, 100)
		if err := svc.Append(ctx, agentID, old); err != nil {
			t.Fatal(err)
		}
		if err := svc.Append(ctx, agentID, lines(t, 2, 0, 5, 100)); err != nil {
			t.Fatal(err)
		}
		c.add(6 * 24 * time.Hour)
		if err := svc.Append(ctx, agentID, lines(t, 2, 5, 5, 100)); err != nil {
			t.Fatal(err)
		}
		if err := svc.Append(ctx, agentID, lines(t, 3, 0, 3, 100)); err != nil {
			t.Fatal(err)
		}

		c.add(24*time.Hour + time.Hour)
		for range 2 {
			if err := svc.Prune(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if got := runRecords(t, store, 1); len(got) != 0 {
			t.Errorf("the old run kept %d records, want none", len(got))
		}
		if got := seqs(runRecords(t, store, 2)); !slices.Equal(got, span(5, 5)) {
			t.Errorf("the run across the retention kept lines %v, want 5 to 9", got)
		}
		if got := seqs(runRecords(t, store, 3)); !slices.Equal(got, span(0, 3)) {
			t.Errorf("the new run kept lines %v, want 0 to 2", got)
		}
		if u := usage(t, store); !u.Oldest.Equal(epoch.Add(6*24*time.Hour)) || u.Bytes != 8*100 {
			t.Errorf("usage after the prune: %d bytes, oldest %v; want 800 bytes, the oldest six days in", u.Bytes, u.Oldest)
		}

		if err := svc.Append(ctx, agentID, old); err != nil {
			t.Fatal(err)
		}
		if got := seqs(runRecords(t, store, 1)); !slices.Equal(got, span(0, 10)) {
			t.Errorf("the pruned run sent again kept lines %v, want 0 to 9", got)
		}
	})
}

// A node that leads again counts on Resume what another leader wrote meanwhile,
// and holds the budget with it.
func TestResumeRecountsAfterLeadership(t *testing.T) {
	eachBackend(t, func(t *testing.T, store storage.Storage, unit int64) {
		n := int(unit / kib)
		cfg, c := logs.Config{MaxBytes: 2 * unit, MaxRunBytes: unit}, newClock()
		a := resumed(t, store, cfg, c)
		appendRun(t, a, 1, n, n/4, kib)

		b := resumed(t, store, cfg, c)
		appendRun(t, b, 2, n, n/4, kib)

		if err := a.Resume(t.Context()); err != nil {
			t.Fatal(err)
		}
		appendRun(t, a, 3, n, n/4, kib)
		if u := usage(t, store); u.Bytes > 2*unit {
			t.Fatalf("the logs hold %d bytes, over max_bytes", u.Bytes)
		}
		if got := runRecords(t, store, 1); len(got) != 0 {
			t.Errorf("the oldest run kept %d records, want none", len(got))
		}
		for _, attempt := range []uint32{2, 3} {
			if got := runRecords(t, store, attempt); len(got) != n {
				t.Errorf("run %d kept %d records, want all %d", attempt, len(got), n)
			}
		}
	})
}

// Append and Prune refuse, with a retryable error, until Resume counted the
// logs in the current leadership term: before the first, and once the term
// Resume ran in ended.
func TestAppendRefusesUntilResumed(t *testing.T) {
	eachBackend(t, func(t *testing.T, store storage.Storage, _ int64) {
		ctx := t.Context()
		svc := logs.New(store, logs.Config{}, newClock().now)
		refused := func(when string) {
			t.Helper()
			for name, err := range map[string]error{
				"Append": svc.Append(ctx, agentID, []*model.LogRecord{rec(t, 1, 1, 70)}),
				"Prune":  svc.Prune(ctx),
			} {
				if !errors.Is(err, logs.ErrNotResumed) || !errors.Is(err, storage.ErrUnavailable) {
					t.Errorf("%s %s: err = %v, want ErrNotResumed, which is ErrUnavailable", name, when, err)
				}
			}
		}
		refused("before Resume")

		term, end := context.WithCancel(ctx)
		if err := svc.Resume(term); err != nil {
			t.Fatal(err)
		}
		if err := svc.Append(ctx, agentID, []*model.LogRecord{rec(t, 1, 1, 70)}); err != nil {
			t.Fatalf("Append in the term: %v", err)
		}
		end()
		refused("after the term ended")
		if n := nextLogID(t, store); n != 1 {
			t.Fatalf("the store meta issued log IDs up to %d, want the one record appended in the term", n)
		}

		if err := svc.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		if err := svc.Append(ctx, agentID, []*model.LogRecord{rec(t, 1, 2, 70)}); err != nil {
			t.Fatalf("Append in the next term: %v", err)
		}
	})
}

// Append to a store whose leader has yet to create its store meta is refused
// with storage.ErrNoStoreMeta, a retryable ErrUnavailable, and stores nothing.
func TestAppendWithoutStoreMetaIsUnavailable(t *testing.T) {
	store := inmemory.New()
	svc := resumed(t, store, logs.Config{}, newClock())
	err := svc.Append(t.Context(), agentID, []*model.LogRecord{rec(t, 1, 1, 70)})
	if !errors.Is(err, storage.ErrNoStoreMeta) || !errors.Is(err, storage.ErrUnavailable) || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Append without a store meta: %v, want ErrNoStoreMeta, an ErrUnavailable and no ErrNotFound", err)
	}
	got, err := store.ListLogRecords(t.Context(), storage.LogQuery{AgentID: agentID, TaskUID: taskUID, Limit: 10})
	if err != nil || len(got) != 0 {
		t.Fatalf("the refused append stored %d records: %v", len(got), err)
	}
}

// A batch sent again is stored once, and one that overlaps the last keeps only
// its new lines: a line at or below the highest sequence stored for its run and
// stream is dropped, as is a second start or end of a run; a lagged record is
// kept as sent. Dropped records take no ID.
func TestAppendDropsResentRecords(t *testing.T) {
	eachBackend(t, func(t *testing.T, store storage.Storage, _ int64) {
		ctx := t.Context()
		svc := resumed(t, store, logs.Config{}, newClock())
		batch := resentBatch(t)
		for range 2 {
			if err := svc.Append(ctx, agentID, batch); err != nil {
				t.Fatal(err)
			}
		}
		if got := describe(runRecords(t, store, 1)); !slices.Equal(got, []string{"started", "1:1", "1:2", "2:1", "finished"}) {
			t.Fatalf("the batch sent twice is stored as %v", got)
		}
		if n := nextLogID(t, store); n != 5 {
			t.Fatalf("the store meta issued log IDs up to %d, want 5", n)
		}

		if err := svc.Append(ctx, agentID, overlapping(t)); err != nil {
			t.Fatal(err)
		}
		if got := describe(runRecords(t, store, 1)); !slices.Equal(got, []string{"started", "1:1", "1:2", "2:1", "finished", "1:3", "2:2", "1:4"}) {
			t.Fatalf("after the overlapping batch the run holds %v", got)
		}

		lag := rec(t, 0, 0, model.LogRecordOverhead, func(p *model.LogRecordParams) {
			p.Kind, p.Generation, p.Stream, p.Line, p.Skipped = model.LogLagged, 0, 0, nil, 9
		})
		for range 2 {
			if err := svc.Append(ctx, agentID, []*model.LogRecord{lag}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := store.ListRunLogRecords(ctx, lag.Run())
		if err != nil || len(got) != 2 {
			t.Fatalf("the lagged record sent twice is stored %d times (%v), want twice", len(got), err)
		}
	})
}

// A service that resumes over records another one appended drops what they
// already hold, as the one that appended them does.
func TestResumeRebuildsResendIndex(t *testing.T) {
	eachBackend(t, func(t *testing.T, store storage.Storage, _ int64) {
		ctx, c := t.Context(), newClock()
		if err := resumed(t, store, logs.Config{}, c).Append(ctx, agentID, resentBatch(t)); err != nil {
			t.Fatal(err)
		}
		next := resumed(t, store, logs.Config{}, c)
		if err := next.Append(ctx, agentID, resentBatch(t)); err != nil {
			t.Fatal(err)
		}
		if err := next.Append(ctx, agentID, overlapping(t)); err != nil {
			t.Fatal(err)
		}
		if got := describe(runRecords(t, store, 1)); !slices.Equal(got, []string{"started", "1:1", "1:2", "2:1", "finished", "1:3", "2:2", "1:4"}) {
			t.Fatalf("the run holds %v", got)
		}
	})
}

// resentBatch is the start of attempt 1, lines 1 and 2 on stdout and line 1 on
// stderr, and its end.
func resentBatch(t *testing.T) []*model.LogRecord {
	exit := int32(0)
	return []*model.LogRecord{
		rec(t, 1, 0, model.LogRecordOverhead, func(p *model.LogRecordParams) { p.Kind, p.Stream, p.Line = model.LogRunStarted, 0, nil }),
		rec(t, 1, 1, 70),
		rec(t, 1, 2, 70),
		rec(t, 1, 1, 70, func(p *model.LogRecordParams) { p.Stream = 2 }),
		rec(t, 1, 0, model.LogRecordOverhead, func(p *model.LogRecordParams) {
			p.Kind, p.Stream, p.Line, p.ExitCode = model.LogRunFinished, 0, nil, &exit
		}),
	}
}

// overlapping repeats lines of resentBatch and adds stdout 3 and 4 and stderr 2,
// stdout 4 twice, and the start and end of the attempt again.
func overlapping(t *testing.T) []*model.LogRecord {
	resent := resentBatch(t)
	return []*model.LogRecord{
		rec(t, 1, 2, 70),
		rec(t, 1, 3, 70),
		resent[0],
		rec(t, 1, 1, 70, func(p *model.LogRecordParams) { p.Stream = 2 }),
		rec(t, 1, 2, 70, func(p *model.LogRecordParams) { p.Stream = 2 }),
		rec(t, 1, 4, 70),
		rec(t, 1, 4, 70),
		resent[4],
	}
}

// describe names records in order: "started", "finished", or a line as
// stream:sequence.
func describe(rs []*model.LogRecord) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		switch r.Kind() {
		case model.LogRunStarted:
			out[i] = "started"
		case model.LogRunFinished:
			out[i] = "finished"
		default:
			out[i] = fmt.Sprintf("%d:%d", r.Stream(), r.Seq())
		}
	}
	return out
}

// At 1 MiB/s, of 2 MiB offered within one second the second MiB is refused,
// with a retry after a second, and taking nothing from the bucket; the bucket
// refills with time. A batch larger than a second's worth passes a full
// bucket, and later batches wait for what it took.
func TestAdmitLimitsIngestRate(t *testing.T) {
	c := newClock()
	svc := logs.New(inmemory.New(), logs.Config{IngestRate: mib}, c.now)
	admit := func(n int64, wantOK bool, wantRetry time.Duration) {
		t.Helper()
		retry, ok := svc.Admit(int(n))
		if ok != wantOK || retry < wantRetry-time.Millisecond || retry > wantRetry+time.Millisecond {
			t.Fatalf("Admit(%d) = %v, %v; want %v, %v", n, retry, ok, wantRetry, wantOK)
		}
	}
	admit(mib, true, 0)
	admit(mib, false, time.Second)
	admit(mib, false, time.Second)
	c.add(500 * time.Millisecond)
	admit(mib, false, 500*time.Millisecond)
	admit(mib/4, true, 0)
	c.add(750 * time.Millisecond)
	admit(mib, true, 0)

	c.add(10 * time.Second)
	admit(3*mib, true, 0)
	admit(mib, false, 3*time.Second)
}

// Refund gives back what Admit took for a batch the logs did not store: at 1
// MiB/s, a MiB refunded lets the next MiB in at once. The bucket holds no more
// than a second's worth after a refund, and a batch larger than that, which
// passed a full bucket and owes the rest, leaves a full bucket once refunded.
func TestRefundGivesBackWhatAdmitTook(t *testing.T) {
	c := newClock()
	svc := logs.New(inmemory.New(), logs.Config{IngestRate: mib}, c.now)
	admit := func(n int64, wantOK bool) {
		t.Helper()
		if _, ok := svc.Admit(int(n)); ok != wantOK {
			t.Fatalf("Admit(%d) = %v, want %v", n, ok, wantOK)
		}
	}
	admit(mib, true)
	admit(mib, false)
	svc.Refund(int(mib))
	admit(mib, true)

	c.add(10 * time.Second)
	svc.Refund(int(mib))
	admit(mib, true)
	admit(mib/2, false)

	c.add(10 * time.Second)
	admit(3*mib, true)
	svc.Refund(int(3 * mib))
	admit(mib, true)
	admit(mib/2, false)
}

// TailStart is where a tail that holds no record yet starts, so that it sends
// the newest records of the task whose bytes stay within a budget, the newest
// one whatever its size: the ID before the oldest of them, 0 when the task
// holds no more than the budget, or no record. It reads the records newest
// first, a page after another.
func TestTailStartKeepsTheNewestWithinBudget(t *testing.T) {
	eachBackend(t, func(t *testing.T, store storage.Storage, _ int64) {
		ctx := t.Context()
		svc := resumed(t, store, logs.DefaultConfig(), newClock())
		start := func(budget int64) uint64 {
			t.Helper()
			after, err := svc.TailStart(ctx, agentID, taskUID, budget)
			if err != nil {
				t.Fatal(err)
			}
			return after
		}
		if got := start(kib); got != 0 {
			t.Fatalf("TailStart of a task without records: %d, want 0", got)
		}
		const count, size = 1500, 100
		if err := svc.Append(ctx, agentID, lines(t, 1, 0, count, size)); err != nil {
			t.Fatal(err)
		}
		oldest, err := svc.Tail(ctx, agentID, taskUID, 0, 1)
		if err != nil || len(oldest) != 1 {
			t.Fatalf("Tail of the oldest record: %d records, %v", len(oldest), err)
		}
		// One batch takes consecutive IDs: the i-th oldest record has id(i).
		id := func(i int) uint64 { return oldest[0].ID() + uint64(i) }
		for _, tc := range []struct {
			name   string
			budget int64
			want   uint64
		}{
			{"a budget that holds every record", count * size, 0},
			{"a budget over every record", count*size + size/2, 0},
			{"a budget of the newest 1200", 1200 * size, id(count - 1201)},
			{"a budget short of the 1201st newest", 1201*size - 1, id(count - 1201)},
			{"a budget of the newest 300", 300 * size, id(count - 301)},
			{"a budget below the newest record", size / 2, id(count - 2)},
			{"no budget", 0, id(count - 2)},
		} {
			if got := start(tc.budget); got != tc.want {
				t.Errorf("%s: TailStart %d, want %d", tc.name, got, tc.want)
			}
		}
	})
}
