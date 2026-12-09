// Package logs keeps the captured output of the tasks agents run as bounded
// history.
package logs

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// ErrNotResumed is the error of an append or a prune before Resume counted the
// logs in the current leadership term. It is storage.ErrUnavailable: the call
// succeeds once Resume has run.
var ErrNotResumed = fmt.Errorf("%w: logs: not resumed in this leadership term", storage.ErrUnavailable)

// Service keeps the task logs of a store within the limits of its Config, on
// the replica that leads.
//
// It weighs the limits by a count of the logs that is what ScanLogUsage reads:
// their bytes, the oldest receipt, and per run its bytes, oldest receipt, first
// and last IDs, highest line of each stream and whether its start and end are
// stored.
// Resume counts the store at the start of each leadership term, as another
// replica may have written while this one did not lead; until it has in the
// current term, Append and Prune refuse with ErrNotResumed. A transaction of
// the service moves the count once it committed. One whose commit failed, and
// which may have landed, makes the next call count the store again.
//
// The count also tells a record sent again: an agent sends a batch again after
// a call that may have committed, and a follower forwards a write again after
// a leader handover. Append drops a line at or below the highest sequence
// stored for its run and stream, and a second start or end of a run; it keeps a
// lagged record as sent. That holds as the Solti SDK uploads: within a run each
// stream's lines rise by seq, a failed batch goes again before any later batch
// of its run, and a restarted agent runs its tasks under new UIDs.
//
// There must be one Service per store on a replica: the count knows of the
// writes of its own Service only.
type Service struct {
	store storage.Storage
	cfg   Config
	now   func() time.Time

	// gate orders the appends, prunes and resumes with the count they read and
	// move. A call waits for it as long as its ctx lasts.
	gate  *semaphore.Weighted
	usage storage.LogUsage
	// exact is set while usage is what the store holds.
	exact bool
	// term is the context of the leadership term Resume last ran in, nil before
	// the first.
	term context.Context

	// mu guards tokens, the bytes in the ingest bucket of Admit as of filled.
	mu     sync.Mutex
	tokens float64
	filled time.Time
}

// New returns the Service that keeps the logs of store within cfg, which must
// pass Config.Validate, on the clock now; nil is time.Now.
func New(store storage.Storage, cfg Config, now func() time.Time) *Service {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		panic(err)
	}
	if now == nil {
		now = time.Now
	}
	return &Service{
		store: store, cfg: cfg, now: now,
		gate:   semaphore.NewWeighted(1),
		tokens: float64(cfg.IngestRate), filled: now(),
	}
}

// Append stores recs, records of the agent agentID, in one transaction: it
// drops the records sent again, gives the others the next IDs of the store
// meta, in the order given, and the time of the call, and evicts what the
// limits drop: the oldest records of each run past MaxRunBytes, keeping the
// newest, then, past MaxBytes, the runs appended to least recently, by their
// newest ID, whole. A batch with nothing new writes nothing. A store without
// its store meta refuses the batch with storage.ErrNoStoreMeta.
func (s *Service) Append(ctx context.Context, agentID string, recs []*model.LogRecord) error {
	if agentID == "" {
		return storage.ErrInvalidArgument
	}
	for _, r := range recs {
		if r == nil || r.AgentID() != agentID {
			return storage.ErrInvalidArgument
		}
	}
	if len(recs) == 0 {
		return nil
	}
	if err := s.gate.Acquire(ctx, 1); err != nil {
		return err
	}
	defer s.gate.Release(1)
	if err := s.ready(ctx); err != nil {
		return err
	}
	fresh := s.unsent(recs)
	if len(fresh) == 0 {
		return nil
	}
	now := s.now()
	var next storage.LogUsage
	proposed := false
	err := s.store.WithTx(ctx, func(tx storage.Storage) error {
		meta, err := storage.RequireStoreMeta(ctx, tx)
		if err != nil {
			return err
		}
		first := meta.TakeLogIDs(len(fresh))
		if err := tx.UpsertStoreMeta(ctx, meta); err != nil {
			return err
		}
		stamped := make([]*model.LogRecord, len(fresh))
		runs := make(map[string][]*model.LogRecord)
		for i, r := range fresh {
			p := r.Params()
			p.ID, p.ReceivedAt = first+uint64(i), now
			if stamped[i], err = model.NewLogRecord(p); err != nil {
				return err
			}
			runs[r.Run()] = append(runs[r.Run()], stamped[i])
		}
		if err := tx.AppendLogRecords(ctx, stamped); err != nil {
			return err
		}
		next = s.draft()
		for key, rs := range runs {
			run := grown(next.Runs[key], key, rs)
			if run.Bytes > s.cfg.MaxRunBytes {
				if run, err = s.trimRun(ctx, tx, key); err != nil {
					return err
				}
			}
			setRun(&next, key, run)
		}
		if err := s.trimTotal(ctx, tx, &next); err != nil {
			return err
		}
		next.Oldest = oldest(next.Runs)
		proposed = true
		return nil
	})
	if err != nil {
		if proposed {
			s.exact = false
		}
		return err
	}
	s.usage = next
	return nil
}

