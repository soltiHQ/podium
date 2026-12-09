package inmemory

import (
	"context"
	"sort"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

func (s *state) UpsertAgentTask(ctx context.Context, t *model.AgentTask) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := storage.ValidateAgentTask(t); err != nil {
		return err
	}
	s.agentTasks[t.ID()] = t.Clone()
	return nil
}

func (s *state) DeleteAgentTask(ctx context.Context, agentID, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if agentID == "" || name == "" {
		return storage.ErrInvalidArgument
	}
	delete(s.agentTasks, model.AgentTaskID(agentID, name))
	return nil
}

func (s *state) DeleteAgentTasksByAgent(ctx context.Context, agentID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if agentID == "" {
		return storage.ErrInvalidArgument
	}
	for id, t := range s.agentTasks {
		if t.AgentID() == agentID {
			delete(s.agentTasks, id)
		}
	}
	return nil
}

func (s *state) ListAgentTasks(ctx context.Context, agentID string) ([]*model.AgentTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if agentID == "" {
		return nil, storage.ErrInvalidArgument
	}
	out := []*model.AgentTask{}
	for _, t := range s.agentTasks {
		if t.AgentID() == agentID {
			out = append(out, t.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out, nil
}

func (s *Store) UpsertAgentTask(ctx context.Context, t *model.AgentTask) error {
	s.gate.Lock()
	defer s.gate.Unlock()
	return s.state.UpsertAgentTask(ctx, t)
}

func (s *Store) DeleteAgentTask(ctx context.Context, agentID, name string) error {
	s.gate.Lock()
	defer s.gate.Unlock()
	return s.state.DeleteAgentTask(ctx, agentID, name)
}

func (s *Store) DeleteAgentTasksByAgent(ctx context.Context, agentID string) error {
	s.gate.Lock()
	defer s.gate.Unlock()
	return s.state.DeleteAgentTasksByAgent(ctx, agentID)
}

func (s *Store) ListAgentTasks(ctx context.Context, agentID string) ([]*model.AgentTask, error) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	return s.state.ListAgentTasks(ctx, agentID)
}
