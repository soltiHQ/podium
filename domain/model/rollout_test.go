package model

import (
	"testing"

	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
)

// NewRollout starts as Pending at the desired generation.
func TestNewRolloutStartsPending(t *testing.T) {
	r, err := NewRollout("spec-1", "agent-1", 3)
	if err != nil {
		t.Fatalf("NewRollout: %v", err)
	}
	if got, want := r.Status(), enum.SyncStatusPending; got != want {
		t.Errorf("status: got %q, want %q", got, want)
	}
	if got, want := r.DesiredGeneration(), 3; got != want {
		t.Errorf("desiredGeneration: got %d, want %d", got, want)
	}
}

// MarkSynced records observedGeneration.
func TestMarkSyncedRecordsObservedGeneration(t *testing.T) {
	r, _ := NewRollout("spec-1", "agent-1", 5)
	r.MarkSynced(2)

	if got, want := r.Status(), enum.SyncStatusSynced; got != want {
		t.Errorf("status: got %q, want %q", got, want)
	}
	if got, want := r.ObservedGeneration(), 2; got != want {
		t.Errorf("observedGeneration: got %d, want %d", got, want)
	}
}

// MarkFailed records the error.
func TestMarkFailedRecordsTheError(t *testing.T) {
	r, _ := NewRollout("spec-1", "agent-1", 1)
	r.MarkFailed("boom")

	if got, want := r.Status(), enum.SyncStatusFailed; got != want {
		t.Errorf("status: got %q, want %q", got, want)
	}
	if r.Error() != "boom" {
		t.Errorf("error: got %q, want %q", r.Error(), "boom")
	}
}

// Clone must be a full deep copy — mutations to the original after
// Clone must not leak into the copy.
func TestCloneIsIndependent(t *testing.T) {
	r, _ := NewRollout("spec-1", "agent-1", 1)
	r.MarkSynced(1)

	cp := r.Clone()

	// Mutate the original; the clone must stay put.
	r.MarkFailed("downstream broke")
	r.MarkPending(2)

	if cp.Status() != enum.SyncStatusSynced {
		t.Errorf("clone.Status leaked: got %q, want Synced", cp.Status())
	}
	if cp.Error() != "" {
		t.Errorf("clone.Error leaked: got %q", cp.Error())
	}
	if cp.ObservedGeneration() != 1 {
		t.Errorf("clone.ObservedGeneration leaked: got %d, want 1", cp.ObservedGeneration())
	}
	if cp.DesiredGeneration() != 1 {
		t.Errorf("clone.DesiredGeneration leaked: got %d, want 1", cp.DesiredGeneration())
	}
}

// The deployed manifest is the rollout's own: neither the manifest it was set
// from, the copy Manifest returns nor a clone shares it.
func TestManifestDoesNotAlias(t *testing.T) {
	m := &taskv1.TaskManifest{Metadata: &taskv1.TaskManifestMeta{Name: "task"}}
	r, _ := NewRollout("spec-1", "agent-1", 1)
	r.SetManifest(m)
	m.Metadata.Name = "set"
	r.Manifest().Metadata.Name = "read"
	r.Clone().manifest.Metadata.Name = "cloned"
	if got := r.Manifest().GetMetadata().GetName(); got != "task" {
		t.Fatalf("manifest name %q, want task", got)
	}
	r.SetManifest(nil)
	if r.Manifest() != nil || r.Clone().Manifest() != nil {
		t.Fatal("a rollout without a manifest returns one")
	}
}
