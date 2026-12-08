package model

import (
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain"
)

// A task is keyed by its agent and name; it is an orphan of every store but the
// one its label names; Clone and the accessors share nothing with it, status
// included. The agent ID and the name must not be empty, and the agent ID holds
// no NUL.
func TestAgentTask(t *testing.T) {
	msg := "exit 3"
	status := &taskv1.TaskStatus{
		Phase: taskv1.TaskPhase_TASK_PHASE_FAILED, Error: &msg,
		Conditions: []*taskv1.TaskCondition{{Type: "Ready", Reason: "Crashed"}},
	}
	reported, created := time.Unix(2000, 5), time.Unix(1000, 7)
	task, err := NewAgentTask("agent-a", "job", "uid-1", 4, "store-1", status, "refused", reported, created)
	if err != nil {
		t.Fatal(err)
	}
	if task.ID() != "agent-a\x00job" || task.ID() != AgentTaskID("agent-a", "job") || !task.UpdatedAt().Equal(reported) || !task.CreatedAt().Equal(created) {
		t.Fatalf("ID %q, updated %v, created %v", task.ID(), task.UpdatedAt(), task.CreatedAt())
	}
	if task.Orphan("store-1") || !task.Orphan("store-2") || !task.Orphan("") {
		t.Fatal("Orphan is not true exactly for another store")
	}

	status.Conditions[0].Reason = "changed"
	task.Status().Conditions[0].Reason = "changed"
	clone := task.Clone()
	clone.Status().Conditions[0].Reason = "changed"
	if got := task.Status().GetConditions()[0].GetReason(); got != "Crashed" {
		t.Fatalf("the status shares its conditions with a copy: reason %q", got)
	}
	if !proto.Equal(clone.Status(), task.Status()) {
		t.Fatal("the clone's status differs from the task's")
	}
	if (*AgentTask)(nil).Clone() != nil {
		t.Fatal("Clone of nil is not nil")
	}

	for name, args := range map[string][2]string{
		"no agent ID": {"", "job"},
		"NUL in it":   {"agent\x00a", "job"},
		"no name":     {"agent-a", ""},
	} {
		if _, err := NewAgentTask(args[0], args[1], "", 0, "", nil, "", reported, created); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: err = %v, want ErrInvalidArgument", name, err)
		}
	}
}
