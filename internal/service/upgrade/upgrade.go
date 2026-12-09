// Package upgrade brings the state that a podium before agent pull wrote to
// agent pull. That podium pushed the specs to the agents itself: its rollouts
// hold no manifest, which the agents now pull, and the specs it soft-deleted
// wait for a finalization that nothing runs any more.
package upgrade

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/rs/zerolog"

	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// undeployedEdits is the error of a rollout deployed before the upgrade whose
// spec has edits that no deploy took.
const undeployedEdits = "deployed before the agent pull upgrade with undeployed edits; deploy the spec to resume"

// unbuildable begins the error of a rollout deployed before the upgrade whose
// spec's manifest cannot be built; the error of the build ends it.
const unbuildable = "deployed before the agent pull upgrade, and its spec's manifest cannot be built: "

// Run upgrades the state of s, in one transaction. A rollout without a
// manifest gets the manifest of its spec (wire.SpecManifest) when the spec is
// at the generation the rollout was deployed at, and goes pending at that
// generation, as its agent has not applied the manifest yet; otherwise it fails
// with the hint to deploy the spec, and stays out of its agent's desired state
// until a deploy. When the spec's manifest cannot be built, the rollout fails
// with the build's error instead, which Run logs to logger, and Run goes on. A
// spec that an earlier version soft-deleted (model.Spec.DeletionRequested) is
// deleted with its rollouts. Each agent whose rollouts got a manifest or were
// deleted takes the next revision of the store, once
// (storage.BumpAgentRevision), and the rollouts that got a manifest record it.
// A rollout whose spec is gone is left as it is, and now is the time of the
// rollouts Run changes.
//
// The tasks that the earlier version had not uninstalled yet, of a spec it was
// deleting or of a target it was removing, stay on their agents, unmanaged, as
// agents touch no task without podium's label. The exception is a removed
// target whose rollout is at its spec's generation, the spec having changed
// nothing it runs since its last deploy: the rollout, whose intent the decoders
// drop, gets a manifest like any other, so that its agent takes the task over
// under the label and the next deploy of the spec removes it.
//
// A second run writes nothing: the first deleted the soft-deleted specs, and
// Run changes no rollout that holds a manifest, nor one it failed. Without a
// store meta it writes nothing and returns nil.
func Run(ctx context.Context, s storage.Storage, now time.Time, logger zerolog.Logger) error {
	// The manifest of each spec, or the error that refused it and how many
	// rollouts that error failed in this run.
	type build struct {
		manifest *taskv1.TaskManifest
		err      error
		failed   int
	}
	var builds map[string]*build
	err := s.WithTx(ctx, func(tx storage.Storage) error {
		builds = map[string]*build{}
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
			affected = map[string]bool{}
			given    = map[string][]*model.Rollout{}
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
				if _, err := fail(ctx, tx, r, undeployedEdits, now); err != nil {
					return err
				}
				continue
			}
			b, ok := builds[ts.ID()]
			if !ok {
				m, err := wire.SpecManifest(ts, meta.ID())
				b = &build{manifest: m, err: err}
				builds[ts.ID()] = b
			}
			if b.err != nil {
				failed, err := fail(ctx, tx, r, unbuildable+b.err.Error(), now)
				if err != nil {
					return err
				}
				if failed {
					b.failed++
				}
				continue
			}
			r.SetManifest(b.manifest)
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
	if err != nil {
		return err
	}
	for _, specID := range slices.Sorted(maps.Keys(builds)) {
		if b := builds[specID]; b.failed > 0 {
			logger.Warn().Err(b.err).Str("spec_id", specID).Int("rollouts", b.failed).
				Msg("upgrade: the manifest of a spec cannot be built, so its rollouts deployed before the upgrade failed: fix the spec and deploy it")
		}
	}
	return nil
}

// fail marks r failed with reason at now, unless r failed with it already, and
// reports whether it did.
func fail(ctx context.Context, tx storage.Storage, r *model.Rollout, reason string, now time.Time) (bool, error) {
	if r.Status() == enum.SyncStatusFailed && r.Error() == reason {
		return false, nil
	}
	r.MarkFailed(reason)
	r.SetUpdatedAt(now)
	return true, tx.UpsertRollout(ctx, r)
}
