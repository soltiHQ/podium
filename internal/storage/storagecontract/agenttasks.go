package storagecontract

import (
	"context"
	"strings"
	"testing"
	"time"

	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

const (
	thisStoreID  = "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e"
	otherStoreID = "a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0"
)

// agentTasks checks the tasks agents reported: a task round-trips with every
// field; a listing holds one agent's tasks, orphans included, by name; deleting
// what is not there is no error, so that a report resent after a leader
// handover applies again; a delete by agent drops the orphans too; a status
// with conditions and a 32 KiB error survive; and a transaction commits and
// rolls back.
func agentTasks(t *testing.T, newStore storeFunc) {
	t.Run("round trip", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		want := reportedTask(t, "agent-a", "task-a", thisStoreID, 3, minute(0))
		must(t, s.UpsertAgentTask(ctx, want))
		got, err := s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks", got, []*model.AgentTask{want}, equalAgentTask)

		next := reportedTask(t, "agent-a", "task-a", thisStoreID, 4, minute(0))
		must(t, s.UpsertAgentTask(ctx, next))
		got, err = s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks after the replacement", got, []*model.AgentTask{next}, equalAgentTask)

		// A task without a status reads back without one.
		bare, err := model.NewAgentTask("agent-a", "task-b", "", 0, "", nil, "", minute(1), minute(1))
		must(t, err)
		must(t, s.UpsertAgentTask(ctx, bare))
		got, err = s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks with a task without a status", got, []*model.AgentTask{next, bare}, equalAgentTask)

		noCreation, err := model.NewAgentTask("agent-a", "task-c", "", 0, "", nil, "", minute(1), time.Time{})
		must(t, err)
		var zero model.AgentTask
		expect(t,
			outcome{"UpsertAgentTask of nil", s.UpsertAgentTask(ctx, nil), storage.ErrInvalidArgument},
			outcome{"UpsertAgentTask of the zero task", s.UpsertAgentTask(ctx, &zero), storage.ErrInvalidArgument},
			outcome{"UpsertAgentTask without a creation time", s.UpsertAgentTask(ctx, noCreation), storage.ErrInvalidArgument},
			outcome{"ListAgentTasks of no agent", errOf(s.ListAgentTasks(ctx, "")), storage.ErrInvalidArgument},
			outcome{"DeleteAgentTask of no agent", s.DeleteAgentTask(ctx, "", "task-a"), storage.ErrInvalidArgument},
			outcome{"DeleteAgentTask of no name", s.DeleteAgentTask(ctx, "agent-a", ""), storage.ErrInvalidArgument},
			outcome{"DeleteAgentTasksByAgent of no agent", s.DeleteAgentTasksByAgent(ctx, ""), storage.ErrInvalidArgument},
			outcome{"ListAgentTasks with a done context", errOf(s.ListAgentTasks(doneContext(t), "agent-a")), context.Canceled},
		)
		got, err = s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks after the refused writes", got, []*model.AgentTask{next, bare}, equalAgentTask)
	})

	t.Run("list is per agent and sorted by name", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		// The creation times run against the names: the listing is by name.
		a3 := reportedTask(t, "agent-a", "task-3", thisStoreID, 1, minute(0))
		a1 := reportedTask(t, "agent-a", "task-1", thisStoreID, 1, minute(2))
		a2 := reportedTask(t, "agent-a", "task-2", otherStoreID, 1, minute(1))
		b1 := reportedTask(t, "agent-b", "task-1", thisStoreID, 1, minute(0))
		must(t, s.UpsertAgentTask(ctx, a3))
		must(t, s.UpsertAgentTask(ctx, b1))
		must(t, s.UpsertAgentTask(ctx, a1))
		must(t, s.UpsertAgentTask(ctx, a2))

		got, err := s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks of agent-a", got, []*model.AgentTask{a1, a2, a3}, equalAgentTask)
		got, err = s.ListAgentTasks(ctx, "agent-b")
		must(t, err)
		equalRows(t, "ListAgentTasks of agent-b", got, []*model.AgentTask{b1}, equalAgentTask)

		// An agent with none has an empty list, which is not nil.
		got, err = s.ListAgentTasks(ctx, "agent-none")
		must(t, err)
		if got == nil || len(got) != 0 {
			t.Errorf("ListAgentTasks of an agent without tasks: %v, want an empty, non-nil list", got)
		}

		// Deleting one task leaves the agent's others and the other agent's.
		must(t, s.DeleteAgentTask(ctx, "agent-a", "task-2"))
		got, err = s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks after DeleteAgentTask", got, []*model.AgentTask{a1, a3}, equalAgentTask)
		got, err = s.ListAgentTasks(ctx, "agent-b")
		must(t, err)
		equalRows(t, "ListAgentTasks of agent-b after DeleteAgentTask", got, []*model.AgentTask{b1}, equalAgentTask)
	})

	t.Run("delete of what is not there is no error", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		a := reportedTask(t, "agent-a", "task-a", thisStoreID, 1, minute(0))
		must(t, s.UpsertAgentTask(ctx, a))
		expect(t,
			outcome{"DeleteAgentTask of a task of no store", s.DeleteAgentTask(ctx, "agent-a", "task-never"), nil},
			outcome{"DeleteAgentTask of an agent without tasks", s.DeleteAgentTask(ctx, "agent-none", "task-a"), nil},
			outcome{"DeleteAgentTasksByAgent of an agent without tasks", s.DeleteAgentTasksByAgent(ctx, "agent-none"), nil},
			outcome{"DeleteAgentTask once", s.DeleteAgentTask(ctx, "agent-a", "task-a"), nil},
			outcome{"DeleteAgentTask again", s.DeleteAgentTask(ctx, "agent-a", "task-a"), nil},
			outcome{"DeleteAgentTasksByAgent after the delete", s.DeleteAgentTasksByAgent(ctx, "agent-a"), nil},
		)
		got, err := s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks", got, nil, equalAgentTask)

		// The same deletes in a transaction, which commits.
		must(t, s.UpsertAgentTask(ctx, a))
		must(t, s.WithTx(ctx, func(tx storage.Storage) error {
			expect(t,
				outcome{"DeleteAgentTask in a transaction", tx.DeleteAgentTask(ctx, "agent-a", "task-never"), nil},
				outcome{"DeleteAgentTasksByAgent in a transaction", tx.DeleteAgentTasksByAgent(ctx, "agent-none"), nil},
			)
			return nil
		}))
		got, err = s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks after the transaction", got, []*model.AgentTask{a}, equalAgentTask)
	})

	t.Run("delete by agent drops orphans too", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		own := reportedTask(t, "agent-a", "task-kept", thisStoreID, 1, minute(0))
		orphan := reportedTask(t, "agent-a", "task-orphan", otherStoreID, 1, minute(1))
		unlabeled, err := model.NewAgentTask("agent-a", "task-unlabeled", "uid", 1, "", nil, "", minute(2), minute(2))
		must(t, err)
		kept := reportedTask(t, "agent-b", "task-own", otherStoreID, 1, minute(0))
		must(t, s.UpsertAgentTask(ctx, own))
		must(t, s.UpsertAgentTask(ctx, orphan))
		must(t, s.UpsertAgentTask(ctx, unlabeled))
		must(t, s.UpsertAgentTask(ctx, kept))

		got, err := s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks before the delete", got, []*model.AgentTask{own, orphan, unlabeled}, equalAgentTask)
		for _, task := range got {
			if want := task.StoreID() != thisStoreID; task.Orphan(thisStoreID) != want {
				t.Errorf("Orphan of %s = %v, want %v", task.Name(), task.Orphan(thisStoreID), want)
			}
		}

		must(t, s.DeleteAgentTasksByAgent(ctx, "agent-a"))
		got, err = s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks after the delete", got, nil, equalAgentTask)
		got, err = s.ListAgentTasks(ctx, "agent-b")
		must(t, err)
		equalRows(t, "ListAgentTasks of agent-b after the delete", got, []*model.AgentTask{kept}, equalAgentTask)
	})

	t.Run("status with conditions and 32 KiB error survives", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		huge := strings.Repeat("é", 16<<10) // 32 KiB of two-byte runes
		status := fullTaskStatus(huge)
		want, err := model.NewAgentTask("agent-a", "task-a", "uid-a", 9, thisStoreID, status, huge, minute(3), minute(0))
		must(t, err)
		must(t, s.UpsertAgentTask(ctx, want))

		got, err := s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks", got, []*model.AgentTask{want}, equalAgentTask)
		if len(got) == 1 && (len(got[0].ApplyError()) != 32<<10 || len(got[0].Status().GetError()) != 32<<10) {
			t.Errorf("ListAgentTasks: apply error of %d bytes and status error of %d, want 32 KiB each",
				len(got[0].ApplyError()), len(got[0].Status().GetError()))
		}

		// A read hands out a copy: changing it changes no stored row.
		if len(got) == 1 {
			got[0].Status().Conditions[0].Reason = "changed"
			again, err := s.ListAgentTasks(ctx, "agent-a")
			must(t, err)
			equalRows(t, "ListAgentTasks after the caller changed a copy", again, []*model.AgentTask{want}, equalAgentTask)
		}
	})

	t.Run("a transaction commits and rolls back", func(t *testing.T) {
		s, ctx := newStore(t), t.Context()
		kept := reportedTask(t, "agent-a", "task-kept", thisStoreID, 1, minute(0))
		must(t, s.UpsertAgentTask(ctx, kept))

		added := reportedTask(t, "agent-a", "task-added", otherStoreID, 1, minute(1))
		err := s.WithTx(ctx, func(tx storage.Storage) error {
			if err := tx.UpsertAgentTask(ctx, added); err != nil {
				return err
			}
			if err := tx.DeleteAgentTask(ctx, "agent-a", "task-kept"); err != nil {
				return err
			}
			got, err := tx.ListAgentTasks(ctx, "agent-a")
			must(t, err)
			equalRows(t, "ListAgentTasks inside the transaction", got, []*model.AgentTask{added}, equalAgentTask)
			return errRollback
		})
		expect(t, outcome{"WithTx", err, errRollback})
		got, err := s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks after the rollback", got, []*model.AgentTask{kept}, equalAgentTask)

		must(t, s.WithTx(ctx, func(tx storage.Storage) error {
			if err := tx.UpsertAgentTask(ctx, added); err != nil {
				return err
			}
			return tx.DeleteAgentTask(ctx, "agent-a", "task-kept")
		}))
		got, err = s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks after the commit", got, []*model.AgentTask{added}, equalAgentTask)

		// A bulk delete rolls back too.
		err = s.WithTx(ctx, func(tx storage.Storage) error {
			if err := tx.DeleteAgentTasksByAgent(ctx, "agent-a"); err != nil {
				return err
			}
			return errRollback
		})
		expect(t, outcome{"WithTx of a bulk delete", err, errRollback})
		got, err = s.ListAgentTasks(ctx, "agent-a")
		must(t, err)
		equalRows(t, "ListAgentTasks after the bulk delete rolled back", got, []*model.AgentTask{added}, equalAgentTask)
	})
}

