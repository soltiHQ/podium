package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
)

// StoreMetaStore keeps the one store meta of a store: its identity and its
// store-wide counters.
type StoreMetaStore interface {
	// GetStoreMeta returns the store meta.
	//
	// Returns:
	//   - ErrNotFound before the store meta is created.
	//   - ErrUnavailable if the backend is temporarily unavailable.
	//   - ErrInternal for unexpected storage failures.
	GetStoreMeta(ctx context.Context) (*model.StoreMeta, error)

	// UpsertStoreMeta creates or replaces the store meta.
	//
	// Returns:
	//   - ErrInvalidArgument if the store meta is nil, or has no ID or no creation time.
	//   - ErrUnavailable if the backend is temporarily unavailable.
	//   - ErrInternal for unexpected storage failures.
	UpsertStoreMeta(ctx context.Context, m *model.StoreMeta) error
}

// EnsureStoreMeta returns the store meta of s, which it creates, created at
// now, when s has none, in one transaction.
func EnsureStoreMeta(ctx context.Context, s Storage, now time.Time) (*model.StoreMeta, error) {
	created := model.NewStoreMeta(now)
	var meta *model.StoreMeta
	err := s.WithTx(ctx, func(tx Storage) error {
		m, err := tx.GetStoreMeta(ctx)
		switch {
		case err == nil:
			meta = m
			return nil
		case !errors.Is(err, ErrNotFound):
			return err
		}
		if err := tx.UpsertStoreMeta(ctx, created); err != nil {
			return err
		}
		meta = created
		return nil
	})
	if err != nil {
		return nil, err
	}
	return meta, nil
}

// BumpAgentRevision issues the next revision of the store meta and sets it on
// the row of the agent agentID, when the agent has one, in one transaction of
// tx. Without a store meta it changes nothing and returns an error wrapping
// ErrNotFound.
func BumpAgentRevision(ctx context.Context, tx Storage, agentID string) error {
	if agentID == "" {
		return ErrInvalidArgument
	}
	return tx.WithTx(ctx, func(tx Storage) error {
		meta, err := tx.GetStoreMeta(ctx)
		if err != nil {
			return fmt.Errorf("storage: the store meta: %w", err)
		}
		revision := meta.NextRevision()
		if err := tx.UpsertStoreMeta(ctx, meta); err != nil {
			return err
		}
		a, err := tx.GetAgent(ctx, agentID)
		switch {
		case errors.Is(err, ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		a.SetRevision(revision)
		return tx.UpsertAgent(ctx, a)
	})
}
