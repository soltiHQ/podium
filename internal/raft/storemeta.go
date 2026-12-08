package raft

import (
	"context"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

func (s *Store) UpsertStoreMeta(ctx context.Context, m *model.StoreMeta) error {
	return s.WithTx(ctx, func(tx storage.Storage) error { return tx.UpsertStoreMeta(ctx, m) })
}

func (s *Store) GetStoreMeta(ctx context.Context) (*model.StoreMeta, error) {
	return s.inner.GetStoreMeta(ctx)
}
