package sqlstore

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/changefeed"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/snapshot"
)

// A log record's row is keyed by its ID, a bigint, which the store meta issues
// from 1 on. The row holds the record's agent and task UID, which the tail of a
// task reads by, its run, which eviction reads by, and its size
// (LogRecord.Size), kind, stream and sequence, which the usage is counted from
// without a body read, beside the body. An ID or a sequence above the range of
// a bigint is refused.

const (
	// logRowsPerStatement is how many rows one insert writes, and how many IDs
	// one delete names.
	logRowsPerStatement = 500

	insertLogs = "INSERT INTO podium_logs (id, created_at, agent_id, task_uid, run, size, kind, stream, seq, body) VALUES "
	logValues  = "(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
	logsUpsert = " ON CONFLICT (id) DO UPDATE SET created_at = EXCLUDED.created_at, agent_id = EXCLUDED.agent_id," +
		" task_uid = EXCLUDED.task_uid, run = EXCLUDED.run, size = EXCLUDED.size, kind = EXCLUDED.kind," +
		" stream = EXCLUDED.stream, seq = EXCLUDED.seq, body = EXCLUDED.body"

	// logRunUsage and logStreamUsage count the records per run, and the highest
	// line per run and stream; their arguments are the kinds of a start, an end
	// and a line.
	logRunUsage = "SELECT run, sum(size)::bigint, min(created_at), min(id), max(id), bool_or(kind = ?), bool_or(kind = ?)" +
		" FROM podium_logs GROUP BY run"
	logStreamUsage = "SELECT run, stream, max(seq) FROM podium_logs WHERE kind = ? GROUP BY run, stream"
)

// AppendLogRecords writes each record in place of the row under its ID, once
// it checked and encoded all of them, so that a refused batch writes nothing.
// Of the records of a batch under one ID, the last is written. It notifies the
// log key, changefeed.LogsKey, of each agent of the records.
func (w *writer) AppendLogRecords(ctx context.Context, rs []*model.LogRecord) error {
	rows := make([][]any, 0, len(rs))
	at := make(map[uint64]int, len(rs))
	for _, r := range rs {
		row, err := logRow(r)
		if err != nil {
			return err
		}
		if i, ok := at[r.ID()]; ok {
			rows[i] = row
			continue
		}
		at[r.ID()] = len(rows)
		rows = append(rows, row)
	}
	for start := 0; start < len(rows); start += logRowsPerStatement {
		batch := rows[start:min(start+logRowsPerStatement, len(rows))]
		args := make([]any, 0, len(batch)*len(batch[0]))
		for _, row := range batch {
			args = append(args, row...)
		}
		values := logValues + strings.Repeat(", "+logValues, len(batch)-1)
		if _, err := w.exec(ctx, insertLogs+values+logsUpsert, args...); err != nil {
			return err
		}
	}
	for _, r := range rs {
		if err := w.notifyChange(ctx, changefeed.LogsKey(r.AgentID())); err != nil {
			return err
		}
	}
	return nil
}

// logRow returns the column values of r's row, in the order of insertLogs.
func logRow(r *model.LogRecord) ([]any, error) {
	if err := storage.ValidateLogRecord(r); err != nil {
		return nil, err
	}
	id, err := logID(r.ID())
	if err != nil {
		return nil, err
	}
	body, err := snapshot.MarshalLogRecordJSON(r)
	if err != nil {
		return nil, err
	}
	if err := checkIndexEntry("log record's agent ID and task UID", r.AgentID(), r.TaskUID()); err != nil {
		return nil, err
	}
	run, err := indexKey("log record's run", r.Run())
	if err != nil {
		return nil, err
	}
	created, err := columnTime("receipt time", r.ReceivedAt())
	if err != nil {
		return nil, err
	}
	if r.Seq() > math.MaxInt64 {
		return nil, fmt.Errorf("%w: sqlstore: the log record's sequence is above the range of a bigint", storage.ErrInvalidArgument)
	}
	return []any{id, created, bin(r.AgentID()), bin(r.TaskUID()), run, r.Size(), int16(r.Kind()), int64(r.Stream()), int64(r.Seq()), body}, nil
}

// logID returns id as the bigint the id column holds.
func logID(id uint64) (int64, error) {
	if id > math.MaxInt64 {
		return 0, fmt.Errorf("%w: sqlstore: the log record ID is above the range of a bigint", storage.ErrInvalidArgument)
	}
	return int64(id), nil
}

// ListLogRecords returns the records of the task q selects within its IDs, by
// ascending ID or, Descending, by descending ID; empty for none.
func (r *reader) ListLogRecords(ctx context.Context, q storage.LogQuery) ([]*model.LogRecord, error) {
	if err := storage.ValidateLogQuery(q); err != nil {
		return nil, err
	}
	after, err := logID(q.AfterID)
	if err != nil {
		// No row has an ID above the range of a bigint.
		return []*model.LogRecord{}, ctx.Err()
	}
	query := "SELECT body FROM podium_logs WHERE agent_id = ? AND task_uid = ? AND id > ?"
	args := []any{bin(q.AgentID), bin(q.TaskUID), after}
	// Every row's ID is below a BeforeID above the range of a bigint.
	if before, err := logID(q.BeforeID); err == nil && before != 0 {
		query += " AND id < ?"
		args = append(args, before)
	}
	if q.Descending {
		query += " ORDER BY id DESC LIMIT ?"
	} else {
		query += " ORDER BY id LIMIT ?"
	}
	return r.logRecords(ctx, query, append(args, storage.NormalizeLogLimit(q.Limit))...)
}

