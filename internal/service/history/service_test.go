package history

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
)

// counting wraps a store, or the handle of one of its transactions, and counts the
// passes over its rows: every Scan* and List* call, which is also what the
// storage.All* helpers come to. Like the stores it wraps it is a storage.Scanner,
// so a scan stays one pass.
type counting struct {
	storage.Storage
	scans *atomic.Int64
}

func (c counting) ScanAgents(ctx context.Context, f storage.AgentFilter) ([]*model.Agent, error) {
	c.scans.Add(1)
	return storage.AllAgents(ctx, c.Storage, f)
}

func (c counting) ScanRollouts(ctx context.Context, f storage.RolloutFilter) ([]*model.Rollout, error) {
	c.scans.Add(1)
	return storage.AllRollouts(ctx, c.Storage, f)
}

func (c counting) ScanSpecs(ctx context.Context, f storage.SpecFilter) ([]*model.Spec, error) {
	c.scans.Add(1)
	return storage.AllSpecs(ctx, c.Storage, f)
}

func (c counting) ScanExecutions(ctx context.Context, f storage.ExecutionFilter) ([]*model.ExecutionRecord, error) {
	c.scans.Add(1)
	return storage.AllExecutions(ctx, c.Storage, f)
}

func (c counting) ListAgents(ctx context.Context, f storage.AgentFilter, o storage.ListOptions) (*storage.AgentListResult, error) {
	c.scans.Add(1)
	return c.Storage.ListAgents(ctx, f, o)
}

func (c counting) ListRollouts(ctx context.Context, f storage.RolloutFilter, o storage.ListOptions) (*storage.RolloutListResult, error) {
	c.scans.Add(1)
	return c.Storage.ListRollouts(ctx, f, o)
}

func (c counting) ListSpecs(ctx context.Context, f storage.SpecFilter, o storage.ListOptions) (*storage.SpecListResult, error) {
	c.scans.Add(1)
	return c.Storage.ListSpecs(ctx, f, o)
}

func (c counting) ListExecutions(ctx context.Context, f storage.ExecutionFilter, o storage.ListOptions) (*storage.ExecutionListResult, error) {
	c.scans.Add(1)
	return c.Storage.ListExecutions(ctx, f, o)
}

// countedStore counts the transactions opened and the passes over the rows made
// inside them or outside, and fails transactions on demand.
type countedStore struct {
	counting
	transactions int
	failure      error // fails each transaction before it runs
	rollback     error // fails each transaction after its work, which rolls back
	landed       error // fails each transaction after it committed, as a timeout does whose write still lands
}

func (s *countedStore) WithTx(ctx context.Context, fn func(storage.Storage) error) error {
	s.transactions++
	if s.failure != nil {
		return s.failure
	}
	err := s.Storage.WithTx(ctx, func(tx storage.Storage) error {
		if err := fn(counting{tx, s.scans}); err != nil {
			return err
		}
		return s.rollback
	})
	if err == nil && s.landed != nil {
		return s.landed
	}
	return err
}

// unreadable is a store that fails to list its executions while err is set. It is
// no storage.Scanner, so the passes the service makes over it are listings.
type unreadable struct {
	storage.Storage
	err error
}

func (u *unreadable) ListExecutions(ctx context.Context, f storage.ExecutionFilter, o storage.ListOptions) (*storage.ExecutionListResult, error) {
	if u.err != nil {
		return nil, u.err
	}
	return u.Storage.ListExecutions(ctx, f, o)
}

func newService(t *testing.T, cfg Config) (*Service, *countedStore) {
	t.Helper()
	store := &countedStore{counting: counting{Storage: inmemory.New(), scans: new(atomic.Int64)}}
	svc, err := New(store, cfg)
	if err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC) }
	return svc, store
}