// Tail returns the records of the task taskUID of the agent agentID after the
// ID afterID, by ascending ID, limit of them at most (storage.LogQuery). It
// reads the primary of a store with a read replica, whatever ctx says
// (storage.ReadPrimary): a tail reads again once the change feed tells of a
// commit, which the replica may not hold yet.
func (s *Service) Tail(ctx context.Context, agentID, taskUID string, afterID uint64, limit int) ([]*model.LogRecord, error) {
	return s.store.ListLogRecords(storage.ReadPrimary(ctx), storage.LogQuery{AgentID: agentID, TaskUID: taskUID, AfterID: afterID, Limit: limit})
}

// TailStart returns the afterID of a Tail of the task taskUID of the agent
// agentID that sends the task's newest records whose bytes (LogRecord.Size)
// stay within budget, and the newest one whatever its size: the ID of the
// newest record left out, 0 when none is. It reads the records newest first, a
// page of storage.MaxLogLimit after another, so at most budget/64 records and
// a page; and it reads the primary, as Tail does.
func (s *Service) TailStart(ctx context.Context, agentID, taskUID string, budget int64) (uint64, error) {
	ctx = storage.ReadPrimary(ctx)
	q := storage.LogQuery{AgentID: agentID, TaskUID: taskUID, Descending: true, Limit: storage.MaxLogLimit}
	var used int64
	for kept := 0; ; {
		recs, err := s.store.ListLogRecords(ctx, q)
		if err != nil {
			return 0, err
		}
		for _, r := range recs {
			if used += r.Size(); used > budget && kept > 0 {
				return r.ID(), nil
			}
			kept++
		}
		if len(recs) < storage.MaxLogLimit {
			return 0, nil
		}
		q.BeforeID = recs[len(recs)-1].ID()
	}
}

// Prune deletes the records received before the retention, in one
// transaction, which reads only the runs the count says hold one; it opens none
// while the oldest record is within the retention.
func (s *Service) Prune(ctx context.Context) error {
	if err := s.gate.Acquire(ctx, 1); err != nil {
		return err
	}
	defer s.gate.Release(1)
	if err := s.ready(ctx); err != nil {
		return err
	}
	cutoff := s.now().Add(-s.cfg.Retention)
	if len(s.usage.Runs) == 0 || !s.usage.Oldest.Before(cutoff) {
		return nil
	}
	var next storage.LogUsage
	proposed := false
	err := s.store.WithTx(ctx, func(tx storage.Storage) error {
		next = s.draft()
		for key, run := range s.usage.Runs {
			if !run.Oldest.Before(cutoff) {
				continue
			}
			rs, err := tx.ListRunLogRecords(ctx, key)
			if err != nil {
				return err
			}
			var expired []uint64
			kept := make([]*model.LogRecord, 0, len(rs))
			for _, r := range rs {
				if r.ReceivedAt().Before(cutoff) {
					expired = append(expired, r.ID())
				} else {
					kept = append(kept, r)
				}
			}
			if err := tx.DeleteLogRecords(ctx, expired); err != nil {
				return err
			}
			left := storage.MeasureLogs(kept)
			setRun(&next, key, left.Runs[key])
		}
		next.Oldest = oldest(next.Runs)
		proposed = true
		return nil
	})
	if err != nil {
		if proposed {
			s.exact = false
		}
		return err
	}
	s.usage = next
	return nil
}