// ListRunLogRecords returns every record of the run, by ascending ID; empty for
// none.
func (r *reader) ListRunLogRecords(ctx context.Context, run string) ([]*model.LogRecord, error) {
	if run == "" {
		return nil, storage.ErrInvalidArgument
	}
	return r.logRecords(ctx, "SELECT body FROM podium_logs WHERE run = ? ORDER BY id", bin(run))
}

// logRecords runs a query that selects bodies of podium_logs, and returns their
// records in its order; empty for none.
func (r *reader) logRecords(ctx context.Context, query string, args ...any) ([]*model.LogRecord, error) {
	bodies, err := r.bodies(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	out := make([]*model.LogRecord, len(bodies))
	for i, body := range bodies {
		if out[i], err = snapshot.UnmarshalLogRecordJSON(body); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// DeleteLogRecords deletes the rows with the IDs; an ID of no row is no error.
func (w *writer) DeleteLogRecords(ctx context.Context, ids []uint64) error {
	keys := make([]any, 0, len(ids))
	for _, id := range ids {
		if key, err := logID(id); err == nil {
			keys = append(keys, key)
		}
	}
	for start := 0; start < len(keys); start += logRowsPerStatement {
		batch := keys[start:min(start+logRowsPerStatement, len(keys))]
		if err := w.deleteWhere(ctx, "podium_logs", "id IN ("+marks(len(batch))+")", batch...); err != nil {
			return err
		}
	}
	return nil
}

// ScanLogUsage counts every record in one snapshot, from the columns of the
// rows, with no body read: one statement per run and one per run and stream.
func (r *reader) ScanLogUsage(ctx context.Context) (storage.LogUsage, error) {
	if err := ctx.Err(); err != nil {
		return storage.LogUsage{}, err
	}
	var u storage.LogUsage
	err := r.snapshot(ctx, func(r *reader) error {
		u = storage.LogUsage{}
		if err := r.runUsage(ctx, &u); err != nil {
			return err
		}
		return r.streamUsage(ctx, &u)
	})
	if err != nil {
		return storage.LogUsage{}, err
	}
	return u, nil
}

// runUsage counts the records of each run into u.
func (r *reader) runUsage(ctx context.Context, u *storage.LogUsage) error {
	rows, err := r.q.QueryContext(ctx, r.d.Rebind(logRunUsage), int16(model.LogRunStarted), int16(model.LogRunFinished))
	if err != nil {
		return r.fail(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			run                        []byte
			bytes, oldest, first, last int64
			started, finished          bool
		)
		if err := rows.Scan(&run, &bytes, &oldest, &first, &last, &started, &finished); err != nil {
			return r.fail(ctx, err)
		}
		at := time.Unix(0, oldest)
		if u.Runs == nil {
			u.Runs = make(map[string]*storage.RunLogUsage)
		}
		if len(u.Runs) == 0 || at.Before(u.Oldest) {
			u.Oldest = at
		}
		u.Bytes += bytes
		u.Runs[string(run)] = &storage.RunLogUsage{
			Bytes: bytes, Oldest: at, FirstID: uint64(first), LastID: uint64(last), Started: started, Finished: finished,
		}
	}
	if err := rows.Err(); err != nil {
		return r.fail(ctx, err)
	}
	return nil
}

// streamUsage sets in u, of the runs it holds, the highest line of each
// stream.
func (r *reader) streamUsage(ctx context.Context, u *storage.LogUsage) error {
	rows, err := r.q.QueryContext(ctx, r.d.Rebind(logStreamUsage), int16(model.LogChunk))
	if err != nil {
		return r.fail(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			run         []byte
			stream, seq int64
		)
		if err := rows.Scan(&run, &stream, &seq); err != nil {
			return r.fail(ctx, err)
		}
		usage, ok := u.Runs[string(run)]
		if !ok {
			return fmt.Errorf("%w: sqlstore: a run has lines and no records", storage.ErrInternal)
		}
		if usage.MaxSeq == nil {
			usage.MaxSeq = make(map[uint32]uint64)
		}
		usage.MaxSeq[uint32(stream)] = uint64(seq)
	}
	if err := rows.Err(); err != nil {
		return r.fail(ctx, err)
	}
	return nil
}

// AppendLogRecords writes the records, in a write transaction of its own.
func (s *Store) AppendLogRecords(ctx context.Context, rs []*model.LogRecord) error {
	return s.write(ctx, func(w *writer) error { return w.AppendLogRecords(ctx, rs) })
}

// ListLogRecords returns the records q selects, from the replica for a
// read-only context.
func (s *Store) ListLogRecords(ctx context.Context, q storage.LogQuery) ([]*model.LogRecord, error) {
	return routed(ctx, s, func(r *reader) ([]*model.LogRecord, error) { return r.ListLogRecords(ctx, q) })
}

// ListRunLogRecords returns the records of the run, from the replica for a
// read-only context.
func (s *Store) ListRunLogRecords(ctx context.Context, run string) ([]*model.LogRecord, error) {
	return routed(ctx, s, func(r *reader) ([]*model.LogRecord, error) { return r.ListRunLogRecords(ctx, run) })
}

// DeleteLogRecords deletes the records with the IDs, in a write transaction of
// its own.
func (s *Store) DeleteLogRecords(ctx context.Context, ids []uint64) error {
	return s.write(ctx, func(w *writer) error { return w.DeleteLogRecords(ctx, ids) })
}

// ScanLogUsage counts every record, from the replica for a read-only context.
func (s *Store) ScanLogUsage(ctx context.Context) (storage.LogUsage, error) {
	return routed(ctx, s, func(r *reader) (storage.LogUsage, error) { return r.ScanLogUsage(ctx) })
}
