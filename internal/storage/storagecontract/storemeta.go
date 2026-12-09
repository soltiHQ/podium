package storagecontract

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// storeID is the form of a store's ID: 32 lowercase hex characters.
var storeID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// storeMeta checks the store meta, the store's identity and its counters: it is
// missing until EnsureStoreMeta creates it, once; BumpAgentRevision issues the
// revisions of agents from it, which only go up, across the deletion of an
// agent too, and are distinct when issued at once; AdvancePastApplied moves it
// past a revision an agent applied before the store was restored from a
// backup; a rollout keeps its deployed manifest, revision and cancel epoch; and
// a transaction commits and rolls the store meta back.
func storeMeta(t *testing.T, newStore storeFunc) {
	t.Run("get before creation is not found", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		a := fullAgent(t, "agent-a", 0, minute(0))
		must(t, s.UpsertAgent(ctx, a))
		bump := storage.BumpAgentRevision(ctx, s, a.ID())
		if errors.Is(bump, storage.ErrNotFound) {
			t.Errorf("BumpAgentRevision without a store meta: err = %v, which is ErrNotFound", bump)
		}
		expect(t,
			outcome{"GetStoreMeta of a new store", errOf(s.GetStoreMeta(ctx)), storage.ErrNotFound},
			outcome{"BumpAgentRevision without a store meta", bump, storage.ErrNoStoreMeta},
			outcome{"BumpAgentRevision without a store meta", bump, storage.ErrUnavailable},
			outcome{"UpsertStoreMeta of nil", s.UpsertStoreMeta(ctx, nil), storage.ErrInvalidArgument},
			outcome{"UpsertStoreMeta of the zero store meta", s.UpsertStoreMeta(ctx, &model.StoreMeta{}), storage.ErrInvalidArgument},
			outcome{"UpsertStoreMeta without a creation time", s.UpsertStoreMeta(ctx, model.NewStoreMeta(time.Time{})), storage.ErrInvalidArgument},
			outcome{"GetStoreMeta after the refused writes", errOf(s.GetStoreMeta(ctx)), storage.ErrNotFound},
		)
		got, err := s.GetAgent(ctx, a.ID())
		gotRow(t, "GetAgent after the refused bump", got, err, a, equalAgent)
	})

	t.Run("ensure creates once and keeps the id", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		first, err := storage.EnsureStoreMeta(ctx, s, minute(0))
		must(t, err)
		if !storeID.MatchString(first.ID()) {
			t.Errorf("EnsureStoreMeta: ID %q, want 32 lowercase hex characters", first.ID())
		}
		f := fields{t, "EnsureStoreMeta"}
		f.instant("CreatedAt", first.CreatedAt(), minute(0))
		f.same("Revision", first.Revision(), uint64(0))
		f.same("NextLogID", first.NextLogID(), uint64(0))
		got, err := s.GetStoreMeta(ctx)
		gotRow(t, "GetStoreMeta", got, err, first, equalStoreMeta)

		// The counters move; a later EnsureStoreMeta returns them, with the first
		// ID and creation time.
		want := first.Clone()
		want.NextRevision()
		want.TakeLogIDs(3)
		must(t, s.UpsertStoreMeta(ctx, want))
		again, err := storage.EnsureStoreMeta(ctx, s, minute(5))
		gotRow(t, "the second EnsureStoreMeta", again, err, want, equalStoreMeta)
		got, err = s.GetStoreMeta(ctx)
		gotRow(t, "GetStoreMeta after the second EnsureStoreMeta", got, err, want, equalStoreMeta)
	})

	t.Run("bump gives strictly increasing revisions", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		_, err := storage.EnsureStoreMeta(ctx, s, minute(0))
		must(t, err)
		want := fullAgent(t, "agent-a", 0, minute(0))
		want.SetRevision(0)
		must(t, s.UpsertAgent(ctx, want))

		for revision := uint64(1); revision <= 3; revision++ {
			must(t, storage.BumpAgentRevision(ctx, s, want.ID()))
			// The bump changes the agent's revision alone.
			want.SetRevision(revision)
			got, err := s.GetAgent(ctx, want.ID())
			gotRow(t, "GetAgent after a bump", got, err, want, equalAgent)
		}
		meta, err := s.GetStoreMeta(ctx)
		must(t, err)
		fields{t, "GetStoreMeta after three bumps"}.same("Revision", meta.Revision(), uint64(3))
	})

	t.Run("revision keeps increasing across agent delete", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		_, err := storage.EnsureStoreMeta(ctx, s, minute(0))
		must(t, err)
		must(t, s.UpsertAgent(ctx, minimalAgent(t, "agent-a", minute(0))))
		for range 5 {
			must(t, storage.BumpAgentRevision(ctx, s, "agent-a"))
		}
		revisions(t, s, "after five bumps", 5, 5)

		// A bump of an agent without a row issues a revision and creates no row.
		must(t, s.DeleteAgent(ctx, "agent-a"))
		must(t, storage.BumpAgentRevision(ctx, s, "agent-a"))
		meta, err := s.GetStoreMeta(ctx)
		must(t, err)
		fields{t, "GetStoreMeta after the bump of the deleted agent"}.same("Revision", meta.Revision(), uint64(6))
		expect(t, outcome{"GetAgent after the bump of the deleted agent", errOf(s.GetAgent(ctx, "agent-a")), storage.ErrNotFound})

		// The agent's new row gets a revision above every one its old row had.
		must(t, s.UpsertAgent(ctx, minimalAgent(t, "agent-a", minute(1))))
		must(t, storage.BumpAgentRevision(ctx, s, "agent-a"))
		revisions(t, s, "after the bump of the new row", 7, 7)
	})

	t.Run("concurrent bumps issue distinct revisions", func(t *testing.T) {
		const agents = 16
		s, ctx := newStore(t), t.Context()
		_, err := storage.EnsureStoreMeta(ctx, s, minute(0))
		must(t, err)
		id := func(i int) string { return fmt.Sprintf("agent-%02d", i) }
		for i := range agents {
			must(t, s.UpsertAgent(ctx, minimalAgent(t, id(i), minute(0))))
		}
		var wg sync.WaitGroup
		errs := make([]error, agents)
		for i := range agents {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = storage.BumpAgentRevision(ctx, s, id(i))
			}()
		}
		wg.Wait()
		must(t, errors.Join(errs...))

		holder := make(map[uint64]string, agents)
		for i := range agents {
			a, err := s.GetAgent(ctx, id(i))
			must(t, err)
			if other, dup := holder[a.Revision()]; dup {
				t.Errorf("GetAgent after the bumps: %s and %s hold revision %d", other, id(i), a.Revision())
			}
			if a.Revision() < 1 || a.Revision() > agents {
				t.Errorf("GetAgent after the bumps: %s holds revision %d, want one of 1 to %d", id(i), a.Revision(), agents)
			}
			holder[a.Revision()] = id(i)
		}
		meta, err := s.GetStoreMeta(ctx)
		must(t, err)
		fields{t, "GetStoreMeta after the concurrent bumps"}.same("Revision", meta.Revision(), uint64(agents))
	})

	t.Run("an applied revision above the agent's advances the store", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		must(t, s.UpsertAgent(ctx, minimalAgent(t, "agent-a", minute(0))))
		advance := func(id, store string, applied uint64) (bool, error) {
			t.Helper()
			var moved bool
			err := s.WithTx(ctx, func(tx storage.Storage) error {
				a, err := tx.GetAgent(ctx, id)
				if err != nil {
					return err
				}
				if moved, err = storage.AdvancePastApplied(ctx, tx, a, store, applied); err != nil || !moved {
					return err
				}
				return tx.UpsertAgent(ctx, a)
			})
			return moved, err
		}
		_, err := advance("agent-a", strings.Repeat("a", 32), 5)
		expect(t, outcome{"AdvancePastApplied without a store meta", err, storage.ErrNoStoreMeta})

		meta, err := storage.EnsureStoreMeta(ctx, s, minute(0))
		must(t, err)
		for range 3 {
			must(t, storage.BumpAgentRevision(ctx, s, "agent-a"))
		}
		// The store was restored to revision 3, and agent-a applied 10 before.
		moved, err := advance("agent-a", meta.ID(), 10)
		must(t, err)
		if !moved {
			t.Errorf("AdvancePastApplied of revision 10 of the store, which holds 3: false, want true")
		}
		revisions(t, s, "after the advance past 10", 11, 11)

		// agent-b applied a revision below the store's, but above its own.
		must(t, s.UpsertAgent(ctx, minimalAgent(t, "agent-b", minute(1))))
		moved, err = advance("agent-b", meta.ID(), 7)
		must(t, err)
		b, err := s.GetAgent(ctx, "agent-b")
		must(t, err)
		if !moved || b.Revision() != 12 {
			t.Errorf("AdvancePastApplied of revision 7 above agent-b's 0: %v, revision %d; want true and 12", moved, b.Revision())
		}

		// Nothing moves for another store, no store, a revision the agent holds,
		// or a revision past model.MaxRevision.
		for _, tc := range []struct {
			name    string
			store   string
			applied uint64
		}{
			{"another store", strings.Repeat("e", 32), 50},
			{"no store", "", 50},
			{"the agent's revision", meta.ID(), 11},
			{"past MaxRevision", meta.ID(), model.MaxRevision + 1},
		} {
			moved, err := advance("agent-a", tc.store, tc.applied)
			must(t, err)
			if moved {
				t.Errorf("AdvancePastApplied of %s: true, want false", tc.name)
			}
		}
		revisions(t, s, "after the advances that move nothing", 12, 11)

		// An advance whose transaction rolls back leaves both revisions.
		err = s.WithTx(ctx, func(tx storage.Storage) error {
			a, err := tx.GetAgent(ctx, "agent-a")
			if err != nil {
				return err
			}
			if _, err := storage.AdvancePastApplied(ctx, tx, a, meta.ID(), 40); err != nil {
				return err
			}
			if err := tx.UpsertAgent(ctx, a); err != nil {
				return err
			}
			return errRollback
		})
		expect(t, outcome{"WithTx of an advance", err, errRollback})
		revisions(t, s, "after the advance rolled back", 12, 11)
	})

	t.Run("rollout keeps manifest, revision and cancel epoch", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		want := fullRollout(t, "spec-a", "agent-a", 0, minute(0))
		want.SetManifest(fullManifest("spec-a", 9))
		want.SetRevision(41)
		want.SetCancelEpoch(3)
		// A rollout without a manifest reads back without one, not with an empty
		// one.
		bare := minimalRollout(t, "spec-b", "agent-a", minute(1))
		must(t, errors.Join(s.UpsertRollout(ctx, want), s.UpsertRollout(ctx, bare)))

		got, err := s.GetRollout(ctx, want.ID())
		gotRow(t, "GetRollout", got, err, want, equalRollout)
		got, err = s.GetRollout(ctx, bare.ID())
		gotRow(t, "GetRollout of the rollout without a manifest", got, err, bare, equalRollout)
		if err == nil && got.Manifest() != nil {
			t.Errorf("GetRollout of the rollout without a manifest: manifest %v, want none", got.Manifest())
		}
		listed, err := listedRollouts(ctx, s, nil)
		must(t, err)
		equalRows(t, "ListRollouts", listed, []*model.Rollout{bare, want}, equalRollout)

		// A deploy replaces the manifest and the revision in a transaction, which
		// reads its write.
		next := want.Clone()
		next.SetManifest(fullManifest("spec-a", 10))
		next.SetRevision(42)
		must(t, s.WithTx(ctx, func(tx storage.Storage) error {
			if err := tx.UpsertRollout(ctx, next); err != nil {
				return err
			}
			got, err := tx.GetRollout(ctx, next.ID())
			gotRow(t, "GetRollout inside the transaction", got, err, next, equalRollout)
			return nil
		}))
		got, err = s.GetRollout(ctx, next.ID())
		gotRow(t, "GetRollout after the commit", got, err, next, equalRollout)
	})

	t.Run("a transaction commits and rolls back", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		must(t, s.UpsertAgent(ctx, minimalAgent(t, "agent-a", minute(0))))

		var created *model.StoreMeta
		err := s.WithTx(ctx, func(tx storage.Storage) error {
			var err error
			if created, err = storage.EnsureStoreMeta(ctx, tx, minute(0)); err != nil {
				return err
			}
			if err := storage.BumpAgentRevision(ctx, tx, "agent-a"); err != nil {
				return err
			}
			revisions(t, tx, "inside the transaction", 1, 1)
			return errRollback
		})
		expect(t,
			outcome{"WithTx", err, errRollback},
			outcome{"GetStoreMeta after the rollback", errOf(s.GetStoreMeta(ctx)), storage.ErrNotFound},
		)
		a, err := s.GetAgent(ctx, "agent-a")
		must(t, err)
		fields{t, "GetAgent after the rollback"}.same("Revision", a.Revision(), uint64(0))

		must(t, s.WithTx(ctx, func(tx storage.Storage) error {
			var err error
			if created, err = storage.EnsureStoreMeta(ctx, tx, minute(0)); err != nil {
				return err
			}
			return storage.BumpAgentRevision(ctx, tx, "agent-a")
		}))
		want := created.Clone()
		want.NextRevision()
		got, err := s.GetStoreMeta(ctx)
		gotRow(t, "GetStoreMeta after the commit", got, err, want, equalStoreMeta)
		revisions(t, s, "after the commit", 1, 1)

		// A bump that rolls back leaves both revisions.
		err = s.WithTx(ctx, func(tx storage.Storage) error {
			if err := storage.BumpAgentRevision(ctx, tx, "agent-a"); err != nil {
				return err
			}
			return errRollback
		})
		expect(t, outcome{"WithTx of a bump", err, errRollback})
		got, err = s.GetStoreMeta(ctx)
		gotRow(t, "GetStoreMeta after the bump rolled back", got, err, want, equalStoreMeta)
		revisions(t, s, "after the bump rolled back", 1, 1)
	})
}

