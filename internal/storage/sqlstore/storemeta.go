package sqlstore

import (
	"context"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/snapshot"
)

// The store meta is the one row of podium_store_meta, under the ID
// storeMetaRow; its body holds the store's own ID and its counters.

const storeMetaRow = "meta"

var (
	storeMetaKind   = kind[*model.StoreMeta]{"podium_store_meta", snapshot.UnmarshalStoreMetaJSON}
	upsertStoreMeta = upsertSQL("podium_store_meta", "created_at", "body")
)

// UpsertStoreMeta creates or replaces the store meta.
func (w *writer) UpsertStoreMeta(ctx context.Context, m *model.StoreMeta) error {
	if err := storage.ValidateEntity(m); err != nil {
		return err
	}
	body, err := snapshot.MarshalStoreMetaJSON(m)
	if err != nil {
		return err
	}
	created, err := columnTime("creation time", m.CreatedAt())
	if err != nil {
		return err
	}
	_, err = w.exec(ctx, upsertStoreMeta, bin(storeMetaRow), created, body)
	return err
}

// GetStoreMeta returns the store meta.
func (r *reader) GetStoreMeta(ctx context.Context) (*model.StoreMeta, error) {
	return byID(ctx, r, storeMetaKind, storeMetaRow)
}

// UpsertStoreMeta creates or replaces the store meta, in a write transaction of
// its own.
func (s *Store) UpsertStoreMeta(ctx context.Context, m *model.StoreMeta) error {
	return s.write(ctx, func(w *writer) error { return w.UpsertStoreMeta(ctx, m) })
}
