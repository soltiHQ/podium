// Package upgrade brings the state that a podium before agent pull wrote to
// agent pull. That podium pushed the specs to the agents itself: its rollouts
// hold no manifest, which the agents now pull, and the specs it soft-deleted
// wait for a finalization that nothing runs any more.
package upgrade

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// undeployedEdits is the error of a rollout deployed before the upgrade whose
// spec has edits that no deploy took.
const undeployedEdits = "deployed before the agent pull upgrade with undeployed edits; deploy the spec to resume"

// Run upgrades the state of s, in one transaction. A rollout without a
// manifest gets the manifest of its spec (wire.SpecManifest) when the spec is
// at the generation the rollout was deployed at, and goes pending at that
// generation, as its agent has not applied the manifest yet; otherwise it fails
// with the hint to deploy the spec, and stays out of its agent's desired state
// until a deploy. A spec that an earlier version soft-deleted
// (model.Spec.DeletionRequested) is deleted with its rollouts. Each agent whose
// rollouts got a manifest or were deleted takes the next revision of the store,
// once (storage.BumpAgentRevision), and the rollouts that got a manifest record
// it. A rollout whose spec is gone is left as it is, and now is the time of the
// rollouts Run changes. A rollout that an earlier version was still
// uninstalling, its intent dropped by the decoders, gets a manifest like any
// other: its agent takes the old task over under podium's label, and the next
// deploy of its spec removes it.
//
// A second run writes nothing: the first deleted the soft-deleted specs, and
// Run changes no rollout that holds a manifest, nor one it failed. Without a
// store meta it writes nothing and returns nil. A spec whose manifest cannot
// be built fails it with storage.ErrInvalidArgument, as it fails a deploy.
func Run(ctx context.Context, s storage.Storage, now time.Time) error {
	return s.WithTx(ctx, func(tx storage.Storage) error {
		meta, err := tx.GetStoreMeta(ctx)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		specs, err := storage.AllSpecs(ctx, tx, tx.BuildSpecFilter(storage.SpecQueryCriteria{}))
		if err != nil {
			return err
		}
		rollouts, err := storage.AllRollouts(ctx, tx, tx.BuildRolloutFilter(storage.RolloutQueryCriteria{}))
		if err != nil {
			return err
		}
		byID := make(map[string]*model.Spec, len(specs))
		for _, ts := range specs {
			byID[ts.ID()] = ts
		}

		var (
			manifests = map[string]*taskv1.TaskManifest{}
			affected  = map[string]bool{}
			given     = map[string][]*model.Rollout{}
		)
		for _, r := range rollouts {
			ts := byID[r.SpecID()]
			switch {
			case ts == nil:
				continue
			case ts.DeletionRequested():
				affected[r.AgentID()] = true
				continue
			case r.Manifest() != nil:
				continue
			case ts.Generation() != r.DesiredGeneration():
				if r.Status() == enum.SyncStatusFailed && r.Error() == undeployedEdits {
					continue
				}
				r.MarkFailed(undeployedEdits)
				r.SetUpdatedAt(now)
				if err := tx.UpsertRollout(ctx, r); err != nil {
					return err
				}
				continue
			}
			m, ok := manifests[ts.ID()]
			if !ok {
				if m, err = wire.SpecManifest(ts, meta.ID()); err != nil {
					return fmt.Errorf("%w: spec %s: %v", storage.ErrInvalidArgument, ts.ID(), err)
				}
				manifests[ts.ID()] = m
			}
			r.SetManifest(m)
			r.MarkPending(r.DesiredGeneration())
			r.SetUpdatedAt(now)
			affected[r.AgentID()] = true
			given[r.AgentID()] = append(given[r.AgentID()], r)
		}

		for _, ts := range specs {
			if !ts.DeletionRequested() {
				continue
			}
			if err := tx.DeleteRolloutsBySpec(ctx, ts.ID()); err != nil {
				return err
			}
			if err := tx.DeleteSpec(ctx, ts.ID()); err != nil {
				return err
			}
		}
		for _, agentID := range slices.Sorted(maps.Keys(affected)) {
			if err := storage.BumpAgentRevision(ctx, tx, agentID); err != nil {
				return err
			}
			issued, err := storage.RequireStoreMeta(ctx, tx)
			if err != nil {
				return err
			}
			for _, r := range given[agentID] {
				r.SetRevision(issued.Revision())
				if err := tx.UpsertRollout(ctx, r); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
