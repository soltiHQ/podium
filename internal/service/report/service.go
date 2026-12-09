// Package report takes in what agents report: the tasks each observed, the runs
// of them that finished, and the revision of its desired state it applied.
package report

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/service/history"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// ErrUnknownAgent is the error of a report, or of KnownTasks, of an agent that
// has no row: a poll registers the agent before it writes. It is
// storage.ErrNotFound.
var ErrUnknownAgent = fmt.Errorf("%w: report: the agent has no row", storage.ErrNotFound)

// reconciledType is the type of the condition that says whether the agent's
// controller took in a task's generation.
const reconciledType = "Reconciled"

// Service takes in the reports of agents, on the replica that leads.
type Service struct {
	logger  zerolog.Logger
	store   storage.Storage
	history *history.Service
	hub     *event.Hub
	now     func() time.Time
}

// New returns the service that takes reports into store, finished runs into the
// archive of hist, and tells hub what they changed.
func New(store storage.Storage, hist *history.Service, hub *event.Hub, logger zerolog.Logger) *Service {
	if store == nil || hist == nil || hub == nil {
		panic("report.New: nil store, history or hub")
	}
	return &Service{
		logger:  logger.With().Str("service", "report").Logger(),
		store:   store,
		history: hist,
		hub:     hub,
		now:     time.Now,
	}
}

// changes is what a report changed, which the views are told of once it
// committed.
type changes struct {
	agents   bool      // the agent's row or its tasks
	rollouts bool      // the status of a rollout
	failed   []failure // the rollouts that turned Failed
	skipped  int       // the entries of the report left out
	archived bool      // whether runs went to the archive, whose counters moved
	older    uint64    // the applied revision podium holds, when the report is older: left out whole
}

// failure is a rollout that turned Failed, for the issue it records.
type failure struct {
	specID, specName, reason string
}

// Apply takes in r, a report of the agent agentID, in one transaction. It
// records the revision of the store r names that the agent applied, and when
// that is this store's, what the agent reports of its tasks:
//   - a task it reports replaces the stored one, a deleted one goes;
//   - a full report lists every task and orphan on the agent: a stored one it
//     does not list goes, and without orphans it ends the purge the desired
//     state asked for, without a new revision, as none is left to purge;
//   - the rollout of a task, by its name (wire.TaskNameForSpec), takes the
//     status the report gives it once the agent applied the rollout's revision:
//     Failed with the reason when the agent refused the manifest or the
//     Reconciled condition is False, Synced when the agent's controller
//     processed the task's generation, Pending otherwise and before; a full
//     report sets every rollout with a manifest, whose task it may not list;
//   - the finished runs are archived (history.Service.RecordInTx), with the
//     spec of the task's rollout, the agent's name and the time of the report.
//
// A report of another store records only what the agent applied: the rest is
// of that store. A report of the store the agent applied last whose applied
// revision is below the one podium holds is older than the agent's last, as
// one a follower sends again after a leader handover that lands after the
// agent's next report: it is left out whole, and logged. The text the agent
// reports is bounded: a task's error and the
// refusal of a manifest to model.ExecutionErrorMaxBytes, and the reason a
// rollout keeps to model.MaxAgentTextBytes. An entry that cannot be stored, a
// task without a name or a run the archive refuses, is left out and logged.
// Applying a report again changes nothing more, so a follower may send it
// again after a leader handover.
//
// Once the transaction committed, the agent views and the spec views are told
// of what changed, and each rollout that turned Failed records a SyncFailed
// issue. An agent without a row is ErrUnknownAgent, and a store without its
// store meta storage.ErrNoStoreMeta.
func (s *Service) Apply(ctx context.Context, agentID string, r *agentv1.ReportRequest) error {
	if agentID == "" || r == nil {
		return storage.ErrInvalidArgument
	}
	now := s.now()
	var c changes
	err := s.store.WithTx(ctx, func(tx storage.Storage) error {
		c = changes{}
		return s.apply(ctx, tx, agentID, r, now, &c)
	})
	if err != nil {
		if c.archived {
			// The archive counted rows that may not have landed.
			s.history.Resume()
		}
		return err
	}
	if c.older > 0 {
		s.logger.Info().Str("agent_id", agentID).Uint64("applied_revision", r.GetAppliedRevision()).Uint64("held_revision", c.older).
			Msg("report: older than the agent's last, left out")
	}
	if c.skipped > 0 {
		s.logger.Warn().Str("agent_id", agentID).Int("skipped", c.skipped).Msg("report: entries left out: a task without a name, or a run the archive refuses")
	}
	for _, f := range c.failed {
		s.hub.Record(event.SyncFailed, event.Payload{ID: f.specID, Name: f.specName, Detail: f.reason, By: "report"})
	}
	if c.rollouts {
		s.hub.Notify(event.RefreshSpecs)
	}
	if c.agents {
		s.hub.Notify(event.RefreshAgents)
	}
	return nil
}

