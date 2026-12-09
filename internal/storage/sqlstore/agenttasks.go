package sqlstore

import (
	"context"
	"sort"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/snapshot"
)

// A reported agent task is keyed by model.AgentTaskID, the agent's ID and the
// task's name; its row holds the agent beside the body, for the by-agent listing
// and delete. Whether a task is an orphan follows from the store ID in its body.

var (
	agentTaskKind   = kind[*model.AgentTask]{"podium_agent_tasks", snapshot.UnmarshalAgentTaskJSON}
	upsertAgentTask = upsertSQL("podium_agent_tasks", "created_at", "agent_id", "body")
)

// UpsertAgentTask creates or replaces the task of an agent.
func (w *writer) UpsertAgentTask(ctx context.Context, t *model.AgentTask) error {
	if err := storage.ValidateAgentTask(t); err != nil {
		return err
	}
	body, err := snapshot.MarshalAgentTaskJSON(t)
	if err != nil {
		return err
	}
	agent, err := indexKey("task's agent ID", t.AgentID())
	if err != nil {
		return err
	}
	id, err := indexKey("agent task ID", t.ID())
	if err != nil {
		return err
	}
	created, err := columnTime("creation time", t.CreatedAt())
	if err != nil {
		return err
	}
	_, err = w.exec(ctx, upsertAgentTask, id, created, agent, body)
	return err
}

// ListAgentTasks returns every task of the agent, sorted by name; empty for none.
func (r *reader) ListAgentTasks(ctx context.Context, agentID string) ([]*model.AgentTask, error) {
	if agentID == "" {
		return nil, storage.ErrInvalidArgument
	}
	w := &where{}
	w.add("agent_id = ?", bin(agentID))
	tasks, err := queryAll(ctx, r, agentTaskKind, w, nil)
	if err != nil {
		return nil, err
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Name() < tasks[j].Name() })
	if tasks == nil {
		tasks = []*model.AgentTask{}
	}
	return tasks, nil
}

// DeleteAgentTask deletes the task of the agent; one that is not there is no error.
func (w *writer) DeleteAgentTask(ctx context.Context, agentID, name string) error {
	if agentID == "" || name == "" {
		return storage.ErrInvalidArgument
	}
	return w.deleteWhere(ctx, agentTaskKind.table, "id = ?", bin(model.AgentTaskID(agentID, name)))
}

// DeleteAgentTasksByAgent deletes every task of the agent; an agent with none is
// no error.
func (w *writer) DeleteAgentTasksByAgent(ctx context.Context, agentID string) error {
	if agentID == "" {
		return storage.ErrInvalidArgument
	}
	return w.deleteWhere(ctx, agentTaskKind.table, "agent_id = ?", bin(agentID))
}

// UpsertAgentTask creates or replaces the task of an agent, in a write
// transaction of its own.
func (s *Store) UpsertAgentTask(ctx context.Context, t *model.AgentTask) error {
	return s.write(ctx, func(w *writer) error { return w.UpsertAgentTask(ctx, t) })
}

// ListAgentTasks returns every task of the agent, from the replica for a
// read-only context.
func (s *Store) ListAgentTasks(ctx context.Context, agentID string) ([]*model.AgentTask, error) {
	return routed(ctx, s, func(r *reader) ([]*model.AgentTask, error) { return r.ListAgentTasks(ctx, agentID) })
}

// DeleteAgentTask deletes the task of the agent, in a write transaction of its
// own.
func (s *Store) DeleteAgentTask(ctx context.Context, agentID, name string) error {
	return s.write(ctx, func(w *writer) error { return w.DeleteAgentTask(ctx, agentID, name) })
}

// DeleteAgentTasksByAgent deletes every task of the agent, in a write
// transaction of its own.
func (s *Store) DeleteAgentTasksByAgent(ctx context.Context, agentID string) error {
	return s.write(ctx, func(w *writer) error { return w.DeleteAgentTasksByAgent(ctx, agentID) })
}
