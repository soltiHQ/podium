package overlay

import (
	"context"
	"errors"
	"sort"
	"strings"

	raftv1 "github.com/soltiHQ/control-plane/api/gen/solti/raft/v1"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/storage"
)

func (t *Tx) UpsertAgentTask(ctx context.Context, task *model.AgentTask) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := storage.ValidateAgentTask(task); err != nil {
		return err
	}
	msg := wire.AgentTaskToProto(task)
	row, err := wire.AgentTaskFromProto(msg)
	if err = decoded(row, err); err != nil {
		return err
	}
	t.agentTasks.put(row)
	t.record(&raftv1.Op{Op: &raftv1.Op_AgentTaskUpsert{AgentTaskUpsert: msg}})
	return nil
}

// DeleteAgentTask deletes the task the transaction sees; a task it does not see
// is no error and records nothing.
func (t *Tx) DeleteAgentTask(ctx context.Context, agentID, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if agentID == "" || name == "" {
		return storage.ErrInvalidArgument
	}
	id := model.AgentTaskID(agentID, name)
	if _, err := t.agentTasks.get(ctx, id, t.getBaseAgentTask); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		return err
	}
	t.agentTasks.drop(id)
	t.record(&raftv1.Op{Op: &raftv1.Op_AgentTaskDelete{AgentTaskDelete: &raftv1.AgentTaskKey{AgentId: agentID, Name: name}}})
	return nil
}

func (t *Tx) DeleteAgentTasksByAgent(ctx context.Context, agentID string) error {
	if agentID == "" {
		return storage.ErrInvalidArgument
	}
	inBase, err := t.base.ListAgentTasks(ctx, agentID)
	if err != nil {
		return err
	}
	if t.agentTasks.removeAll(inBase, func(r *model.AgentTask) bool { return r.AgentID() == agentID }) {
		t.record(&raftv1.Op{Op: &raftv1.Op_AgentTasksDeleteByAgent{AgentTasksDeleteByAgent: agentID}})
	}
	return nil
}

func (t *Tx) ListAgentTasks(ctx context.Context, agentID string) ([]*model.AgentTask, error) {
	if agentID == "" {
		return nil, storage.ErrInvalidArgument
	}
	rows, err := t.base.ListAgentTasks(ctx, agentID)
	if err != nil {
		return nil, err
	}
	own := t.agentTasks.own(func(r *model.AgentTask) bool { return r.AgentID() == agentID })
	out := make([]*model.AgentTask, 0, len(rows)+len(own))
	for _, r := range rows {
		if !t.agentTasks.written(r.ID()) {
			out = append(out, r)
		}
	}
	out = append(out, own...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out, nil
}

// getBaseAgentTask finds a task of the base by its ID, which holds the agent ID
// and the name apart.
func (t *Tx) getBaseAgentTask(ctx context.Context, id string) (*model.AgentTask, error) {
	agentID, name, _ := strings.Cut(id, "\x00")
	rows, err := t.base.ListAgentTasks(ctx, agentID)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.Name() == name {
			return r, nil
		}
	}
	return nil, storage.ErrNotFound
}
