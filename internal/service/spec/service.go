package spec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"

	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/service"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// validationStoreID stands in for the store's ID when a spec is validated: the
// ID only labels the manifest that a deploy stores.
const validationStoreID = "00000000000000000000000000000000"

// Option configures a Service.
type Option func(*Service)

// Service provides task spec management operations.
type Service struct {
	logger zerolog.Logger
	store  storage.Storage
}

// New creates a new task spec service.
func New(store storage.Storage, logger zerolog.Logger, opts ...Option) *Service {
	if store == nil {
		panic("spec.Service: store is nil")
	}
	s := &Service{
		logger: logger.With().Str("service", "specs").Logger(),
		store:  store,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// List returns a page of task specs matching the query.
func (s *Service) List(ctx context.Context, q ListQuery) (*Page, error) {
	res, err := s.store.ListSpecs(ctx, s.store.BuildSpecFilter(q.Criteria), storage.ListOptions{
		Limit:  service.NormalizeListLimit(q.Limit, defaultListLimit),
		Cursor: q.Cursor,
	})
	if err != nil {
		return nil, err
	}

	return &Page{
		Items:      res.Items,
		NextCursor: res.NextCursor,
	}, nil
}

// Get returns a single spec by ID.
func (s *Service) Get(ctx context.Context, id string) (*model.Spec, error) {
	if id == "" {
		return nil, storage.ErrInvalidArgument
	}
	return s.store.GetSpec(ctx, id)
}

// Create persists a new spec.
func (s *Service) Create(ctx context.Context, ts *model.Spec) error {
	if err := s.validateSpec(ctx, ts); err != nil {
		return err
	}
	if ts.DeletionRequested() {
		return storage.ErrInvalidArgument
	}

	if err := s.store.WithTx(ctx, func(tx storage.Storage) error {
		_, err := tx.GetSpec(ctx, ts.ID())
		if err == nil {
			return storage.ErrAlreadyExists
		}
		if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		return tx.UpsertSpec(ctx, ts)
	}); err != nil {
		return err
	}

	s.logger.Debug().Str("spec_id", ts.ID()).Msg("spec created")
	return nil
}

// Upsert persists changes to an existing task spec. `Version` bumps on every save that changes something (edits counter).
// `Generation` bumps only if the **runtime** fields - those that end up in `wire.SpecManifest`: actually changed;
// metadata-only edits (rename, target-list) never rotate live tasks. A save that changes nothing bumps neither and
// writes nothing. changed reports whether the save changed something, so that a caller records and announces only a
// save that did.
//
// `expectedVersion` is the optimistic-concurrency CAS token:
// the client sends the version it last read, and Upsert rejects with a [ConflictError] if the stored version has advanced in the meantime.
// Pass `0` to opt out of the check (background jobs with no rival writer); interactive UI flows should always pass the observed version.
func (s *Service) Upsert(ctx context.Context, ts *model.Spec, expectedVersion int) (changed bool, err error) {
	if err = s.validateSpec(ctx, ts); err != nil {
		return false, err
	}

	var (
		runtimeChanged bool
		unchanged      bool
	)
	err = s.store.WithTx(ctx, func(tx storage.Storage) error {
		old, err := tx.GetSpec(ctx, ts.ID())
		if err != nil {
			return err
		}

		if old.DeletionRequested() {
			return storage.ErrInvalidArgument
		}

		if expectedVersion > 0 && old.Version() != expectedVersion {
			return &ConflictError{Expected: expectedVersion, Actual: old.Version()}
		}
		runtimeChanged = !old.RuntimeEquals(ts)

		ts.SetVersion(old.Version())
		ts.SetGeneration(old.Generation())
		ts.SetCreatedAt(old.CreatedAt())
		if !runtimeChanged && old.ContentEquals(ts) {
			// Nothing changed: neither counter moves and nothing is written.
			unchanged = true
			ts.SetUpdatedAt(old.UpdatedAt())
			return nil
		}
		ts.IncrementVersion()
		if runtimeChanged {
			ts.BumpGeneration()
		}
		return tx.UpsertSpec(ctx, ts)
	})
	if err != nil {
		return false, err
	}

	if unchanged {
		return false, nil
	}

	s.logger.Debug().
		Str("spec_id", ts.ID()).
		Int("version", ts.Version()).
		Int("generation", ts.Generation()).
		Bool("runtime_changed", runtimeChanged).
		Msg("spec updated")
	return true, nil
}

// Delete drops a spec and all its rollouts at once, in one transaction that
// issues the agent of each rollout the next revision of the store
// (storage.BumpAgentRevision). A store without its store meta refuses to delete
// a spec that has rollouts, as storage.ErrUnavailable.
func (s *Service) Delete(ctx context.Context, id string) error {
	if id == "" {
		return storage.ErrInvalidArgument
	}

	err := s.store.WithTx(ctx, func(tx storage.Storage) error {
		if _, err := tx.GetSpec(ctx, id); err != nil {
			return err
		}
		rollouts, err := storage.AllRollouts(ctx, tx, tx.BuildRolloutFilter(storage.RolloutQueryCriteria{SpecID: id}))
		if err != nil {
			return err
		}
		if len(rollouts) > 0 {
			if _, err := storeMeta(ctx, tx); err != nil {
				return err
			}
		}
		if err := tx.DeleteRolloutsBySpec(ctx, id); err != nil {
			return err
		}
		for _, r := range rollouts {
			if err := storage.BumpAgentRevision(ctx, tx, r.AgentID()); err != nil {
				return err
			}
		}
		return tx.DeleteSpec(ctx, id)
	})
	if err != nil {
		return err
	}

	s.logger.Debug().Str("spec_id", id).Msg("spec deleted")
	return nil
}

// Rollouts return all rollouts matching the given criteria.
// The service owns the translation from domain-level criteria to the backend-specific filter - callers never import the storage backend.
func (s *Service) Rollouts(ctx context.Context, c storage.RolloutQueryCriteria) ([]*model.Rollout, error) {
	res, err := storage.AllRollouts(ctx, s.store, s.store.BuildRolloutFilter(c))
	if err != nil {
		return nil, err
	}
	return res, nil
}

// RolloutsBySpec is a thin wrapper over `Rollouts` that always filters by the given spec.
func (s *Service) RolloutsBySpec(ctx context.Context, specID string) ([]*model.Rollout, error) {
	if specID == "" {
		return nil, storage.ErrInvalidArgument
	}

	res, err := storage.AllRollouts(ctx, s.store, s.store.BuildRolloutFilter(storage.RolloutQueryCriteria{SpecID: specID}))
	if err != nil {
		return nil, err
	}
	return res, nil
}

// Deploy is the reconciler that maps the current desired state (spec targets + spec generation) onto the set of Rollout records.
// A rollout holds what its agent is to run: the manifest of the spec generation, labelled with the store (wire.SpecManifest).
// It is idempotent: clicking Deploy on a spec whose rollouts all hold the manifest of its generation is a no-op.
//
// For each agent:
//   - Agent in `spec.Targets`, no rollout yet                            → create, pending with the manifest
//   - Agent in `spec.Targets`, rollout of another generation or manifest → pending with the manifest
//   - Agent in `spec.Targets`, rollout of the generation and manifest    → leave
//   - Agent NOT in `spec.Targets`, rollout exists                        → delete the rollout
//
// Each agent whose rollout it creates, changes or deletes gets the next revision of the store, once, in the same
// transaction (storage.BumpAgentRevision); a rollout it creates or changes records that revision. A store without its
// store meta refuses a deploy that acts on an agent, as storage.ErrUnavailable.
//
// Deploying a spec flagged for deletion is rejected.
//
// `planTokens` are the plan tokens of the placements the caller reviewed (see [Service.PreviewPlacement]). Unless it
// is nil, the token of the plan recomputed inside the transaction must be one of them, else Deploy writes nothing and
// returns [ErrPlacementChanged]; an empty list names no plan. Pass nil to skip the token check (API clients that never
// preview). Deploy refuses targets that are not compatible.
func (s *Service) Deploy(ctx context.Context, specID string, planTokens []string) error {
	if specID == "" {
		return storage.ErrInvalidArgument
	}

	var (
		generation                       int
		install, update, uninstall, noop int
	)
	err := s.store.WithTx(ctx, func(tx storage.Storage) error {
		ts, err := tx.GetSpec(ctx, specID)
		if err != nil {
			return err
		}
		if ts.DeletionRequested() {
			return storage.ErrInvalidArgument
		}
		generation = ts.Generation()
		plan, steps, err := loadPlacement(ctx, tx, ts, time.Now())
		if err != nil {
			return err
		}
		if planTokens != nil && !slices.Contains(planTokens, plan.Token) {
			return ErrPlacementChanged
		}
		blocked := blockedTargets(plan)
		if len(blocked.missing) > 0 {
			return &UnknownTargetsError{Agents: blocked.missing}
		}
		if len(blocked.unsupported) > 0 {
			return &UnsupportedTargetsError{Agents: blocked.unsupported}
		}
		if len(blocked.incompatible) > 0 {
			return &IncompatibleTargetsError{Agents: blocked.incompatible, Reasons: blocked.reasons}
		}
		if len(steps) == 0 {
			return nil
		}
		meta, err := storeMeta(ctx, tx)
		if err != nil {
			return err
		}
		var manifest *taskv1.TaskManifest
		if slices.ContainsFunc(steps, func(step deployStep) bool { return step.action != deployUninstall }) {
			if manifest, err = wire.SpecManifest(ts, meta.ID()); err != nil {
				return fmt.Errorf("%w: %v", storage.ErrInvalidArgument, err)
			}
		}

		var revision uint64
		for _, step := range steps {
			r := step.rollout
			switch step.action {
			case deployInstall:
				if r, err = model.NewRollout(specID, step.agentID, generation); err != nil {
					return err
				}
				install++
			case deployUpdate:
				if r.DesiredGeneration() == generation && proto.Equal(r.Manifest(), manifest) {
					noop++
					continue
				}
				r.MarkPending(generation)
				update++
			case deployUninstall:
				if err = tx.DeleteRollout(ctx, r.ID()); err != nil {
					return err
				}
				if err = storage.BumpAgentRevision(ctx, tx, step.agentID); err != nil {
					return err
				}
				uninstall++
				continue
			}
			r.SetManifest(manifest)
			if revision, err = bumpRevision(ctx, tx, step.agentID); err != nil {
				return err
			}
			r.SetRevision(revision)
			if err = tx.UpsertRollout(ctx, r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if unknown, ok := err.(*UnknownTargetsError); ok {
			s.logger.Warn().
				Str("spec_id", specID).
				Strs("missing_agents", unknown.Agents).
				Msg("deploy rejected: unknown target agents")
		}
		return err
	}

	s.logger.Debug().
		Str("spec_id", specID).
		Int("generation", generation).
		Int("install", install).
		Int("update", update).
		Int("uninstall", uninstall).
		Int("noop", noop).
		Msg("deploy reconciled rollouts")
	return nil
}

// errNoStoreMeta refuses a write that changes the desired state of an agent
// while the store has no store meta, which its leader creates: the write
// succeeds once the store has one. It is storage.ErrUnavailable, so that the
// client is told to retry, not that the spec is missing.
var errNoStoreMeta = fmt.Errorf("%w: spec: the store has no store meta yet", storage.ErrUnavailable)

// storeMeta returns the store meta of tx, errNoStoreMeta when it has none.
func storeMeta(ctx context.Context, tx storage.Storage) (*model.StoreMeta, error) {
	meta, err := tx.GetStoreMeta(ctx)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, errNoStoreMeta
	}
	return meta, err
}

// bumpRevision issues the agent agentID the next revision of the store in tx
// (storage.BumpAgentRevision) and returns it, read back from the agent's row.
func bumpRevision(ctx context.Context, tx storage.Storage, agentID string) (uint64, error) {
	if err := storage.BumpAgentRevision(ctx, tx, agentID); err != nil {
		return 0, err
	}
	a, err := tx.GetAgent(ctx, agentID)
	if err != nil {
		return 0, err
	}
	return a.Revision(), nil
}

func (s *Service) validateSpec(ctx context.Context, ts *model.Spec) error {
	if ts == nil || strings.TrimSpace(ts.Name()) == "" {
		return fmt.Errorf("%w: spec name is required", storage.ErrInvalidArgument)
	}
	for k, v := range ts.TargetLabels() {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			return fmt.Errorf("%w: target selector key/value required", storage.ErrInvalidArgument)
		}
	}
	if err := s.validateWorkload(ctx, ts.Workload()); err != nil {
		return err
	}
	// The envelope (slot, restart, timeout, backoff, runner labels) is what the
	// manifest carries with the body; a spec it cannot convert is refused here.
	if _, err := wire.SpecManifest(ts, validationStoreID); err != nil {
		return fmt.Errorf("%w: %v", storage.ErrInvalidArgument, err)
	}
	return nil
}

// validateWorkload requires a workload and checks it against the catalog: the
// fingerprint is known, podium does not refuse its schema, the body satisfies
// the schema, and every number of the body can be stored as it is written. The
// type is not compared with the one the catalog stored with the schema: two
// types may share one schema, and the catalog keeps the first type it saw. A
// refusal is a [WorkloadError].
func (s *Service) validateWorkload(ctx context.Context, w model.Workload) error {
	if w.APIVersion == "" || w.Kind == "" || w.SchemaFingerprint == "" {
		return &WorkloadError{Message: "the workload requires api_version, kind and schema_fingerprint"}
	}
	if _, err := w.GVK(); err != nil {
		return &WorkloadError{Message: err.Error()}
	}
	body := w.Body
	if body == nil {
		body = map[string]any{}
	}
	return numberRefusal(wire.CheckWorkloadBody(body))
}

// numberRefusal turns what the storage encoding refuses in a valid body into
// the error a save returns: nil when it refuses nothing, a [WorkloadError] that
// names the path of a number it cannot keep, as every storage mode refuses it,
// the memory mode included.
func numberRefusal(err error) error {
	var nerr *wire.NumberError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &nerr):
		return &WorkloadError{Message: nerr.Error()}
	default:
		return &WorkloadError{Message: err.Error()}
	}
}