// Resume counts the logs of the store for the leadership term whose context is
// ctx: until the term ends, Append and Prune run on the count and keep it. The
// runner of the terms calls it at the start of each, once the term's state is
// ready, as another replica may have written while this one did not lead.
func (s *Service) Resume(ctx context.Context) error {
	if err := s.gate.Acquire(ctx, 1); err != nil {
		return err
	}
	defer s.gate.Release(1)
	s.term, s.exact = ctx, false
	return s.count(ctx)
}

// Admit takes n bytes from the ingest bucket, which fills at IngestRate bytes a
// second up to a second's worth. It reports false, and how long until the bytes
// fit, when they do not, and then takes nothing. A batch of more than a
// second's worth passes a full bucket, which then owes the rest.
func (s *Service) Admit(n int) (time.Duration, bool) {
	if n <= 0 {
		return 0, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refill()
	rate := float64(s.cfg.IngestRate)
	if need := min(float64(n), rate); s.tokens < need {
		return time.Duration((need - s.tokens) / rate * float64(time.Second)), false
	}
	s.tokens -= float64(n)
	return 0, true
}

// Refund gives back to the ingest bucket n bytes that Admit took for a batch
// the logs did not store, as its append failed. The bucket holds a second's
// worth at most after it, as after a refill.
func (s *Service) Refund(n int) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refill()
	s.tokens = min(float64(s.cfg.IngestRate), s.tokens+float64(n))
}

// refill adds to the ingest bucket what it took in since it was last filled,
// at IngestRate bytes a second, up to a second's worth. It expects mu held.
func (s *Service) refill() {
	if now := s.now(); now.After(s.filled) {
		rate := float64(s.cfg.IngestRate)
		s.tokens = min(rate, s.tokens+now.Sub(s.filled).Seconds()*rate)
		s.filled = now
	}
}

// ready refuses with ErrNotResumed outside a leadership term Resume ran in, and
// counts the store again when the count is not exact. It expects the gate held.
func (s *Service) ready(ctx context.Context) error {
	if s.term == nil || s.term.Err() != nil {
		return ErrNotResumed
	}
	if s.exact {
		return nil
	}
	return s.count(ctx)
}

// count makes the count what the store holds. It expects the gate held.
func (s *Service) count(ctx context.Context) error {
	u, err := s.store.ScanLogUsage(ctx)
	if err != nil {
		return err
	}
	s.usage, s.exact = u, true
	return nil
}

// unsent returns the records of recs the logs do not hold yet, in order: a line
// above the highest sequence of its run and stream, the first start and end of
// a run, and every lagged record. A record repeated within recs is held once
// its first is taken.
func (s *Service) unsent(recs []*model.LogRecord) []*model.LogRecord {
	type held struct {
		maxSeq            map[uint32]uint64
		started, finished bool
	}
	runs := make(map[string]*held)
	out := make([]*model.LogRecord, 0, len(recs))
	for _, r := range recs {
		h, ok := runs[r.Run()]
		if !ok {
			h = &held{maxSeq: make(map[uint32]uint64)}
			if run := s.usage.Runs[r.Run()]; run != nil {
				maps.Copy(h.maxSeq, run.MaxSeq)
				h.started, h.finished = run.Started, run.Finished
			}
			runs[r.Run()] = h
		}
		switch r.Kind() {
		case model.LogChunk:
			if top, ok := h.maxSeq[r.Stream()]; ok && r.Seq() <= top {
				continue
			}
			h.maxSeq[r.Stream()] = r.Seq()
		case model.LogRunStarted:
			if h.started {
				continue
			}
			h.started = true
		case model.LogRunFinished:
			if h.finished {
				continue
			}
			h.finished = true
		}
		out = append(out, r)
	}
	return out
}

