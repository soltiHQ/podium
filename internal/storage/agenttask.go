package storage

import (
	"context"

	"github.com/soltiHQ/control-plane/domain/model"
)

// AgentTaskStore keeps the tasks agents reported, of this store and orphans.
type AgentTaskStore interface {
	// UpsertAgentTask creates or replaces the task of the agent with the name.
	//
	// Returns:
	//   - ErrInvalidArgument if the task is nil, or has no agent ID, name or creation time.
	//   - ErrUnavailable if the backend is temporarily unavailable.
	//   - ErrInternal for unexpected storage failures.
	UpsertAgentTask(ctx context.Context, t *model.AgentTask) error

	// DeleteAgentTask deletes the task of the agent with the name. A task that
	// is not there is no error.
	//
	// Returns:
	//   - ErrInvalidArgument if the agent ID or the name is empty.
	//   - ErrUnavailable if the backend is temporarily unavailable.
	//   - ErrInternal for unexpected storage failures.
	DeleteAgentTask(ctx context.Context, agentID, name string) error

	// DeleteAgentTasksByAgent deletes every task of the agent. An agent with
	// none is no error.
	//
	// Returns:
	//   - ErrInvalidArgument if the agent ID is empty.
	//   - ErrUnavailable if the backend is temporarily unavailable.
	//   - ErrInternal for unexpected storage failures.
	DeleteAgentTasksByAgent(ctx context.Context, agentID string) error

	// ListAgentTasks returns every task of the agent, orphans included, sorted
	// by name; empty for an agent with none.
	//
	// Returns:
	//   - ErrInvalidArgument if the agent ID is empty.
	//   - ErrUnavailable if the backend is temporarily unavailable.
	//   - ErrInternal for unexpected storage failures.
	ListAgentTasks(ctx context.Context, agentID string) ([]*model.AgentTask, error)
}

// ValidateAgentTask refuses with ErrInvalidArgument a task that is nil or has
// no agent ID, name or creation time.
func ValidateAgentTask(t *model.AgentTask) error {
	if t == nil || t.AgentID() == "" || t.Name() == "" {
		return ErrInvalidArgument
	}
	return ValidateEntity(t)
}