// apply runs Apply in tx, and notes what it changed in c.
func (s *Service) apply(ctx context.Context, tx storage.Storage, agentID string, r *agentv1.ReportRequest, now time.Time, c *changes) error {
	a, err := tx.GetAgent(ctx, agentID)
	if errors.Is(err, storage.ErrNotFound) {
		return ErrUnknownAgent
	}
	if err != nil {
		return err
	}
	meta, err := storage.RequireStoreMeta(ctx, tx)
	if err != nil {
		return err
	}
	if a.AppliedStoreID() == r.GetStoreId() && r.GetAppliedRevision() < a.AppliedRevision() {
		c.older = a.AppliedRevision()
		return nil
	}
	written := false
	if a.AppliedStoreID() != r.GetStoreId() || a.AppliedRevision() != r.GetAppliedRevision() {
		a.SetAppliedStoreID(r.GetStoreId())
		a.SetAppliedRevision(r.GetAppliedRevision())
		a.SetAppliedAt(now)
		written = true
	}
	if r.GetStoreId() == meta.ID() {
		if err := s.storeTasks(ctx, tx, agentID, meta.ID(), r, now, c); err != nil {
			return err
		}
		rollouts, err := s.setRollouts(ctx, tx, agentID, r, c)
		if err != nil {
			return err
		}
		if err := s.archive(ctx, tx, a, r.GetRuns(), rollouts, now, c); err != nil {
			return err
		}
		if r.GetFull() && len(r.GetOrphans()) == 0 && a.PurgeOrphans() {
			a.SetPurgeOrphans(false)
			written = true
		}
	}
	if !written {
		return nil
	}
	c.agents = true
	return tx.UpsertAgent(ctx, a)
}

// storeTasks stores the tasks r reports of the agent agentID, of the store
// storeID, and for a full report its orphans, and deletes the stored ones it
// says left.
func (s *Service) storeTasks(ctx context.Context, tx storage.Storage, agentID, storeID string, r *agentv1.ReportRequest, now time.Time, c *changes) error {
	stored, err := tx.ListAgentTasks(ctx, agentID)
	if err != nil {
		return err
	}
	byName := make(map[string]*model.AgentTask, len(stored))
	for _, t := range stored {
		byName[t.Name()] = t
	}
	listed := make(map[string]bool, len(r.GetTasks())+len(r.GetOrphans()))
	upsert := func(name, uid string, generation uint64, store string, status *taskv1.TaskStatus, applyError string) error {
		listed[name] = true
		createdAt := now
		old := byName[name]
		if old != nil {
			createdAt = old.CreatedAt()
		}
		t, err := model.NewAgentTask(agentID, name, uid, generation, store, capStatus(status), capText(applyError), now, createdAt)
		if err != nil {
			c.skipped++
			return nil
		}
		if old == nil || !sameTask(old, t) {
			c.agents = true
		}
		return tx.UpsertAgentTask(ctx, t)
	}
	for _, t := range r.GetTasks() {
		switch {
		case t.GetName() == "":
			c.skipped++
		case t.GetDeleted():
			listed[t.GetName()] = true
			if byName[t.GetName()] != nil {
				c.agents = true
			}
			if err := tx.DeleteAgentTask(ctx, agentID, t.GetName()); err != nil {
				return err
			}
		default:
			if err := upsert(t.GetName(), t.GetUid(), t.GetGeneration(), storeID, t.GetStatus(), t.GetApplyError()); err != nil {
				return err
			}
		}
	}
	if !r.GetFull() {
		return nil
	}
	for _, o := range r.GetOrphans() {
		if err := upsert(o.GetName(), o.GetUid(), 0, o.GetStoreId(), o.GetStatus(), ""); err != nil {
			return err
		}
	}
	for _, t := range stored {
		if listed[t.Name()] {
			continue
		}
		c.agents = true
		if err := tx.DeleteAgentTask(ctx, agentID, t.Name()); err != nil {
			return err
		}
	}
	return nil
}

