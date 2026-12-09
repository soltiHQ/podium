package inmemory

import (
	"context"
	"slices"
	"sort"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/changefeed"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// logStore keeps the log records by ID, and their IDs by task and by run, each
// list in ascending order. While a transaction runs it journals every change,
// so that a rollback undoes the changes, and a transaction copies no record.
type logStore struct {
	records map[uint64]*model.LogRecord
	byTask  map[string][]uint64
	byRun   map[string][]uint64

	// journal holds the changes of the running transaction, in order, while
	// journaling is set.
	journal    []logChange
	journaling bool
}

// logChange is a record a transaction added, by its ID, or one it removed.
type logChange struct {
	added   uint64
	removed *model.LogRecord
}

func newLogStore() *logStore {
	return &logStore{
		records: make(map[uint64]*model.LogRecord),
		byTask:  make(map[string][]uint64),
		byRun:   make(map[string][]uint64),
	}
}

func taskKey(agentID, taskUID string) string { return agentID + "\x00" + taskUID }

// put stores r, in place of the record under its ID.
func (l *logStore) put(r *model.LogRecord) {
	if _, ok := l.records[r.ID()]; ok {
		l.remove([]uint64{r.ID()})
	}
	task := taskKey(r.AgentID(), r.TaskUID())
	l.records[r.ID()] = r
	l.byTask[task] = insertID(l.byTask[task], r.ID())
	l.byRun[r.Run()] = insertID(l.byRun[r.Run()], r.ID())
	if l.journaling {
		l.journal = append(l.journal, logChange{added: r.ID()})
	}
}

// remove deletes the stored records among ids, rewriting each index list it
// touches once.
func (l *logStore) remove(ids []uint64) {
	gone := make(map[uint64]struct{}, len(ids))
	tasks, runs := make(map[string]struct{}), make(map[string]struct{})
	for _, id := range ids {
		r, ok := l.records[id]
		if !ok {
			continue
		}
		delete(l.records, id)
		gone[id] = struct{}{}
		tasks[taskKey(r.AgentID(), r.TaskUID())] = struct{}{}
		runs[r.Run()] = struct{}{}
		if l.journaling {
			l.journal = append(l.journal, logChange{removed: r})
		}
	}
	drop := func(index map[string][]uint64, key string) {
		kept := slices.DeleteFunc(index[key], func(id uint64) bool {
			_, ok := gone[id]
			return ok
		})
		if len(kept) == 0 {
			delete(index, key)
			return
		}
		index[key] = kept
	}
	for key := range tasks {
		drop(l.byTask, key)
	}
	for key := range runs {
		drop(l.byRun, key)
	}
}

// begin starts the journal of a transaction.
func (l *logStore) begin() { l.journal, l.journaling = nil, true }

// commit ends the journal of a transaction that committed.
func (l *logStore) commit() { l.journal, l.journaling = nil, false }

// rollback undoes the changes of the journal, the last first, and ends it.
func (l *logStore) rollback() {
	journal := l.journal
	l.journal, l.journaling = nil, false
	for i := len(journal) - 1; i >= 0; i-- {
		if c := journal[i]; c.removed != nil {
			l.put(c.removed)
		} else {
			l.remove([]uint64{c.added})
		}
	}
}

// clones returns copies of the records with ids, in their order.
func (l *logStore) clones(ids []uint64) []*model.LogRecord {
	out := make([]*model.LogRecord, len(ids))
	for i, id := range ids {
		out[i] = l.records[id].Clone()
	}
	return out
}

// all returns every record, in no order: the records themselves, which are
// immutable, so that a snapshot copies none.
func (l *logStore) all() []*model.LogRecord {
	out := make([]*model.LogRecord, 0, len(l.records))
	for _, r := range l.records {
		out = append(out, r)
	}
	return out
}

// insertID adds id to ids, which are ascending, where it is usually the last.
func insertID(ids []uint64, id uint64) []uint64 {
	if n := len(ids); n == 0 || ids[n-1] < id {
		return append(ids, id)
	}
	i, _ := slices.BinarySearch(ids, id)
	return slices.Insert(ids, i, id)
}

func (s *state) AppendLogRecords(ctx context.Context, rs []*model.LogRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, r := range rs {
		if err := storage.ValidateLogRecord(r); err != nil {
			return err
		}
	}
	for _, r := range rs {
		s.logs.put(r.Clone())
		s.note(changefeed.LogsKey(r.AgentID()))
	}
	return nil
}

func (s *state) ListLogRecords(ctx context.Context, q storage.LogQuery) ([]*model.LogRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := storage.ValidateLogQuery(q); err != nil {
		return nil, err
	}
	ids := s.logs.byTask[taskKey(q.AgentID, q.TaskUID)]
	lo, hi := sort.Search(len(ids), func(i int) bool { return ids[i] > q.AfterID }), len(ids)
	if q.BeforeID != 0 {
		hi = max(lo, sort.Search(len(ids), func(i int) bool { return ids[i] >= q.BeforeID }))
	}
	limit := storage.NormalizeLogLimit(q.Limit)
	if !q.Descending {
		return s.logs.clones(ids[lo:min(lo+limit, hi)]), nil
	}
	newest := slices.Clone(ids[max(lo, hi-limit):hi])
	slices.Reverse(newest)
	return s.logs.clones(newest), nil
}

func (s *state) ListRunLogRecords(ctx context.Context, run string) ([]*model.LogRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if run == "" {
		return nil, storage.ErrInvalidArgument
	}
	return s.logs.clones(s.logs.byRun[run]), nil
}

func (s *state) DeleteLogRecords(ctx context.Context, ids []uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.logs.remove(ids)
	return nil
}

func (s *state) ScanLogUsage(ctx context.Context) (storage.LogUsage, error) {
	var u storage.LogUsage
	i := 0
	for _, r := range s.logs.records {
		if i%1000 == 0 {
			if err := ctx.Err(); err != nil {
				return storage.LogUsage{}, err
			}
		}
		i++
		u.Add(r)
	}
	if err := ctx.Err(); err != nil {
		return storage.LogUsage{}, err
	}
	return u, nil
}

func (s *Store) AppendLogRecords(ctx context.Context, rs []*model.LogRecord) error {
	return s.write(func() error { return s.state.AppendLogRecords(ctx, rs) })
}

func (s *Store) ListLogRecords(ctx context.Context, q storage.LogQuery) ([]*model.LogRecord, error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	return s.state.ListLogRecords(ctx, q)
}

func (s *Store) ListRunLogRecords(ctx context.Context, run string) ([]*model.LogRecord, error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	return s.state.ListRunLogRecords(ctx, run)
}

func (s *Store) DeleteLogRecords(ctx context.Context, ids []uint64) error {
	s.gate.Lock()
	defer s.gate.Unlock()
	return s.state.DeleteLogRecords(ctx, ids)
}

func (s *Store) ScanLogUsage(ctx context.Context) (storage.LogUsage, error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	return s.state.ScanLogUsage(ctx)
}