// captured is a failed attempt of the archive's task, captured at the given time.
func captured(t *testing.T, attempt int, at time.Time) *model.ExecutionRecord {
	t.Helper()
	record, err := model.NewExecutionRecord(model.ExecutionRecordParams{
		AgentID: "agent", AgentName: "Agent", TaskName: "task", TaskUID: "uid",
		Generation: 3, Attempt: uint32(attempt), Status: "failed",
		StartedAtMs: 40, FinishedAtMs: 20,
		WorkloadAPIVersion: "solti.io/v1", WorkloadKind: "SubprocessTask",
		SpecID: "spec", SpecName: "Spec", SourceResourceVersion: "opaque-rv", CapturedAt: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// written is what a write did: the attempts it added, those it found archived
// already, and the rows retention pruned.
type written struct {
	Added, Existing, Pruned int
}

// write archives the given attempts of the archive's task, captured when the
// service's clock reads, as one write (writeRecords).
func write(ctx context.Context, t *testing.T, svc *Service, attempts ...int) (written, error) {
	t.Helper()
	at := svc.now()
	records := make([]*model.ExecutionRecord, 0, len(attempts))
	for _, attempt := range attempts {
		records = append(records, captured(t, attempt, at))
	}
	return writeRecords(ctx, t, svc, records...)
}

// writeRecords archives records as a report does: with RecordInTx in a transaction of
// the service's store, followed by Resume when that transaction fails after
// RecordInTx ran, as report.Service.Apply does. What it did is told by the rows
// before and after it, read past the passes the store counts.
func writeRecords(ctx context.Context, t *testing.T, svc *Service, records ...*model.ExecutionRecord) (written, error) {
	t.Helper()
	before := archived(t, svc.store)
	ran := false
	err := svc.store.WithTx(ctx, func(tx storage.Storage) error {
		ran = true
		return svc.RecordInTx(ctx, tx, records)
	})
	if err != nil {
		if ran {
			svc.Resume()
		}
		return written{}, err
	}
	var w written
	for _, r := range records {
		if before[r.ID()] {
			w.Existing++
		} else {
			w.Added++
		}
	}
	w.Pruned = len(before) + w.Added - len(archived(t, svc.store))
	return w, nil
}

// archived returns the IDs of the rows of s, read past the passes that a
// countedStore counts.
func archived(t *testing.T, s storage.Storage) map[string]bool {
	t.Helper()
	if c, ok := s.(*countedStore); ok {
		s = c.counting.Storage
	}
	ids := make(map[string]bool)
	for _, row := range all(t, s) {
		ids[row.ID()] = true
	}
	return ids
}

// recordAlone archives records with RecordInTx in a transaction of the store
// under s, outside its counters, so that writes may run at once: what a report
// does, without a test's helpers, which may not fail a test from a goroutine.
func recordAlone(ctx context.Context, svc *Service, s *countedStore, records ...*model.ExecutionRecord) error {
	return s.counting.Storage.WithTx(ctx, func(tx storage.Storage) error { return svc.RecordInTx(ctx, tx, records) })
}

func all(t *testing.T, s storage.Storage) []*model.ExecutionRecord {
	t.Helper()
	rows, err := storage.AllExecutions(context.Background(), s, nil)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// A write archives each attempt once: writing it again adds nothing and keeps
// the time it was first captured, and an idle archive is not pruned.
func TestWriteArchivesOnceAndKeepsTheFirstCapture(t *testing.T) {
	svc, store := newService(t, Config{})
	result, err := write(context.Background(), t, svc, 1, 3)
	if err != nil || result.Added != 2 || store.transactions != 1 {
		t.Fatalf("write=%+v err=%v tx=%d", result, err, store.transactions)
	}
	rows := all(t, store)
	if len(rows) != 2 {
		t.Fatal(len(rows))
	}
	first := rows[0].Params()
	svc.now = func() time.Time { return time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC) }
	result, err = write(context.Background(), t, svc, 1, 3)
	if err != nil || result.Added != 0 || result.Existing != 2 {
		t.Fatalf("repeat rewrote archive %+v %v", result, err)
	}
	got, _ := store.GetExecution(context.Background(), rows[0].ID())
	if !got.CapturedAt().Equal(first.CapturedAt) {
		t.Fatal("first observation renewed")
	}
	opened := store.transactions
	if pruned, err := svc.Prune(context.Background()); err != nil || pruned != 0 || store.transactions != opened {
		t.Fatal("idle retention opened a transaction")
	}
}

// A write whose transaction fails archives nothing and reports nothing added.
func TestFailedTransactionDoesNotPublish(t *testing.T) {
	svc, s := newService(t, Config{})
	s.failure = errors.New("store commit failed")
	result, err := write(context.Background(), t, svc, 1)
	if err == nil || result.Added != 0 || len(all(t, s)) != 0 {
		t.Fatalf("failed commit reported success %+v %v", result, err)
	}
}

func TestRetentionUsesFirstCaptureAgeCountAndLogicalPayload(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	for _, policy := range []string{"age", "count", "bytes"} {
		t.Run(policy, func(t *testing.T) {
			cfg := DefaultConfig()
			switch policy {
			case "age":
				cfg.Retention = time.Hour
			case "count":
				cfg.MaxRecords = 1
			}
			svc, s := newService(t, cfg)
			var records []*model.ExecutionRecord
			for i, offset := range []time.Duration{-2 * time.Hour, -time.Minute} {
				p := model.ExecutionRecordParams{AgentID: "a", TaskName: "t", TaskUID: "u", Generation: 1, Attempt: uint32(i + 1), Status: "failed", CapturedAt: now.Add(offset)}
				record, err := model.NewExecutionRecord(p)
				if err != nil {
					t.Fatal(err)
				}
				records = append(records, record)
				if err := s.UpsertExecution(context.Background(), record); err != nil {
					t.Fatal(err)
				}
			}
			if policy == "bytes" {
				svc.cfg.MaxBytes = records[1].SizeBytes()
			}
			n, err := svc.Prune(context.Background())
			rows := all(t, s)
			if err != nil || n != 1 || len(rows) != 1 || rows[0].Attempt() != 2 {
				t.Fatalf("retention n=%d rows=%d err=%v", n, len(rows), err)
			}
			if _, err := svc.Prune(context.Background()); err != nil || s.transactions != 1 {
				t.Fatal("unchanged pruning opened another write")
			}
		})
	}
}

func TestNewInsertAndRetentionAreAtomic(t *testing.T) {
	svc, s := newService(t, Config{MaxRecords: 1})
	if _, err := write(context.Background(), t, svc, 1); err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return time.Date(2026, 10, 2, 13, 0, 0, 0, time.UTC) }
	result, err := write(context.Background(), t, svc, 2)
	rows := all(t, s)
	if err != nil || result.Added != 1 || result.Pruned != 1 || len(rows) != 1 || rows[0].Attempt() != 2 || s.transactions != 2 {
		t.Fatalf("atomic retention %+v rows=%d tx=%d err=%v", result, len(rows), s.transactions, err)
	}
}

func TestListIsOfflineAndValidatesBoundedCanonicalFilters(t *testing.T) {
	svc, s := newService(t, Config{})
	if _, err := write(context.Background(), t, svc, 1); err != nil {
		t.Fatal(err)
	}
	page, err := svc.List(context.Background(), ListQuery{Criteria: storage.ExecutionQueryCriteria{AgentID: "agent", TaskUID: "uid", Statuses: []string{"failed"}}})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("offline history %v %v", page, err)
	}
	for _, criteria := range []storage.ExecutionQueryCriteria{{TaskName: strings.Repeat("x", 513)}, {TaskUID: string([]byte{0xff})}, {Statuses: []string{"running"}}} {
		if _, err := svc.List(context.Background(), ListQuery{Criteria: criteria}); !errors.Is(err, storage.ErrInvalidArgument) {
			t.Fatalf("bad filter accepted %v", err)
		}
	}
	if len(all(t, s)) != 1 {
		t.Fatal("query erased archived rows")
	}
}

func TestConfigRejectsNegativeRatherThanHidingIt(t *testing.T) {
	if err := (Config{}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []Config{{Retention: -time.Second}, {MaxRecords: -1}, {MaxBytes: -1}} {
		if err := cfg.Validate(); err == nil {
			t.Fatal("negative configuration accepted")
		}
	}
}

// failedRow is a failed attempt of a task, captured at the given time.
func failedRow(attempt int, uid string, at time.Time) (*model.ExecutionRecord, error) {
	return model.NewExecutionRecord(model.ExecutionRecordParams{AgentID: "a", TaskName: "t", TaskUID: uid, Generation: 1, Attempt: uint32(attempt), Status: "failed", CapturedAt: at})
}

// put stores a failed attempt of a task, captured at the given time, behind the
// service: the way rows reach a store that the service did not write to.
func put(t *testing.T, s storage.Storage, attempt int, at time.Time) {
	t.Helper()
	record, err := failedRow(attempt, "u", at)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertExecution(context.Background(), record); err != nil {
		t.Fatal(err)
	}
}

// restart is a new service over the store of an earlier one, on the same clock.
func restart(t *testing.T, s storage.Storage, cfg Config) *Service {
	t.Helper()
	svc, err := New(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC) }
	return svc
}

// attempts lists the attempt numbers of rows, ascending.
func attempts(rows []*model.ExecutionRecord) []int {
	var out []int
	for _, row := range rows {
		out = append(out, int(row.Attempt()))
	}
	slices.Sort(out)
	return out
}

// held is what svc counted.
func held(svc *Service) usage {
	_ = svc.gate.Acquire(context.Background(), 1) // a background ctx is never done
	defer svc.gate.Release(1)
	return svc.usage
}

// truth counts the rows of s afresh, without the service.
func truth(t *testing.T, s storage.Storage) usage {
	t.Helper()
	var u usage
	for _, row := range all(t, s) {
		u.rows++
		u.bytes += row.SizeBytes()
		if u.oldest.IsZero() || row.CapturedAt().Before(u.oldest) {
			u.oldest = row.CapturedAt()
		}
	}
	return u
}

func sameUsage(a, b usage) bool {
	return a.rows == b.rows && a.bytes == b.bytes && a.oldest.Equal(b.oldest)
}

func TestPruneDoesNotScanWhenWithinLimits(t *testing.T) {
	ctx := context.Background()
	svc, s := newService(t, Config{MaxRecords: 10})
	for i := range 10 {
		put(t, s, i+1, svc.now().Add(-time.Duration(i+1)*time.Hour))
	}
	// Ten rows at a limit of ten, the oldest ten hours old: nothing is due. The
	// first decision counts the history, in one pass.
	if n, err := svc.Prune(ctx); err != nil || n != 0 || s.scans.Load() != 1 {
		t.Fatalf("first prune removed %d rows in %d passes: %v", n, s.scans.Load(), err)
	}
	s.scans.Store(0)
	for range 1000 {
		if n, err := svc.Prune(ctx); err != nil || n != 0 {
			t.Fatalf("idle prune removed %d rows: %v", n, err)
		}
	}
	if scans := s.scans.Load(); scans != 0 || s.transactions != 0 {
		t.Fatalf("1000 idle prunes made %d passes over the rows and opened %d transactions", scans, s.transactions)
	}
}

func TestPruneScansOnceWhenALimitIsCrossed(t *testing.T) {
	for _, limit := range []string{"age", "count", "bytes"} {
		t.Run(limit, func(t *testing.T) {
			ctx := context.Background()
			svc, s := newService(t, Config{})
			now := svc.now()
			for i := range 4 {
				// Attempt 1 is the oldest, captured four hours ago.
				put(t, s, i+1, now.Add(-time.Duration(4-i)*time.Hour))
			}
			size := all(t, s)[0].SizeBytes()
			// A new service counts the history first, then finds the oldest rows in a
			// second pass. One that has counted it needs the second only.
			passes := int64(2)
			switch limit {
			case "age":
				if n, err := svc.Prune(ctx); err != nil || n != 0 {
					t.Fatalf("history within its limits: removed %d: %v", n, err)
				}
				// Past the retention of the oldest row, and of no other.
				svc.now = func() time.Time { return now.Add(DefaultConfig().Retention - 3*time.Hour - 30*time.Minute) }
				passes = 1
			case "count":
				svc = restart(t, s, Config{MaxRecords: 3})
			case "bytes":
				svc = restart(t, s, Config{MaxBytes: 3 * size})
			}
			s.scans.Store(0)
			if n, err := svc.Prune(ctx); err != nil || n != 1 || s.scans.Load() != passes {
				t.Fatalf("removed %d rows in %d passes, want 1 in %d: %v", n, s.scans.Load(), passes, err)
			}
			if rows := all(t, s); !slices.Equal(attempts(rows), []int{2, 3, 4}) {
				t.Fatalf("kept attempts %v, want the newest three", attempts(rows))
			}
			if !sameUsage(held(svc), truth(t, s)) {
				t.Fatalf("counters %+v, store %+v", held(svc), truth(t, s))
			}
			s.scans.Store(0)
			opened := s.transactions
			for range 100 {
				if _, err := svc.Prune(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if s.scans.Load() != 0 || s.transactions != opened {
				t.Fatalf("pruned history was scanned or written again: %d passes, %d transactions", s.scans.Load(), s.transactions-opened)
			}
		})
	}
}

func TestWriteScansOnlyWhenALimitIsCrossed(t *testing.T) {
	ctx := context.Background()
	svc, s := newService(t, Config{MaxRecords: 3})
	capture := func(hour int, attempts ...int) written {
		t.Helper()
		svc.now = func() time.Time { return time.Date(2026, 10, 2, hour, 0, 0, 0, time.UTC) }
		result, err := write(ctx, t, svc, attempts...)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	capture(1, 1)
	s.scans.Store(0)
	if r := capture(2, 2, 3); r.Added != 2 || r.Pruned != 0 || s.scans.Load() != 0 {
		t.Fatalf("captured within the limit: %+v, %d passes", r, s.scans.Load())
	}
	// A fourth row crosses the limit; one pass finds the oldest row to drop.
	if r := capture(3, 4); r.Added != 1 || r.Pruned != 1 || s.scans.Load() != 1 {
		t.Fatalf("captured over the limit: %+v, %d passes", r, s.scans.Load())
	}
	if rows := all(t, s); !slices.Equal(attempts(rows), []int{2, 3, 4}) {
		t.Fatalf("kept attempts %v, want the newest three", attempts(rows))
	}
	if !sameUsage(held(svc), truth(t, s)) {
		t.Fatalf("counters %+v, store %+v", held(svc), truth(t, s))
	}
}

func TestWriteEnforcesEveryLimitInItsTransaction(t *testing.T) {
	for _, limit := range []string{"age", "count", "bytes"} {
		t.Run(limit, func(t *testing.T) {
			ctx := context.Background()
			svc, s := newService(t, Config{})
			now := svc.now()
			// Two rows are archived, the older of them 90 minutes ago.
			for i, ago := range []time.Duration{90 * time.Minute, 30 * time.Minute} {
				svc.now = func() time.Time { return now.Add(-ago) }
				if _, err := write(ctx, t, svc, i+1); err != nil {
					t.Fatal(err)
				}
			}
			cfg := Config{}
			switch limit {
			case "age":
				cfg.Retention = time.Hour
			case "count":
				cfg.MaxRecords = 2
			case "bytes":
				cfg.MaxBytes = 2 * all(t, s)[0].SizeBytes()
			}
			svc = restart(t, s, cfg)
			result, err := write(ctx, t, svc, 3)
			if err != nil || result.Added != 1 || result.Pruned != 1 {
				t.Fatalf("capture %+v: %v", result, err)
			}
			if rows := all(t, s); !slices.Equal(attempts(rows), []int{2, 3}) {
				t.Fatalf("kept attempts %v, want the newer two", attempts(rows))
			}
			if !sameUsage(held(svc), truth(t, s)) {
				t.Fatalf("counters %+v, store %+v", held(svc), truth(t, s))
			}
		})
	}
}

func TestWriteDropsARowThatIsPastRetentionAtOnce(t *testing.T) {
	svc, s := newService(t, Config{Retention: time.Hour})
	// The row was captured two hours before the write judges it.
	t0 := svc.now()
	svc.now = func() time.Time { return t0.Add(2 * time.Hour) }
	result, err := writeRecords(context.Background(), t, svc, captured(t, 1, t0))
	if err != nil || result.Added != 1 || result.Pruned != 1 || len(all(t, s)) != 0 {
		t.Fatalf("capture %+v: %v", result, err)
	}
	if got := held(svc); got.rows != 0 || got.bytes != 0 || !got.oldest.IsZero() {
		t.Fatalf("counters %+v, want none", got)
	}
}

func TestResumeReadsWhatAnotherNodeWrote(t *testing.T) {
	ctx := context.Background()
	svc, s := newService(t, Config{MaxRecords: 3})
	if n, err := svc.Prune(ctx); err != nil || n != 0 {
		t.Fatalf("empty history: removed %d: %v", n, err)
	}
	// Another node leads for a while and writes five rows, one more hour apart.
	for i := range 5 {
		put(t, s, i+1, svc.now().Add(-time.Duration(5-i)*time.Hour))
	}
	s.scans.Store(0)
	// Nothing has told the service: what it counted is all it knows.
	if n, err := svc.Prune(ctx); err != nil || n != 0 || s.scans.Load() != 0 {
		t.Fatalf("removed %d rows in %d passes before it was told of the writes: %v", n, s.scans.Load(), err)
	}
	svc.Resume()
	// Told, it counts the rows again before it decides, and finds the oldest two.
	if n, err := svc.Prune(ctx); err != nil || n != 2 || s.scans.Load() != 2 {
		t.Fatalf("removed %d rows in %d passes after the writes, want 2 in 2: %v", n, s.scans.Load(), err)
	}
	if rows := all(t, s); !slices.Equal(attempts(rows), []int{3, 4, 5}) {
		t.Fatalf("kept attempts %v, want the newest three", attempts(rows))
	}
	if !sameUsage(held(svc), truth(t, s)) {
		t.Fatalf("counters %+v, store %+v", held(svc), truth(t, s))
	}
	s.scans.Store(0)
	if _, err := svc.Prune(ctx); err != nil || s.scans.Load() != 0 {
		t.Fatalf("a second prune made %d passes: %v", s.scans.Load(), err)
	}
}

func TestFailedTransactionMarksCountersStale(t *testing.T) {
	failure := errors.New("commit failed")
	cases := []struct {
		name    string
		inject  func(*countedStore) // how the next transaction fails
		capture bool                // a write runs it, a prune otherwise
		due     bool                // both rows are past retention by then
		removed int                 // what the next prune removes
		scans   int64               // the passes it makes over the rows
		opened  int                 // the transactions it opens
	}{
		{name: "write fails before it runs", inject: func(s *countedStore) { s.failure = failure }, capture: true},
		{name: "write rolls back", inject: func(s *countedStore) { s.rollback = failure }, capture: true, scans: 1},
		{name: "write commits, then fails", inject: func(s *countedStore) { s.landed = failure }, capture: true, scans: 1},
		{name: "prune fails before it runs", inject: func(s *countedStore) { s.failure = failure }, due: true, removed: 2, scans: 2, opened: 1},
		{name: "prune commits, then fails", inject: func(s *countedStore) { s.landed = failure }, due: true, scans: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, s := newService(t, Config{Retention: 24 * time.Hour})
			now := svc.now()
			put(t, s, 1, now.Add(-time.Hour))
			put(t, s, 2, now.Add(-2*time.Hour))
			if _, err := svc.Prune(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.due {
				svc.now = func() time.Time { return now.Add(25 * time.Hour) }
			}
			tc.inject(s)
			var err error
			if tc.capture {
				_, err = write(ctx, t, svc, 3)
			} else {
				_, err = svc.Prune(ctx)
			}
			if !errors.Is(err, failure) {
				t.Fatalf("the failure was not reported: %v", err)
			}
			// Whether the write landed or not, the service cannot tell once it ran: it
			// counts again. A write that never ran changed nothing.
			s.failure, s.rollback, s.landed = nil, nil, nil
			s.scans.Store(0)
			before := s.transactions
			if n, err := svc.Prune(ctx); err != nil || n != tc.removed || s.scans.Load() != tc.scans || s.transactions-before != tc.opened {
				t.Fatalf("next prune removed %d rows in %d passes and %d transactions, want %d in %d and %d: %v",
					n, s.scans.Load(), s.transactions-before, tc.removed, tc.scans, tc.opened, err)
			}
			if !sameUsage(held(svc), truth(t, s)) {
				t.Fatalf("counters %+v, store %+v", held(svc), truth(t, s))
			}
		})
	}
}

func TestFailedCountLeavesCountersStale(t *testing.T) {
	ctx := context.Background()
	s := &unreadable{Storage: inmemory.New(), err: errors.New("listing failed")}
	svc := restart(t, s, Config{})
	put(t, s, 1, svc.now().Add(-time.Hour))
	if _, err := svc.Prune(ctx); !errors.Is(err, s.err) {
		t.Fatalf("counted a history that could not be read: %v", err)
	}
	s.err = nil
	if n, err := svc.Prune(ctx); err != nil || n != 0 || held(svc).rows != 1 {
		t.Fatalf("prune after the failed count removed %d rows, counted %d: %v", n, held(svc).rows, err)
	}
}

// A Prune waits for the gate only as long as its context lasts, and a wait cut
// short changes nothing. A write never waits for it: RecordInTx only tries it
// (TestRecordInTxDoesNotWaitForRetention).
func TestDeadlineEndsTheWaitForTheGate(t *testing.T) {
	ctx := context.Background()
	svc, s := newService(t, Config{})
	put(t, s, 1, svc.now().Add(-time.Hour))
	put(t, s, 2, svc.now().Add(-2*time.Hour))
	if _, err := svc.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	counted, stored := held(svc), kept(all(t, s))

	// A commit that never ends holds the gate.
	if err := svc.gate.Acquire(ctx, 1); err != nil {
		t.Fatal(err)
	}
	holding := true
	release := func() {
		if holding {
			holding = false
			svc.gate.Release(1)
		}
	}
	defer release()
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	scans, opened := s.scans.Load(), s.transactions
	done := make(chan error, 1)
	go func() {
		_, err := svc.Prune(short)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("returned %v, want its deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("kept waiting for the gate long after its deadline")
	}
	release()

	// A wait that was cut short changed nothing, so the counters are still exact.
	if s.scans.Load() != scans || s.transactions != opened {
		t.Fatalf("the call read %d passes and opened %d transactions", s.scans.Load()-scans, s.transactions-opened)
	}
	if got := held(svc); !sameUsage(got, counted) {
		t.Fatalf("counters %+v, were %+v", got, counted)
	}
	if got := kept(all(t, s)); !slices.Equal(got, stored) {
		t.Fatalf("store holds %v, held %v", got, stored)
	}
	s.scans.Store(0)
	if n, err := svc.Prune(ctx); err != nil || n != 0 || s.scans.Load() != 0 {
		t.Fatalf("prune after the wait removed %d rows in %d passes: %v", n, s.scans.Load(), err)
	}
}

// kept names rows by attempt, capture time and ID, in a fixed order.
func kept(rows []*model.ExecutionRecord) []string {
	var out []string
	for _, row := range rows {
		out = append(out, fmt.Sprintf("%d@%s/%s", row.Attempt(), row.CapturedAt().UTC().Format(time.RFC3339), row.ID()))
	}
	slices.Sort(out)
	return out
}

// retained is what retention keeps of rows at now, by the loop the service ran
// over every row before it kept counters: the oldest row goes while it is past
// retention or a limit is crossed, and of rows captured at one time the lesser ID
// goes first.
func retained(cfg Config, rows []*model.ExecutionRecord, now time.Time) []*model.ExecutionRecord {
	sorted := append([]*model.ExecutionRecord(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].CapturedAt().Equal(sorted[j].CapturedAt()) {
			return sorted[i].ID() < sorted[j].ID()
		}
		return sorted[i].CapturedAt().Before(sorted[j].CapturedAt())
	})
	var bytes int64
	for _, record := range sorted {
		bytes += record.SizeBytes()
	}
	expiredBefore := now.Add(-cfg.Retention)
	for len(sorted) > 0 {
		oldest := sorted[0]
		if !oldest.CapturedAt().Before(expiredBefore) && len(sorted) <= cfg.MaxRecords && bytes <= cfg.MaxBytes {
			break
		}
		sorted = sorted[1:]
		bytes -= oldest.SizeBytes()
	}
	return sorted
}

func TestRetentionHoldsAndCountersStayExactAcrossRandomHistories(t *testing.T) {
	ctx := context.Background()
	size := captured(t, 1, time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)).SizeBytes()
	for seed := range uint64(50) {
		rng := rand.New(rand.NewPCG(seed, 0))
		cfg := Config{
			Retention:  time.Duration(1+rng.IntN(6)) * time.Hour,
			MaxRecords: 1 + rng.IntN(8),
			MaxBytes:   int64(1+rng.IntN(8)) * size,
		}
		svc, s := newService(t, cfg)
		clock := svc.now()
		svc.now = func() time.Time { return clock }
		// What the archive should hold, by the reference loop over the test's own records.
		var reference []*model.ExecutionRecord
		for step := range 30 {
			// The clock mostly moves on; now and then it goes back, as a skewed one does.
			clock = clock.Add(time.Duration(rng.IntN(5)-1) * 30 * time.Minute)
			if rng.IntN(3) == 0 {
				after := retained(cfg, reference, clock)
				n, err := svc.Prune(ctx)
				if err != nil || n != len(reference)-len(after) {
					t.Fatalf("seed %d step %d: prune removed %d rows, reference %d: %v", seed, step, n, len(reference)-len(after), err)
				}
				reference = after
			} else {
				picked := map[int]bool{}
				for range 1 + rng.IntN(4) {
					picked[1+rng.IntN(40)] = true
				}
				// One write stamps all the rows it adds with one time, so they tie.
				var runs []int
				var incoming []*model.ExecutionRecord
				for _, attempt := range slices.Sorted(maps.Keys(picked)) {
					runs = append(runs, attempt)
					record := captured(t, attempt, clock)
					if !slices.ContainsFunc(reference, func(r *model.ExecutionRecord) bool { return r.ID() == record.ID() }) {
						incoming = append(incoming, record)
					}
				}
				result, err := write(ctx, t, svc, runs...)
				if err != nil {
					t.Fatalf("seed %d step %d: %v", seed, step, err)
				}
				// Every write judges the archive at its time, one of rows all archived
				// already included: RecordInTx enforces retention in the report's
				// transaction.
				after := retained(cfg, append(slices.Clone(reference), incoming...), clock)
				pruned := len(reference) + len(incoming) - len(after)
				reference = after
				if result.Added != len(incoming) || result.Existing != len(runs)-len(incoming) || result.Pruned != pruned {
					t.Fatalf("seed %d step %d: write %+v, reference added %d existing %d pruned %d", seed, step, result, len(incoming), len(runs)-len(incoming), pruned)
				}
			}
			rows := all(t, s)
			if !slices.Equal(kept(rows), kept(reference)) {
				t.Fatalf("seed %d step %d: store holds attempts %v, reference %v", seed, step, attempts(rows), attempts(reference))
			}
			if !sameUsage(held(svc), truth(t, s)) {
				t.Fatalf("seed %d step %d: counters %+v, store %+v", seed, step, held(svc), truth(t, s))
			}
			got := truth(t, s)
			if got.rows > cfg.MaxRecords || got.bytes > cfg.MaxBytes || (got.rows > 0 && got.oldest.Before(clock.Add(-cfg.Retention))) {
				t.Fatalf("seed %d step %d: %d rows, %d bytes, oldest %v kept at %v under %+v", seed, step, len(rows), got.bytes, got.oldest, clock, cfg)
			}
		}
	}
}

func TestConcurrentWritesKeepCountersExact(t *testing.T) {
	ctx := context.Background()
	const writers, each, limit = 8, 25, 40
	svc, s := newService(t, Config{MaxRecords: limit})
	base := svc.now()
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for j := range each {
				n := w*each + j
				// Attempt n+1 is captured n seconds before attempt writers*each.
				record, err := model.NewExecutionRecord(model.ExecutionRecordParams{AgentID: "a", TaskName: "t", TaskUID: "u", Generation: 1, Attempt: uint32(n + 1), Status: "failed", CapturedAt: base.Add(-time.Duration(writers*each-n) * time.Second)})
				if err != nil {
					t.Error(err)
					return
				}
				if err := recordAlone(ctx, svc, s, record); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	rows := all(t, s)
	got := attempts(rows)
	if len(got) != limit || got[0] != writers*each-limit+1 {
		t.Fatalf("kept %d rows from attempt %v, want the newest %d", len(got), got[:1], limit)
	}
	if !sameUsage(held(svc), truth(t, s)) {
		t.Fatalf("counters %+v, store %+v", held(svc), truth(t, s))
	}
}

func TestResumeRacingDecisionsKeepsCountersExact(t *testing.T) {
	ctx := context.Background()
	const writers, each, foreign = 4, 25, 50
	svc, s := newService(t, Config{MaxRecords: 1000})
	base := svc.now()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			<-start
			for j := range each {
				n := w*each + j
				record, err := failedRow(n+1, "u", base.Add(-time.Duration(n)*time.Second))
				if err != nil {
					t.Error(err)
					return
				}
				if err := recordAlone(ctx, svc, s, record); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for range 2 {
		wg.Go(func() {
			<-start
			for range 100 {
				if _, err := svc.Prune(ctx); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	// Another node writes, and each of its writes is followed by the Resume that
	// reports it. Other Resumes report nothing.
	wg.Go(func() {
		<-start
		for j := range foreign {
			record, err := failedRow(j+1, "foreign", base.Add(-time.Duration(j)*time.Second))
			if err != nil {
				t.Error(err)
				return
			}
			if err := s.UpsertExecution(ctx, record); err != nil {
				t.Error(err)
				return
			}
			svc.Resume()
		}
	})
	for range 2 {
		wg.Go(func() {
			<-start
			for range 200 {
				svc.Resume()
			}
		})
	}
	close(start)
	wg.Wait()
	// One more decision, with no Resume of its own, settles what the others left
	// pending: every write was reported after it was made, so none is missed.
	if _, err := svc.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	want := truth(t, s)
	if want.rows != writers*each+foreign {
		t.Fatalf("store holds %d rows, want %d", want.rows, writers*each+foreign)
	}
	if got := held(svc); !sameUsage(got, want) {
		t.Fatalf("counters %+v, store %+v", got, want)
	}
}

// RecordInTx archives within the transaction of its caller, through the
// transaction's handle alone: the rows land when the caller commits, with what
// else the caller wrote, and with nothing when it rolls back. It skips a run
// archived already, a resend of the same report, and enforces retention in the
// same transaction: past MaxRecords the oldest captures leave.
func TestRecordInTxArchivesInTheCallersTransaction(t *testing.T) {
	ctx := context.Background()
	svc, store := newService(t, Config{MaxRecords: 3})
	t0 := svc.now()
	errRollback := errors.New("the caller rolls back")

	// The caller rolls back: nothing lands, and the counters the service moved
	// are counted again once the caller says so (Resume).
	err := store.WithTx(ctx, func(tx storage.Storage) error {
		if err := svc.RecordInTx(ctx, tx, []*model.ExecutionRecord{captured(t, 1, t0)}); err != nil {
			return err
		}
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatalf("WithTx: %v, want the caller's rollback", err)
	}
	svc.Resume()
	if rows := all(t, store); len(rows) != 0 {
		t.Fatalf("the rolled back transaction archived %d rows", len(rows))
	}

	for attempt, at := range map[int]time.Time{1: t0.Add(-3 * time.Minute), 2: t0.Add(-2 * time.Minute), 3: t0.Add(-time.Minute)} {
		err := store.WithTx(ctx, func(tx storage.Storage) error {
			return svc.RecordInTx(ctx, tx, []*model.ExecutionRecord{captured(t, attempt, at)})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// A resend of attempt 3 and a fourth attempt: the resend is skipped, and
	// the fourth pushes the oldest, attempt 1, out of the three the archive
	// keeps.
	err = store.WithTx(ctx, func(tx storage.Storage) error {
		return svc.RecordInTx(ctx, tx, []*model.ExecutionRecord{captured(t, 3, t0), captured(t, 4, t0)})
	})
	if err != nil {
		t.Fatal(err)
	}
	var attempts []uint32
	for _, row := range all(t, store) {
		attempts = append(attempts, row.Attempt())
	}
	slices.Sort(attempts)
	if !slices.Equal(attempts, []uint32{2, 3, 4}) {
		t.Fatalf("archived attempts %v, want 2, 3 and 4", attempts)
	}
	if svc.usage.rows != 3 {
		t.Fatalf("the counters hold %d rows, want 3", svc.usage.rows)
	}
}

// holdingTxStore is a store whose transactions, like those of every store, run
// one at a time: a transaction waits for the one in flight.
type holdingTxStore struct {
	storage.Storage
	mu sync.Mutex
}

func (s *holdingTxStore) WithTx(ctx context.Context, fn func(storage.Storage) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Storage.WithTx(ctx, fn)
}

// Retention holds the service's gate across its own transaction, which waits
// for the caller's transaction in flight: RecordInTx inside that transaction
// does not wait for the gate, which would hold both until the caller gave up.
// It archives without the retention pass, and the next decision counts the
// archive again and enforces the limits.
func TestRecordInTxDoesNotWaitForRetention(t *testing.T) {
	ctx := context.Background()
	store := &holdingTxStore{Storage: inmemory.New()}
	svc, err := New(store, Config{MaxRecords: 1, Retention: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return t0 }
	// Two rows over a limit of one: the next Prune opens a transaction.
	for attempt := range 2 {
		if err := store.UpsertExecution(ctx, captured(t, attempt+1, t0.Add(-time.Duration(2-attempt)*time.Minute))); err != nil {
			t.Fatal(err)
		}
	}

	inTx := make(chan struct{})
	release := make(chan struct{})
	recorded := make(chan error, 1)
	go func() {
		recorded <- store.WithTx(ctx, func(tx storage.Storage) error {
			close(inTx)
			<-release
			return svc.RecordInTx(ctx, tx, []*model.ExecutionRecord{captured(t, 3, t0)})
		})
	}()
	<-inTx
	pruned := make(chan error, 1)
	go func() {
		_, err := svc.Prune(ctx)
		pruned <- err
	}()
	// Prune takes the gate and waits for the transaction in flight.
	waitUntil(t, func() bool { return !svc.gate.TryAcquire(1) || func() bool { svc.gate.Release(1); return false }() })
	close(release)

	select {
	case err := <-recorded:
		if err != nil {
			t.Fatalf("the caller's transaction: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RecordInTx waited for the gate that retention holds")
	}
	if err := <-pruned; err != nil {
		t.Fatal(err)
	}
	// The next decision counts again and enforces the limit.
	if _, err := svc.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	rows := all(t, store)
	if len(rows) != 1 || rows[0].Attempt() != 3 {
		t.Fatalf("archive after retention: %d rows, want the newest, attempt 3", len(rows))
	}
}

// waitUntil polls cond every millisecond for five seconds at most.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the condition did not hold within 5s")
		}
	}
}