// sameTask reports whether two rows of a task hold the same observation.
func sameTask(a, b *model.AgentTask) bool {
	return a.UID() == b.UID() && a.Generation() == b.Generation() && a.StoreID() == b.StoreID() &&
		a.ApplyError() == b.ApplyError() && proto.Equal(a.Status(), b.Status())
}

// setRollouts sets the status that r gives the agent's rollouts, and returns
// the agent's rollouts by task name.
func (s *Service) setRollouts(ctx context.Context, tx storage.Storage, agentID string, r *agentv1.ReportRequest, c *changes) (map[string]*model.Rollout, error) {
	rollouts, err := storage.AllRollouts(ctx, tx, tx.BuildRolloutFilter(storage.RolloutQueryCriteria{AgentID: agentID}))
	if err != nil {
		return nil, err
	}
	observed := make(map[string]*agentv1.TaskReport, len(r.GetTasks()))
	for _, t := range r.GetTasks() {
		observed[t.GetName()] = t
	}
	byName := make(map[string]*model.Rollout, len(rollouts))
	for _, ro := range rollouts {
		name := wire.TaskNameForSpec(ro.SpecID())
		byName[name] = ro
		t, mentioned := observed[name]
		if ro.Manifest() == nil || (!mentioned && !r.GetFull()) {
			continue
		}
		status, reason := verdict(ro, r.GetAppliedRevision(), t)
		turned := false
		switch {
		case status == enum.SyncStatusSynced && (ro.Status() != status || ro.ObservedGeneration() != ro.DesiredGeneration()):
			ro.MarkSynced(ro.DesiredGeneration())
		case status == enum.SyncStatusFailed && (ro.Status() != status || ro.Error() != reason):
			turned = ro.Status() != status
			ro.MarkFailed(reason)
		case status == enum.SyncStatusPending && ro.Status() != status:
			ro.MarkPending(ro.DesiredGeneration())
		default:
			continue
		}
		c.rollouts = true
		if turned {
			c.failed = append(c.failed, failure{specID: ro.SpecID(), specName: specName(ctx, tx, ro.SpecID()), reason: reason})
		}
		if err := tx.UpsertRollout(ctx, ro); err != nil {
			return nil, err
		}
	}
	return byName, nil
}

// verdict is the status that t, what the agent reports of a rollout's task, nil
// for none, gives the rollout r once the agent applied revision applied, with
// the reason of a failure.
func verdict(r *model.Rollout, applied uint64, t *agentv1.TaskReport) (enum.SyncStatus, string) {
	if t == nil || t.GetDeleted() || applied < r.Revision() {
		return enum.SyncStatusPending, ""
	}
	if t.GetApplyError() != "" {
		return enum.SyncStatusFailed, model.CapAgentText(t.GetApplyError())
	}
	status := t.GetStatus()
	for _, cond := range status.GetConditions() {
		if cond.GetType() == reconciledType && cond.GetStatus() == taskv1.ConditionStatus_CONDITION_STATUS_FALSE {
			return enum.SyncStatusFailed, model.CapAgentText(conditionText(cond))
		}
	}
	if status != nil && t.GetGeneration() > 0 && status.GetObservedGeneration() == t.GetGeneration() {
		return enum.SyncStatusSynced, ""
	}
	return enum.SyncStatusPending, ""
}

// conditionText is the reason a condition that does not hold gives: its reason
// and its message.
func conditionText(c *taskv1.TaskCondition) string {
	switch {
	case c.GetReason() != "" && c.GetMessage() != "":
		return c.GetReason() + ": " + c.GetMessage()
	case c.GetReason() != "":
		return c.GetReason()
	case c.GetMessage() != "":
		return c.GetMessage()
	}
	return reconciledType + " is False"
}

