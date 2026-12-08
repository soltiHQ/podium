package raft

import (
	"context"

	raftv1 "github.com/soltiHQ/control-plane/api/gen/solti/raft/v1"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

func (s *Store) AppendLogRecords(ctx context.Context, rs []*model.LogRecord) error {
	return s.WithTx(ctx, func(tx storage.Storage) error { return tx.AppendLogRecords(ctx, rs) })
}

func (s *Store) ListLogRecords(ctx context.Context, q storage.LogQuery) ([]*model.LogRecord, error) {
	return s.inner.ListLogRecords(ctx, q)
}

func (s *Store) ListRunLogRecords(ctx context.Context, run string) ([]*model.LogRecord, error) {
	return s.inner.ListRunLogRecords(ctx, run)
}

func (s *Store) DeleteLogRecords(ctx context.Context, ids []uint64) error {
	return s.WithTx(ctx, func(tx storage.Storage) error { return tx.DeleteLogRecords(ctx, ids) })
}

func (s *Store) ScanLogUsage(ctx context.Context) (storage.LogUsage, error) {
	return s.inner.ScanLogUsage(ctx)
}

// logBytes returns the bytes, by LogRecord.Size, of the log records ops append.
func logBytes(ops []*raftv1.Op) int64 {
	var n int64
	for _, op := range ops {
		for _, r := range op.GetLogAppend().GetRecords() {
			n += int64(len(r.GetLine())) + model.LogRecordOverhead
		}
	}
	return n
}
