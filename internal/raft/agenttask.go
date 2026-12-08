package raft

import (
	"context"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

func (s *Store) UpsertAgentTask(ctx context.Context, t *model.AgentTask) error {
	return s.WithTx(ctx, func(tx storage.Storage) error { return tx.UpsertAgentTask(ctx, t) })
}

func (s *Store) DeleteAgentTask(ctx context.Context, agentID, name string) error {
	return s.WithTx(ctx, func(tx storage.Storage) error { return tx.DeleteAgentTask(ctx, agentID, name) })
}

func (s *Store) DeleteAgentTasksByAgent(ctx context.Context, agentID string) error {
	return s.WithTx(ctx, func(tx storage.Storage) error { return tx.DeleteAgentTasksByAgent(ctx, agentID) })
}

func (s *Store) ListAgentTasks(ctx context.Context, agentID string) ([]*model.AgentTask, error) {
	return s.inner.ListAgentTasks(ctx, agentID)
}
