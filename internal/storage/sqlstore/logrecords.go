package sqlstore

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/snapshot"
)

// A log record's row is keyed by its ID, a bigint, which the store meta issues
// from 1 on; an ID above the range of a bigint is refused. The row holds the
// record's agent and task UID, which the tail of a task reads by, its run,
// which eviction reads by, and its size (LogRecord.Size) beside the body.

const (
	// logRowsPerStatement is how many rows one insert writes, and how many IDs
	// one delete names.
	logRowsPerStatement = 500

	insertLogs = "INSERT INTO podium_logs (id, created_at, agent_id, task_uid, run, size, body) VALUES "
	logValues  = "(?, ?, ?, ?, ?, ?, ?)"
	logsUpsert = " ON CONFLICT (id) DO UPDATE SET created_at = EXCLUDED.created_at, agent_id = EXCLUDED.agent_id," +
		" task_uid = EXCLUDED.task_uid, run = EXCLUDED.run, size = EXCLUDED.size, body = EXCLUDED.body"
)

// AppendLogRecords writes each record in place of the row under its ID, once
// it checked and encoded all of them, so that a refused batch writes nothing.
// Of the records of a batch under one ID, the last is written.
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
	return []any{id, created, bin(r.AgentID()), bin(r.TaskUID()), run, r.Size(), body}, nil
}

// logID returns id as the bigint the id column holds.
func logID(id uint64) (int64, error) {
	if id > math.MaxInt64 {
		return 0, fmt.Errorf("%w: sqlstore: the log record ID is above the range of a bigint", storage.ErrInvalidArgument)
	}
	return int64(id), nil
}

// ListLogRecords returns the records of the task q selects after its ID, by
// ascending ID; empty for none.
func (r *reader) ListLogRecords(ctx context.Context, q storage.LogQuery) ([]*model.LogRecord, error) {
	if err := storage.ValidateLogQuery(q); err != nil {
		return nil, err
	}
	after, err := logID(q.AfterID)
	if err != nil {
		// No row has an ID above the range of a bigint.
		return []*model.LogRecord{}, ctx.Err()
	}
	return r.logRecords(ctx, "SELECT body FROM podium_logs WHERE agent_id = ? AND task_uid = ? AND id > ? ORDER BY id LIMIT ?",
		bin(q.AgentID), bin(q.TaskUID), after, storage.NormalizeLogLimit(q.Limit))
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

// ScanLogUsage counts every record in one snapshot, decoding the rows one at a
// time: the body holds what the size column does not, the kind, stream and
// sequence of each record.
func (r *reader) ScanLogUsage(ctx context.Context) (storage.LogUsage, error) {
	if err := ctx.Err(); err != nil {
		return storage.LogUsage{}, err
	}
	var u storage.LogUsage
	err := r.snapshot(ctx, func(r *reader) error {
		rows, err := r.q.QueryContext(ctx, r.d.Rebind("SELECT body FROM podium_logs"))
		if err != nil {
			return r.fail(ctx, err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var body []byte
			if err := rows.Scan(&body); err != nil {
				return r.fail(ctx, err)
			}
			rec, err := snapshot.UnmarshalLogRecordJSON(body)
			if err != nil {
				return err
			}
			u.Add(rec)
		}
		if err := rows.Err(); err != nil {
			return r.fail(ctx, err)
		}
		return nil
	})
	if err != nil {
		return storage.LogUsage{}, err
	}
	return u, nil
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
