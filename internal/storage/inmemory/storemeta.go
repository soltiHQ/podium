package inmemory

import (
	"context"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

func (s *state) GetStoreMeta(ctx context.Context) (*model.StoreMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.meta == nil {
		return nil, storage.ErrNotFound
	}
	return s.meta.Clone(), nil
}

func (s *state) UpsertStoreMeta(ctx context.Context, m *model.StoreMeta) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := storage.ValidateEntity(m); err != nil {
		return err
	}
	s.meta = m.Clone()
	return nil
}

func (s *Store) GetStoreMeta(ctx context.Context) (*model.StoreMeta, error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	return s.state.GetStoreMeta(ctx)
}

func (s *Store) UpsertStoreMeta(ctx context.Context, m *model.StoreMeta) error {
	s.gate.Lock()
	defer s.gate.Unlock()
	return s.state.UpsertStoreMeta(ctx, m)
}