// draft returns a copy of the count for a transaction, which replaces the runs
// it changes and never changes one in place.
func (s *Service) draft() storage.LogUsage {
	return storage.LogUsage{Bytes: s.usage.Bytes, Oldest: s.usage.Oldest, Runs: maps.Clone(s.usage.Runs)}
}

// trimRun deletes in tx the oldest records of the run key past MaxRunBytes,
// keeping its newest within it, and returns the usage of the records left, nil
// for none.
func (s *Service) trimRun(ctx context.Context, tx storage.Storage, key string) (*storage.RunLogUsage, error) {
	rs, err := tx.ListRunLogRecords(ctx, key)
	if err != nil {
		return nil, err
	}
	cut, kept := len(rs), int64(0)
	for cut > 0 && kept+rs[cut-1].Size() <= s.cfg.MaxRunBytes {
		cut--
		kept += rs[cut].Size()
	}
	if err := tx.DeleteLogRecords(ctx, ids(rs[:cut])); err != nil {
		return nil, err
	}
	left := storage.MeasureLogs(rs[cut:])
	return left.Runs[key], nil
}

// trimTotal deletes in tx the runs of u appended to least recently, by their
// newest ID, whole, while u holds more than MaxBytes, and takes them out of u:
// a run still appended to stays, however long ago it started.
func (s *Service) trimTotal(ctx context.Context, tx storage.Storage, u *storage.LogUsage) error {
	if u.Bytes <= s.cfg.MaxBytes {
		return nil
	}
	keys := slices.SortedFunc(maps.Keys(u.Runs), func(a, b string) int { return cmp.Compare(u.Runs[a].LastID, u.Runs[b].LastID) })
	for _, key := range keys {
		if u.Bytes <= s.cfg.MaxBytes {
			break
		}
		rs, err := tx.ListRunLogRecords(ctx, key)
		if err != nil {
			return err
		}
		if err := tx.DeleteLogRecords(ctx, ids(rs)); err != nil {
			return err
		}
		setRun(u, key, nil)
	}
	return nil
}

// grown returns the usage of the run key once rs, records of it, join held, its
// usage, nil for none, which it leaves as it is.
func grown(held *storage.RunLogUsage, key string, rs []*model.LogRecord) *storage.RunLogUsage {
	var part storage.LogUsage
	if held != nil {
		c := *held
		c.MaxSeq = maps.Clone(held.MaxSeq)
		part.Runs = map[string]*storage.RunLogUsage{key: &c}
	}
	for _, r := range rs {
		part.Add(r)
	}
	return part.Runs[key]
}

// setRun makes run the usage of the run key in u, nil for a run with no record
// left, and moves u's bytes with it.
func setRun(u *storage.LogUsage, key string, run *storage.RunLogUsage) {
	if old := u.Runs[key]; old != nil {
		u.Bytes -= old.Bytes
	}
	if run == nil {
		delete(u.Runs, key)
		return
	}
	if u.Runs == nil {
		u.Runs = make(map[string]*storage.RunLogUsage)
	}
	u.Runs[key] = run
	u.Bytes += run.Bytes
}

// oldest returns the oldest receipt of runs, the zero time for none.
func oldest(runs map[string]*storage.RunLogUsage) time.Time {
	var at time.Time
	for _, run := range runs {
		if at.IsZero() || run.Oldest.Before(at) {
			at = run.Oldest
		}
	}
	return at
}

func ids(rs []*model.LogRecord) []uint64 {
	out := make([]uint64, len(rs))
	for i, r := range rs {
		out[i] = r.ID()
	}
	return out
}