// revisions fails t unless the store meta of s holds revision store and the
// row of agent-a revision agent.
func revisions(t *testing.T, s storage.Storage, when string, store, agent uint64) {
	t.Helper()
	ctx := t.Context()
	meta, err := s.GetStoreMeta(ctx)
	if err != nil {
		t.Errorf("GetStoreMeta %s: %v", when, err)
		return
	}
	a, err := s.GetAgent(ctx, "agent-a")
	if err != nil {
		t.Errorf("GetAgent %s: %v", when, err)
		return
	}
	fields{t, "GetStoreMeta " + when}.same("Revision", meta.Revision(), store)
	fields{t, "GetAgent " + when}.same("Revision", a.Revision(), agent)
}

// equalStoreMeta compares every accessor of a store meta read back with the one
// written.
func equalStoreMeta(t *testing.T, what string, got, want *model.StoreMeta) {
	t.Helper()
	if got == nil {
		t.Errorf("%s: nil store meta, want %s", what, want.ID())
		return
	}
	f := fields{t, what}
	f.same("ID", got.ID(), want.ID())
	f.instant("CreatedAt", got.CreatedAt(), want.CreatedAt())
	f.same("Revision", got.Revision(), want.Revision())
	f.same("NextLogID", got.NextLogID(), want.NextLogID())
}