// archive archives the finished runs of runs, of the agent a, with the spec of
// the rollout of their task in rollouts.
func (s *Service) archive(ctx context.Context, tx storage.Storage, a *model.Agent, runs []*agentv1.RunReport, rollouts map[string]*model.Rollout, now time.Time, c *changes) error {
	recs := make([]*model.ExecutionRecord, 0, len(runs))
	for _, rr := range runs {
		run := rr.GetRun()
		status, terminal := runStatus(run.GetPhase())
		if !terminal || run.FinishedAt == nil {
			continue
		}
		var specID, name string
		if ro := rollouts[rr.GetTaskName()]; ro != nil {
			specID, name = ro.SpecID(), specName(ctx, tx, ro.SpecID())
		}
		rec, err := model.NewExecutionRecord(model.ExecutionRecordParams{
			AgentID: a.ID(), AgentName: a.Name(), TaskName: rr.GetTaskName(), TaskUID: rr.GetTaskUid(),
			Generation: run.GetGeneration(), Attempt: run.GetAttempt(), Status: status,
			StartedAtMs: run.GetStartedAt(), FinishedAtMs: run.GetFinishedAt(), ExitCode: run.ExitCode, Error: capText(run.GetError()),
			WorkloadAPIVersion: run.GetWorkloadApiVersion(), WorkloadKind: run.GetWorkloadKind(),
			SpecID: specID, SpecName: name, CapturedAt: now,
		})
		if err != nil {
			c.skipped++
			continue
		}
		recs = append(recs, rec)
	}
	if len(recs) == 0 {
		return nil
	}
	c.archived = true
	return s.history.RecordInTx(ctx, tx, recs)
}

// runStatus is the status the archive keeps of a run that ended in phase, and
// whether the phase is terminal.
func runStatus(phase taskv1.TaskPhase) (string, bool) {
	switch phase {
	case taskv1.TaskPhase_TASK_PHASE_SUCCEEDED:
		return "succeeded", true
	case taskv1.TaskPhase_TASK_PHASE_FAILED:
		return "failed", true
	case taskv1.TaskPhase_TASK_PHASE_TIMEOUT:
		return "timeout", true
	case taskv1.TaskPhase_TASK_PHASE_CANCELED:
		return "canceled", true
	case taskv1.TaskPhase_TASK_PHASE_EXHAUSTED:
		return "exhausted", true
	}
	return "", false
}

// specName is the name of the spec specID, empty when tx cannot read it.
func specName(ctx context.Context, tx storage.Storage, specID string) string {
	ts, err := tx.GetSpec(ctx, specID)
	if err != nil {
		return ""
	}
	return ts.Name()
}

// capStatus returns st with its error cut by capText, st itself when it needs
// no cut.
func capStatus(st *taskv1.TaskStatus) *taskv1.TaskStatus {
	if st == nil || len(st.GetError()) <= model.ExecutionErrorMaxBytes {
		return st
	}
	c := proto.Clone(st).(*taskv1.TaskStatus)
	cut := capText(c.GetError())
	c.Error = &cut
	return c
}

// capText cuts an agent's error to model.ExecutionErrorMaxBytes, on a UTF-8
// boundary.
func capText(s string) string {
	if len(s) <= model.ExecutionErrorMaxBytes {
		return s
	}
	cut := model.ExecutionErrorMaxBytes
	for i := 0; i < utf8.UTFMax && cut > 0 && !utf8.RuneStart(s[cut]); i++ {
		cut--
	}
	return s[:cut]
}

// KnownTasks returns the names of the tasks of the agent agentID that podium
// knows: those of its rollouts, and those it reported, orphans included. An
// agent without a row is ErrUnknownAgent.
func (s *Service) KnownTasks(ctx context.Context, agentID string) (map[string]bool, error) {
	_, err := s.store.GetAgent(ctx, agentID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, ErrUnknownAgent
	}
	if err != nil {
		return nil, err
	}
	rollouts, err := storage.AllRollouts(ctx, s.store, s.store.BuildRolloutFilter(storage.RolloutQueryCriteria{AgentID: agentID}))
	if err != nil {
		return nil, err
	}
	tasks, err := s.store.ListAgentTasks(ctx, agentID)
	if err != nil {
		return nil, err
	}
	known := make(map[string]bool, len(rollouts)+len(tasks))
	for _, r := range rollouts {
		known[wire.TaskNameForSpec(r.SpecID())] = true
	}
	for _, t := range tasks {
		known[t.Name()] = true
	}
	return known, nil
}
