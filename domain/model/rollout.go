package model

import (
	"time"

	"github.com/soltiHQ/control-plane/domain"
	"github.com/soltiHQ/control-plane/domain/enum"
)

var _ domain.Entity[*Rollout] = (*Rollout)(nil)

// Rollout tracks the reconciliation state of a Spec on a specific agent.
type Rollout struct {
	createdAt    time.Time
	updatedAt    time.Time
	lastSyncedAt time.Time

	desiredGeneration  int
	observedGeneration int

	id      string
	specID  string
	agentID string
	errMsg  string

	status enum.SyncStatus
}

// RolloutID returns the deterministic identifier for a Spec-Agent pair.
func RolloutID(specID, agentID string) string {
	return "rid-" + specID + "-" + agentID
}

// NewRollout creates a new pending Rollout for a Spec-Agent pair.
func NewRollout(specID, agentID string, desiredGeneration int) (*Rollout, error) {
	if specID == "" || agentID == "" {
		return nil, domain.ErrEmptyID
	}
	now := time.Now()
	return &Rollout{
		createdAt: now,
		updatedAt: now,

		id:      RolloutID(specID, agentID),
		specID:  specID,
		agentID: agentID,

		desiredGeneration: desiredGeneration,
		status:            enum.SyncStatusPending,
	}, nil
}

// ID returns the rollout's unique identifier.
func (ss *Rollout) ID() string { return ss.id }

// SpecID returns the associated Spec ID.
func (ss *Rollout) SpecID() string { return ss.specID }

// AgentID returns the target agent ID.
func (ss *Rollout) AgentID() string { return ss.agentID }

// DesiredGeneration returns the Spec generation.
func (ss *Rollout) DesiredGeneration() int { return ss.desiredGeneration }

// ObservedGeneration returns the Spec generation most recently installed on the agent.
func (ss *Rollout) ObservedGeneration() int { return ss.observedGeneration }

// Status returns the current sync status.
func (ss *Rollout) Status() enum.SyncStatus { return ss.status }

// LastSyncedAt returns when the agent last confirmed sync.
func (ss *Rollout) LastSyncedAt() time.Time { return ss.lastSyncedAt }

// Error returns the last error message.
func (ss *Rollout) Error() string { return ss.errMsg }

// CreatedAt returns the creation timestamp.
func (ss *Rollout) CreatedAt() time.Time { return ss.createdAt }

// UpdatedAt returns the last modification timestamp.
func (ss *Rollout) UpdatedAt() time.Time { return ss.updatedAt }

// SetCreatedAt restores the creation timestamp (persistence hook).
func (ss *Rollout) SetCreatedAt(t time.Time) { ss.createdAt = t }

// SetUpdatedAt restores the modification timestamp (persistence hook).
func (ss *Rollout) SetUpdatedAt(t time.Time) { ss.updatedAt = t }

// MarkPending resets the rollout to pending at desiredGeneration.
func (ss *Rollout) MarkPending(desiredGeneration int) {
	ss.desiredGeneration = desiredGeneration
	ss.updatedAt = time.Now()

	ss.status = enum.SyncStatusPending
	ss.errMsg = ""
}

// MarkSynced marks the agent as having the exact spec generation applied.
func (ss *Rollout) MarkSynced(observedGeneration int) {
	ss.observedGeneration = observedGeneration
	ss.lastSyncedAt = time.Now()
	ss.updatedAt = time.Now()

	ss.status = enum.SyncStatusSynced
	ss.errMsg = ""
}

// MarkFailed records a failure. errMsg may hold the text of an agent's error,
// and the model keeps it as given: the caller cuts it first (see CapAgentText).
func (ss *Rollout) MarkFailed(errMsg string) {
	ss.status = enum.SyncStatusFailed
	ss.updatedAt = time.Now()

	ss.errMsg = errMsg
}

// IsStaleFor reports whether this rollout still has work to do for a spec at `generation`.
func (ss *Rollout) IsStaleFor(generation int) bool {
	if ss == nil {
		return false
	}
	return ss.observedGeneration < generation
}

// Clone creates a deep copy of the Rollout.
func (ss *Rollout) Clone() *Rollout {
	return &Rollout{
		createdAt:    ss.createdAt,
		updatedAt:    ss.updatedAt,
		lastSyncedAt: ss.lastSyncedAt,

		id:      ss.id,
		specID:  ss.specID,
		agentID: ss.agentID,
		errMsg:  ss.errMsg,

		desiredGeneration:  ss.desiredGeneration,
		observedGeneration: ss.observedGeneration,

		status: ss.status,
	}
}

// RestoreState restores exact persisted observations without invoking lifecycle
// transitions, which would otherwise replace historical times.
func (ss *Rollout) RestoreState(status enum.SyncStatus, observedGeneration int, errMsg string, lastSyncedAt time.Time) {
	ss.status = status
	ss.observedGeneration = observedGeneration
	ss.errMsg = errMsg
	ss.lastSyncedAt = lastSyncedAt
}
