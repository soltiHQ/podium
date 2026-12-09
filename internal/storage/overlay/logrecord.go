package overlay

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	raftv1 "github.com/soltiHQ/control-plane/api/gen/solti/raft/v1"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// logWrites is what a transaction wrote to the log records, by ID: the record it
// appended, or nil for one it deleted. A record has no setter, so the
// transaction hands out the ones it holds. Its zero value holds no writes.
type logWrites struct {
	rows map[uint64]*model.LogRecord
}

func (w *logWrites) set(id uint64, r *model.LogRecord) {
	if w.rows == nil {
		w.rows = make(map[uint64]*model.LogRecord)
	}
	w.rows[id] = r
}

// written reports whether the transaction appended or deleted the record id.
func (w *logWrites) written(id uint64) bool {
	_, ok := w.rows[id]
	return ok
}

// merged returns base, records of the base, as the transaction sees them, by
// ascending ID: without the ones it wrote, and with its own that match accepts;
// a nil match accepts every one.
func (w *logWrites) merged(base []*model.LogRecord, match func(*model.LogRecord) bool) []*model.LogRecord {
	out := make([]*model.LogRecord, 0, len(base))
	for _, r := range base {
		if !w.written(r.ID()) {
			out = append(out, r)
		}
	}
	for _, r := range w.rows {
		if r != nil && (match == nil || match(r)) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b *model.LogRecord) int { return cmp.Compare(a.ID(), b.ID()) })
	return out
}

// AppendLogRecords appends rs in the transaction, each in place of the record
// under its ID. A batch with a record the state machine would refuse fails
// whole; an empty one records nothing.
func (t *Tx) AppendLogRecords(ctx context.Context, rs []*model.LogRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	msgs := make([]*raftv1.LogRecordMsg, len(rs))
	rows := make([]*model.LogRecord, len(rs))
	for i, r := range rs {
		if err := storage.ValidateLogRecord(r); err != nil {
			return err
		}
		msgs[i] = wire.LogRecordToProto(r)
		row, err := wire.LogRecordFromProto(msgs[i])
		if err != nil {
			return fmt.Errorf("%w: %w", storage.ErrInvalidArgument, err)
		}
		if err := storage.ValidateLogRecord(row); err != nil {
			return err
		}
		rows[i] = row
	}
	if len(rows) == 0 {
		return nil
	}
	for _, row := range rows {
		t.logs.set(row.ID(), row)
	}
	t.record(&raftv1.Op{Op: &raftv1.Op_LogAppend{LogAppend: &raftv1.LogBatchMsg{Records: msgs}}})
	return nil
}

// DeleteLogRecords deletes the records with ids in the transaction. It reads no
// record of the base, so its operation names every ID, those of no record
// included, which the state machine ignores; no ID records nothing.
func (t *Tx) DeleteLogRecords(ctx context.Context, ids []uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	for _, id := range ids {
		t.logs.set(id, nil)
	}
	t.record(&raftv1.Op{Op: &raftv1.Op_LogDelete{LogDelete: &raftv1.LogDeleteMsg{Ids: slices.Clone(ids)}}})
	return nil
}

// ListLogRecords reads pages of the base, in the order q asks, until it holds
// the limit of records the transaction did not write, or the base has no more,
// and merges its own.
func (t *Tx) ListLogRecords(ctx context.Context, q storage.LogQuery) ([]*model.LogRecord, error) {
	if err := storage.ValidateLogQuery(q); err != nil {
		return nil, err
	}
	limit := storage.NormalizeLogLimit(q.Limit)
	page := q
	page.Limit = limit
	var base []*model.LogRecord
	for visible := 0; ; {
		rows, err := t.base.ListLogRecords(ctx, page)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if !t.logs.written(r.ID()) {
				visible++
			}
		}
		base = append(base, rows...)
		if len(rows) < limit || visible >= limit {
			break
		}
		if last := rows[len(rows)-1].ID(); q.Descending {
			page.BeforeID = last
		} else {
			page.AfterID = last
		}
	}
	out := t.logs.merged(base, func(r *model.LogRecord) bool {
		return r.AgentID() == q.AgentID && r.TaskUID() == q.TaskUID && q.Within(r.ID())
	})
	if q.Descending {
		slices.Reverse(out)
	}
	return out[:min(len(out), limit)], nil
}

func (t *Tx) ListRunLogRecords(ctx context.Context, run string) ([]*model.LogRecord, error) {
	rows, err := t.base.ListRunLogRecords(ctx, run)
	if err != nil {
		return nil, err
	}
	return t.logs.merged(rows, func(r *model.LogRecord) bool { return r.Run() == run }), nil
}

// ScanLogUsage counts the records as the transaction sees them: the base's
// usage while it wrote no record, and otherwise the records of every run of the
// base, read again, with its own.
func (t *Tx) ScanLogUsage(ctx context.Context) (storage.LogUsage, error) {
	u, err := t.base.ScanLogUsage(ctx)
	if err != nil || len(t.logs.rows) == 0 {
		return u, err
	}
	var all []*model.LogRecord
	for run := range u.Runs {
		rows, err := t.base.ListRunLogRecords(ctx, run)
		if err != nil {
			return storage.LogUsage{}, err
		}
		all = append(all, rows...)
	}
	return storage.MeasureLogs(t.logs.merged(all, nil)), nil
}
