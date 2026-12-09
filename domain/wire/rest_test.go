package wire

import (
	"testing"
	"time"

	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/model"
)

// A rollout says since when it is pending while it is, and only then.
func TestRolloutPendingSince(t *testing.T) {
	ro, err := model.NewRollout("spec-1", "agent-1", 1)
	if err != nil {
		t.Fatal(err)
	}
	since := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	ro.SetUpdatedAt(since)
	if got := RolloutEntryToREST(ro).PendingSince; got != since.Format(time.RFC3339) {
		t.Fatalf("pending rollout: pending_since %q, want %q", got, since.Format(time.RFC3339))
	}
	ro.MarkSynced(1)
	if got := RolloutEntryToREST(ro).PendingSince; got != "" {
		t.Fatalf("synced rollout: pending_since %q, want none", got)
	}
}

// A reported task maps to REST with the agent's status, its phase and
// conditions as strings, the store it belongs to, and, with the rollout of its
// spec, the slot of the rollout's manifest and the rollout itself.
func TestAgentTaskRESTTakesTheSlotFromTheRollout(t *testing.T) {
	code, at := int32(2), int64(5_000)
	status := &taskv1.TaskStatus{
		ObservedGeneration: 3, Phase: taskv1.TaskPhase_TASK_PHASE_FAILED, Attempt: 4, ExitCode: &code,
		Conditions: []*taskv1.TaskCondition{{Type: "Reconciled", Status: taskv1.ConditionStatus_CONDITION_STATUS_FALSE, ObservedGeneration: 3, LastTransitionTime: at, Reason: "RunnerNotFound", Message: "no runner"}},
	}
	reported := time.UnixMilli(9_000)
	task, err := model.NewAgentTask("agent-1", TaskNameForSpec("spec-1"), "uid-1", 3, "store-a", status, "", reported, time.UnixMilli(1_000))
	if err != nil {
		t.Fatal(err)
	}
	out := AgentTaskToREST(task, nil)
	if out.ID != TaskNameForSpec("spec-1") || out.UID != "uid-1" || out.Generation != 3 || out.ObservedGeneration != 3 || out.Attempt != 4 ||
		out.Status != "failed" || out.ExitCode == nil || *out.ExitCode != 2 || out.StoreID != "store-a" || out.CreatedAt != 1_000 || out.UpdatedAt != 9_000 ||
		out.Slot != "" || out.Rollout != nil {
		t.Fatalf("task without a rollout: %+v", out)
	}
	if len(out.Conditions) != 1 || out.Conditions[0].Status != "False" || out.Conditions[0].Reason != "RunnerNotFound" || out.Conditions[0].LastTransitionTime == nil || *out.Conditions[0].LastTransitionTime != at {
		t.Fatalf("conditions %+v", out.Conditions)
	}

	ro, err := model.NewRollout("spec-1", "agent-1", 1)
	if err != nil {
		t.Fatal(err)
	}
	ro.SetManifest(&taskv1.TaskManifest{Spec: &taskv1.TaskSpec{Slot: "lane-1"}})
	if out = AgentTaskToREST(task, ro); out.Slot != "lane-1" || out.Rollout == nil || out.Rollout.Status != "pending" || out.Rollout.AgentID != "agent-1" {
		t.Fatalf("task with a rollout: %+v", out)
	}
}
