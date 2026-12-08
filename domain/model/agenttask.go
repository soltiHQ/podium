package model

import (
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain"
)

var _ domain.Entity[*AgentTask] = (*AgentTask)(nil)

// AgentTask is a task an agent reported: one of this store's, or an orphan, a
// task that carries the label of another store. The agent and the task's name
// identify it; the store ID is the one in the task's ManagedByLabel.
type AgentTask struct {
	agentID    string
	name       string
	uid        string
	generation uint64
	storeID    string
	status     *taskv1.TaskStatus
	applyError string
	reportedAt time.Time
	createdAt  time.Time
}

// NewAgentTask returns the task name of the agent agentID reported at reportedAt:
// the task of the store storeID, created at createdAt, at generation, with the
// status the agent observed and the error it refused the desired manifest with.
// The agent ID and the name must not be empty, and the agent ID must not hold a
// NUL, which ID separates the two with.
func NewAgentTask(agentID, name, uid string, generation uint64, storeID string, status *taskv1.TaskStatus, applyError string, reportedAt, createdAt time.Time) (*AgentTask, error) {
	switch {
	case agentID == "":
		return nil, fmt.Errorf("%w: agent task: the agent ID is empty", domain.ErrInvalidArgument)
	case strings.ContainsRune(agentID, 0):
		return nil, fmt.Errorf("%w: agent task: the agent ID holds a NUL", domain.ErrInvalidArgument)
	case name == "":
		return nil, fmt.Errorf("%w: agent task: the name is empty", domain.ErrInvalidArgument)
	}
	return &AgentTask{
		agentID: agentID, name: name, uid: uid, generation: generation, storeID: storeID,
		status: cloneStatus(status), applyError: applyError, reportedAt: reportedAt, createdAt: createdAt,
	}, nil
}

// AgentTaskID returns the key of the task name of the agent agentID: the agent
// ID, a NUL and the name.
func AgentTaskID(agentID, name string) string { return agentID + "\x00" + name }

// ID returns the key of the task, AgentTaskID of its agent and name.
func (t *AgentTask) ID() string { return AgentTaskID(t.agentID, t.name) }

// AgentID returns the ID of the agent that reported the task.
func (t *AgentTask) AgentID() string { return t.agentID }

// Name returns the name of the task.
func (t *AgentTask) Name() string { return t.name }

// UID returns the UID of the task.
func (t *AgentTask) UID() string { return t.uid }

// Generation returns the generation of the task.
func (t *AgentTask) Generation() uint64 { return t.generation }

// StoreID returns the ID of the store named in the task's label, empty for none.
func (t *AgentTask) StoreID() string { return t.storeID }

// Status returns a copy of the status the agent observed, nil for none.
func (t *AgentTask) Status() *taskv1.TaskStatus { return cloneStatus(t.status) }

// ApplyError returns the error the agent refused the desired manifest with.
func (t *AgentTask) ApplyError() string { return t.applyError }

// ReportedAt returns when the agent last reported the task.
func (t *AgentTask) ReportedAt() time.Time { return t.reportedAt }

// CreatedAt returns when the task was created.
func (t *AgentTask) CreatedAt() time.Time { return t.createdAt }

// UpdatedAt returns when the agent last reported the task.
func (t *AgentTask) UpdatedAt() time.Time { return t.reportedAt }

// Orphan reports whether the task belongs to a store other than storeID.
func (t *AgentTask) Orphan(storeID string) bool { return t.storeID != storeID }

// Clone returns a copy.
func (t *AgentTask) Clone() *AgentTask {
	if t == nil {
		return nil
	}
	c := *t
	c.status = cloneStatus(t.status)
	return &c
}

func cloneStatus(s *taskv1.TaskStatus) *taskv1.TaskStatus {
	if s == nil {
		return nil
	}
	return proto.Clone(s).(*taskv1.TaskStatus)
}