// reportedTask returns a task of the store storeID that agentID reported, at
// generation gen, with a status and created created minutes after the epoch.
func reportedTask(t *testing.T, agentID, name, storeID string, gen uint64, created time.Time) *model.AgentTask {
	t.Helper()
	task, err := model.NewAgentTask(agentID, name, "uid-"+name, gen, storeID, fullTaskStatus("exit 3"), "refused: "+name, created.Add(time.Hour), created)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// fullTaskStatus is a status with every field set, errText as its error.
func fullTaskStatus(errText string) *taskv1.TaskStatus {
	exit := int32(3)
	return &taskv1.TaskStatus{
		ObservedGeneration: 9,
		Phase:              taskv1.TaskPhase_TASK_PHASE_FAILED,
		Attempt:            2,
		Error:              &errText,
		ExitCode:           &exit,
		Conditions: []*taskv1.TaskCondition{
			{Type: "Ready", Status: taskv1.ConditionStatus_CONDITION_STATUS_FALSE, ObservedGeneration: 9, LastTransitionTime: 1700000000123, Reason: "Crashed", Message: "exit 3"},
			{Type: "Admitted", Status: taskv1.ConditionStatus_CONDITION_STATUS_TRUE, ObservedGeneration: 9, LastTransitionTime: 1700000000000, Reason: "Accepted"},
		},
	}
}

// equalAgentTask compares every accessor of a task read back with the one
// written.
func equalAgentTask(t *testing.T, what string, got, want *model.AgentTask) {
	t.Helper()
	if got == nil {
		t.Errorf("%s: nil task, want %s", what, want.Name())
		return
	}
	f := fields{t, what}
	f.same("AgentID", got.AgentID(), want.AgentID())
	f.same("Name", got.Name(), want.Name())
	f.same("UID", got.UID(), want.UID())
	f.same("Generation", got.Generation(), want.Generation())
	f.same("StoreID", got.StoreID(), want.StoreID())
	f.message("Status", got.Status(), want.Status())
	f.same("ApplyError", got.ApplyError(), want.ApplyError())
	f.instant("ReportedAt", got.ReportedAt(), want.ReportedAt())
	f.instant("CreatedAt", got.CreatedAt(), want.CreatedAt())
}
