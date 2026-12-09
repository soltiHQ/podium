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

// ErrNoStoreMeta is the error of a call that needs the store meta of a store
// that has none yet: the store's leader creates it (EnsureStoreMeta), and the
// call succeeds once it has. It is ErrUnavailable; GetStoreMeta itself returns
// ErrNotFound.
var ErrNoStoreMeta = fmt.Errorf("%w: store identity not created yet", ErrUnavailable)

// RequireStoreMeta returns the store meta of s, and ErrNoStoreMeta when s has
// none.
func RequireStoreMeta(ctx context.Context, s StoreMetaStore) (*model.StoreMeta, error) {
	m, err := s.GetStoreMeta(ctx)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrNoStoreMeta
	}
	return m, err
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
// tx. Without a store meta it changes nothing and returns ErrNoStoreMeta.
func BumpAgentRevision(ctx context.Context, tx Storage, agentID string) error {
	if agentID == "" {
		return ErrInvalidArgument
	}
	return tx.WithTx(ctx, func(tx Storage) error {
		meta, err := RequireStoreMeta(ctx, tx)
		if err != nil {
			return err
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

// AdvancePastApplied gives the agent a, a row of tx's store, a revision past
// applied, the revision of the store storeID that the agent says it applied,
// when storeID is this store's and applied is above the revision a holds: the
// agent applied a revision this store no longer holds, as after a restore from
// a backup, and would wait for one above it. It moves the store meta's
// revision up to applied (model.StoreMeta.AdvanceRevision), so that no
// revision repeats, issues the next one to a, which the caller writes, and
// reports true, in one transaction of tx. It changes nothing and reports false
// otherwise, and for an applied revision above model.MaxRevision. Without a
// store meta it returns ErrNoStoreMeta.
func AdvancePastApplied(ctx context.Context, tx Storage, a *model.Agent, storeID string, applied uint64) (bool, error) {
	if a == nil {
		return false, ErrInvalidArgument
	}
	if storeID == "" || applied <= a.Revision() || applied > model.MaxRevision {
		return false, nil
	}
	advanced := false
	err := tx.WithTx(ctx, func(tx Storage) error {
		advanced = false
		meta, err := RequireStoreMeta(ctx, tx)
		if err != nil || storeID != meta.ID() {
			return err
		}
		meta.AdvanceRevision(applied)
		revision := meta.NextRevision()
		if err := tx.UpsertStoreMeta(ctx, meta); err != nil {
			return err
		}
		a.SetRevision(revision)
		advanced = true
		return nil
	})
	return advanced, err
}
