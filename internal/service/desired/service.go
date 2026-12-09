// Package desired serves an agent's desired state: the manifests deployed to
// it, at the agent's revision, which every change of the state raises in the
// transaction that makes the change.
package desired

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/rs/zerolog"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// ErrInconsistent is the error of a Read whose every attempt saw the agent's
// revision change while it read the rollouts. It is storage.ErrUnavailable: a
// later Read succeeds.
var ErrInconsistent = fmt.Errorf("%w: desired: the agent's revision changed during each read", storage.ErrUnavailable)

// readAttempts is how many times Read reads before ErrInconsistent.
const readAttempts = 5

// State is the desired state of an agent at its revision.
type State struct {
	// StoreID is the ID of the store whose label the tasks carry.
	StoreID string
	// Revision is the agent's revision.
	Revision uint64
	// Tasks are the manifests deployed to the agent, sorted by task name.
	Tasks []*agentv1.DesiredTask
	// PurgeOrphans asks the agent to delete the tasks of other stores.
	PurgeOrphans bool
}

// Service reads and changes the desired state of agents.
type Service struct {
	logger zerolog.Logger
	store  storage.Storage
}

// New creates a new desired-state service.
func New(store storage.Storage, logger zerolog.Logger) *Service {
	if store == nil {
		panic("desired.Service: store is nil")
	}
	return &Service{
		logger: logger.With().Str("service", "desired").Logger(),
		store:  store,
	}
}

// Read returns the desired state of the agent agentID, without a transaction:
// it reads the agent, then its rollouts that hold a manifest, then the agent
// again, and reads once more when the revision changed in between, as every
// change of the rollouts raises it. After readAttempts such reads it returns
// ErrInconsistent. A store without its store meta is storage.ErrNoStoreMeta,
// and an agent without a row storage.ErrNotFound.
func (s *Service) Read(ctx context.Context, agentID string) (*State, error) {
	if agentID == "" {
		return nil, storage.ErrInvalidArgument
	}
	meta, err := storage.RequireStoreMeta(ctx, s.store)
	if err != nil {
		return nil, err
	}
	for range readAttempts {
		before, err := s.store.GetAgent(ctx, agentID)
		if err != nil {
			return nil, err
		}
		rollouts, err := storage.AllRollouts(ctx, s.store, s.store.BuildRolloutFilter(storage.RolloutQueryCriteria{AgentID: agentID}))
		if err != nil {
			return nil, err
		}
		after, err := s.store.GetAgent(ctx, agentID)
		if err != nil {
			return nil, err
		}
		if after.Revision() == before.Revision() {
			return &State{StoreID: meta.ID(), Revision: after.Revision(), Tasks: desiredTasks(rollouts), PurgeOrphans: after.PurgeOrphans()}, nil
		}
	}
	return nil, ErrInconsistent
}

// StoreID returns the ID of the store, whose label the tasks of every desired
// state carry. A store without its store meta is storage.ErrNoStoreMeta.
func (s *Service) StoreID(ctx context.Context) (string, error) {
	meta, err := storage.RequireStoreMeta(ctx, s.store)
	if err != nil {
		return "", err
	}
	return meta.ID(), nil
}

// desiredTasks returns the manifests of rollouts, with their cancel epochs,
// sorted by task name; a rollout without a manifest is left out.
func desiredTasks(rollouts []*model.Rollout) []*agentv1.DesiredTask {
	tasks := make([]*agentv1.DesiredTask, 0, len(rollouts))
	for _, r := range rollouts {
		if m := r.Manifest(); m != nil {
			tasks = append(tasks, &agentv1.DesiredTask{Manifest: m, CancelEpoch: r.CancelEpoch()})
		}
	}
	slices.SortFunc(tasks, func(a, b *agentv1.DesiredTask) int {
		return strings.Compare(a.GetManifest().GetMetadata().GetName(), b.GetManifest().GetMetadata().GetName())
	})
	return tasks
}

// CancelTask cancels the current run of the task taskName on the agent agentID,
// in one transaction: it raises the cancel epoch of the agent's rollout of the
// task, issues the agent the next revision (storage.BumpAgentRevision) and
// records that revision in the rollout. An agent without a row, and a task
// without a rollout of the agent that holds a manifest, such as a task podium
// does not manage, are storage.ErrNotFound; a store without its store meta is
// storage.ErrNoStoreMeta.
func (s *Service) CancelTask(ctx context.Context, agentID, taskName string) error {
	if agentID == "" || taskName == "" {
		return storage.ErrInvalidArgument
	}
	var epoch, revision uint64
	err := s.store.WithTx(ctx, func(tx storage.Storage) error {
		if _, err := tx.GetAgent(ctx, agentID); err != nil {
			return err
		}
		rollouts, err := storage.AllRollouts(ctx, tx, tx.BuildRolloutFilter(storage.RolloutQueryCriteria{AgentID: agentID}))
		if err != nil {
			return err
		}
		i := slices.IndexFunc(rollouts, func(r *model.Rollout) bool { return wire.TaskNameForSpec(r.SpecID()) == taskName })
		if i < 0 || rollouts[i].Manifest() == nil {
			return storage.ErrNotFound
		}
		r := rollouts[i]
		r.BumpCancelEpoch()
		if err := storage.BumpAgentRevision(ctx, tx, agentID); err != nil {
			return err
		}
		a, err := tx.GetAgent(ctx, agentID)
		if err != nil {
			return err
		}
		r.SetRevision(a.Revision())
		epoch, revision = r.CancelEpoch(), r.Revision()
		return tx.UpsertRollout(ctx, r)
	})
	if err != nil {
		return err
	}
	s.logger.Debug().Str("agent_id", agentID).Str("task", taskName).Uint64("cancel_epoch", epoch).Uint64("revision", revision).Msg("task cancelled")
	return nil
}

// PurgeOrphans asks the agent agentID to delete the tasks of other stores, in
// one transaction that issues the agent the next revision
// (storage.BumpAgentRevision). An agent without a row is storage.ErrNotFound,
// and a store without its store meta storage.ErrNoStoreMeta.
func (s *Service) PurgeOrphans(ctx context.Context, agentID string) error {
	if agentID == "" {
		return storage.ErrInvalidArgument
	}
	err := s.store.WithTx(ctx, func(tx storage.Storage) error {
		a, err := tx.GetAgent(ctx, agentID)
		if err != nil {
			return err
		}
		a.SetPurgeOrphans(true)
		if err := tx.UpsertAgent(ctx, a); err != nil {
			return err
		}
		return storage.BumpAgentRevision(ctx, tx, agentID)
	})
	if err != nil {
		return err
	}
	s.logger.Debug().Str("agent_id", agentID).Msg("orphan purge requested")
	return nil
}
