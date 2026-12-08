package overlay

import (
	"context"

	raftv1 "github.com/soltiHQ/control-plane/api/gen/solti/raft/v1"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/storage"
)

func (t *Tx) UpsertStoreMeta(ctx context.Context, m *model.StoreMeta) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m == nil {
		return storage.ErrInvalidArgument
	}
	msg := wire.StoreMetaToProto(m)
	row, err := wire.StoreMetaFromProto(msg)
	if err = decoded(row, err); err != nil {
		return err
	}
	t.meta = row
	t.record(&raftv1.Op{Op: &raftv1.Op_StoreMetaUpsert{StoreMetaUpsert: msg}})
	return nil
}

func (t *Tx) GetStoreMeta(ctx context.Context) (*model.StoreMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.meta != nil {
		return t.meta.Clone(), nil
	}
	return t.base.GetStoreMeta(ctx)
}
