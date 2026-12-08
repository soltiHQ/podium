package inmemory

import (
	"context"
	"maps"
	"slices"

	"github.com/soltiHQ/control-plane/domain"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// snapshot is a shallow copy of every GenericStore's data map. Values are
// already stored as clones by the write path, so a map-level copy is
// sufficient for rollback.
type snapshot struct {
	agents      map[string]*model.Agent
	agentCreds  map[string]*model.AgentCredential
	users       map[string]*model.User
	roles       map[string]*model.Role
	credentials map[string]*model.Credential
	verifiers   map[string]*model.Verifier
	sessions    map[string]*model.Session
	specs       map[string]*model.Spec
	rollouts    map[string]*model.Rollout
	executions  map[string]*model.ExecutionRecord

	workloadSchemas map[string]*model.WorkloadSchema

	meta       *model.StoreMeta
	agentTasks map[string]*model.AgentTask
}

func (s *state) takeSnapshot() snapshot {
	return snapshot{
		agents:      copyMap(s.agents),
		agentCreds:  copyMap(s.agentCreds),
		users:       copyMap(s.users),
		roles:       copyMap(s.roles),
		credentials: copyMap(s.credentials),
		verifiers:   copyMap(s.verifiers),
		sessions:    copyMap(s.sessions),
		specs:       copyMap(s.specs),
		rollouts:    copyMap(s.rollouts),
		executions:  copyMap(s.executions),

		workloadSchemas: copyMap(s.workloadSchemas),

		meta:       s.meta,
		agentTasks: maps.Clone(s.agentTasks),
	}
}

func (s *state) restoreSnapshot(snap snapshot) {
	restoreMap(s.agents, snap.agents)
	restoreMap(s.agentCreds, snap.agentCreds)
	restoreMap(s.users, snap.users)
	restoreMap(s.roles, snap.roles)
	restoreMap(s.credentials, snap.credentials)
	restoreMap(s.verifiers, snap.verifiers)
	restoreMap(s.sessions, snap.sessions)
	restoreMap(s.specs, snap.specs)
	restoreMap(s.rollouts, snap.rollouts)
	restoreMap(s.executions, snap.executions)
	restoreMap(s.workloadSchemas, snap.workloadSchemas)
	s.meta = snap.meta
	s.agentTasks = snap.agentTasks
}

func copyMap[T domain.Entity[T]](g *GenericStore[T]) map[string]T {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make(map[string]T, len(g.data))
	for k, v := range g.data {
		out[k] = v
	}
	return out
}

func restoreMap[T domain.Entity[T]](g *GenericStore[T], snap map[string]T) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.data = snap
}

// WithTx excludes every public read and write until the callback commits or
// rolls back. The callback receives ungated operations, so nested transactions
// compose without attempting to reacquire the gate. A cancelled callback is
// rolled back even when it returns nil. The log records roll back by their
// journal, so that a transaction copies none of them. A transaction that
// committed tells the sink its keys once it released the gate (WithSink).
func (s *Store) WithTx(ctx context.Context, fn func(tx storage.Storage) error) error {
	if fn == nil {
		return storage.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	keys, err := s.transact(ctx, fn)
	s.notify(keys)
	return err
}

// transact runs the transaction of WithTx under the gate, and returns the keys
// of its writes once it committed.
func (s *Store) transact(ctx context.Context, fn func(tx storage.Storage) error) ([]string, error) {
	s.gate.Lock()
	defer s.gate.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snap := s.takeSnapshot()
	s.logs.begin()
	committed := false
	defer func() {
		if committed {
			s.logs.commit()
			return
		}
		s.restoreSnapshot(snap)
		s.logs.rollback()
		s.changes(false)
	}()
	if err := fn(s.state); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	committed = true
	return s.changes(true), nil
}

// write runs fn, one write of the state outside a transaction, under the gate,
// and tells the sink the keys of what it wrote once it succeeded and the gate
// is released.
func (s *Store) write(fn func() error) error {
	var keys []string
	err := func() error {
		s.gate.Lock()
		defer s.gate.Unlock()
		err := fn()
		keys = s.changes(err == nil)
		return err
	}()
	s.notify(keys)
	return err
}

// notify tells the sink keys, unless there are none.
func (s *Store) notify(keys []string) {
	if len(keys) > 0 {
		s.sink(keys...)
	}
}

// note records key for the sink of a store with one. The gate is held.
func (s *state) note(key string) {
	if s.sink != nil {
		s.changed[key] = struct{}{}
	}
}

// changes returns the keys recorded since the last call, or none when their
// writes did not commit, and forgets them. The gate is held.
func (s *state) changes(committed bool) []string {
	if len(s.changed) == 0 {
		return nil
	}
	var keys []string
	if committed {
		keys = slices.Collect(maps.Keys(s.changed))
	}
	clear(s.changed)
	return keys
}

func (s *state) WithTx(ctx context.Context, fn func(tx storage.Storage) error) error {
	if fn == nil {
		return storage.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(s)
}
