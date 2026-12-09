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

// The bounds of what podium keeps of the tasks an agent reports, well above
// what an agent of the SDK sends, whose task name is at most 253 bytes, whose
// condition type, reason and message are at most 316 bytes, 1 KiB and 32 KiB,
// and whose task error is at most 32 KiB (model.ExecutionErrorMaxBytes). The
// count of conditions and of tasks is not bounded by the SDK: a few conditions,
// and hundreds of tasks, are what an agent runs.
const (
	// MaxAgentTasks is the most tasks podium keeps of one agent, its orphans
	// among them.
	MaxAgentTasks = 1024
	// maxTaskConditions is the most conditions a task's stored status keeps.
	maxTaskConditions = 16
	// maxConditionTextBytes bounds a condition's type and its reason, each; its
	// message keeps model.ExecutionErrorMaxBytes, as the task's error does.
	maxConditionTextBytes = 1 << 10
	// maxTaskKeyBytes bounds a task's name, its UID and the store ID of an
	// orphan, each: a task over it is left out.
	maxTaskKeyBytes = 1 << 10
)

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
	overCap  int       // the tasks left out as the agent holds MaxAgentTasks
	trimmed  int       // the task statuses cut to the bounds podium keeps
	archived bool      // whether runs went to the archive, whose counters moved
	older    uint64    // the applied revision podium holds, when the report is older: left out whole
	advanced uint64    // the agent's new revision, when the report moved the store past its applied one
}

// failure is a rollout that turned Failed, for the issue it records.
type failure struct {
	specID, specName, reason string
}

// Apply takes in r, a report of the agent agentID, in one transaction. It
// records the revision of the store r names that the agent applied, a store ID
// or empty, as the agent API admits no other (handler.AgentAPI.Report), and
// when that is this store's, what the agent reports of its tasks:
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
// agent's next report: it is left out whole, and logged. A report of this store
// whose applied revision is above the one the store holds for the agent comes
// from an agent that applied it before the store was restored from a backup:
// the store's revision moves past it and the agent takes the next one, in the
// report's transaction (storage.AdvancePastApplied), so that its next poll gets
// the store's desired state; that is logged at WARN. What podium keeps of
// the agent's tasks is bounded: MaxAgentTasks tasks of the agent, what the
// report removes making room first, and a full report's tasks coming before
// its orphans; a task's error and the refusal of a manifest cut to
// model.ExecutionErrorMaxBytes; a status's first maxTaskConditions conditions,
// each condition's type and reason cut to maxConditionTextBytes and its
// message to model.ExecutionErrorMaxBytes, and none of the fields podium does
// not know, of the status or of a condition, which no mode keeps then, and
// whose drop is not logged. The reason a rollout keeps is cut to
// model.MaxAgentTextBytes. An entry that cannot be stored, a task without a
// name or with a name, a UID or a store ID over maxTaskKeyBytes, or a run the
// archive refuses, is left out. What is left out or cut is logged at WARN.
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
	if c.advanced > 0 {
		s.logger.Warn().Str("agent_id", agentID).Uint64("applied_revision", r.GetAppliedRevision()).Uint64("revision", c.advanced).
			Msg("report: the agent applied a revision of this store above any the store holds for it: the store was restored from a backup; its revisions now continue past it")
	}
	if c.older > 0 {
		s.logger.Info().Str("agent_id", agentID).Uint64("applied_revision", r.GetAppliedRevision()).Uint64("held_revision", c.older).
			Msg("report: older than the agent's last, left out")
	}
	if c.skipped > 0 {
		s.logger.Warn().Str("agent_id", agentID).Int("skipped", c.skipped).
			Msg("report: entries left out: a task without a name or with a name, UID or store ID over 1 KiB, or a run the archive refuses")
	}
	if c.overCap > 0 {
		s.logger.Warn().Str("agent_id", agentID).Int("over_cap", c.overCap).Int("max_tasks", MaxAgentTasks).
			Msg("report: tasks left out: podium keeps no more tasks of an agent")
	}
	if c.trimmed > 0 {
		s.logger.Warn().Str("agent_id", agentID).Int("trimmed", c.trimmed).
			Msg("report: task statuses cut: their error, their conditions past 16, or a condition's text over its bound")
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
	advanced, err := storage.AdvancePastApplied(ctx, tx, a, r.GetStoreId(), r.GetAppliedRevision())
	if err != nil {
		return err
	}
	if advanced {
		c.advanced = a.Revision()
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
// says left, first: the agent keeps MaxAgentTasks tasks at most.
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
	for _, t := range r.GetTasks() {
		listed[t.GetName()] = true
	}
	if r.GetFull() {
		for _, o := range r.GetOrphans() {
			listed[o.GetName()] = true
		}
	}
	drop := func(name string) error {
		if byName[name] != nil {
			c.agents = true
			delete(byName, name)
		}
		return tx.DeleteAgentTask(ctx, agentID, name)
	}
	for _, t := range r.GetTasks() {
		if t.GetName() == "" || !t.GetDeleted() {
			continue
		}
		if err := drop(t.GetName()); err != nil {
			return err
		}
	}
	if r.GetFull() {
		for _, t := range stored {
			if !listed[t.Name()] {
				if err := drop(t.Name()); err != nil {
					return err
				}
			}
		}
	}
	upsert := func(name, uid string, generation uint64, store string, status *taskv1.TaskStatus, applyError string) error {
		if len(name) > maxTaskKeyBytes || len(uid) > maxTaskKeyBytes || len(store) > maxTaskKeyBytes {
			c.skipped++
			return nil
		}
		old := byName[name]
		if old == nil && len(byName) >= MaxAgentTasks {
			c.overCap++
			return nil
		}
		createdAt := now
		if old != nil {
			createdAt = old.CreatedAt()
		}
		status, cut := capStatus(status)
		if cut {
			c.trimmed++
		}
		t, err := model.NewAgentTask(agentID, name, uid, generation, store, status, capText(applyError), now, createdAt)
		if err != nil {
			c.skipped++
			return nil
		}
		if old == nil || !sameTask(old, t) {
			c.agents = true
		}
		byName[name] = t
		return tx.UpsertAgentTask(ctx, t)
	}
	for _, t := range r.GetTasks() {
		switch {
		case t.GetName() == "":
			c.skipped++
		case !t.GetDeleted():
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

// capStatus returns st as a task's stored status keeps it, and whether it cut
// anything: its error cut to model.ExecutionErrorMaxBytes, its first
// maxTaskConditions conditions, each condition's type and reason cut to
// maxConditionTextBytes and its message to model.ExecutionErrorMaxBytes, each
// text on a UTF-8 boundary. It also drops the fields podium does not know, of
// the status and of each condition, which a stored status would otherwise keep
// in memory and raft modes, past these bounds; dropping them is no cut. A
// status within the bounds and without such fields is st itself.
func capStatus(st *taskv1.TaskStatus) (*taskv1.TaskStatus, bool) {
	if st == nil || (withinBounds(st) && !carriesUnknown(st)) {
		return st, false
	}
	cut := !withinBounds(st)
	c := proto.Clone(st).(*taskv1.TaskStatus)
	c.ProtoReflect().SetUnknown(nil)
	if len(c.GetError()) > model.ExecutionErrorMaxBytes {
		text := capText(c.GetError())
		c.Error = &text
	}
	if len(c.Conditions) > maxTaskConditions {
		c.Conditions = c.Conditions[:maxTaskConditions]
	}
	for _, cond := range c.Conditions {
		if cond == nil {
			continue
		}
		cond.ProtoReflect().SetUnknown(nil)
		cond.Type = cutText(cond.GetType(), maxConditionTextBytes)
		cond.Reason = cutText(cond.GetReason(), maxConditionTextBytes)
		cond.Message = capText(cond.GetMessage())
	}
	return c, cut
}

// carriesUnknown reports whether st, or one of its conditions, carries fields
// podium does not know.
func carriesUnknown(st *taskv1.TaskStatus) bool {
	if len(st.ProtoReflect().GetUnknown()) > 0 {
		return true
	}
	for _, cond := range st.GetConditions() {
		if cond != nil && len(cond.ProtoReflect().GetUnknown()) > 0 {
			return true
		}
	}
	return false
}

// withinBounds reports whether st needs no cut of capStatus.
func withinBounds(st *taskv1.TaskStatus) bool {
	if len(st.GetError()) > model.ExecutionErrorMaxBytes || len(st.GetConditions()) > maxTaskConditions {
		return false
	}
	for _, cond := range st.GetConditions() {
		if len(cond.GetType()) > maxConditionTextBytes || len(cond.GetReason()) > maxConditionTextBytes || len(cond.GetMessage()) > model.ExecutionErrorMaxBytes {
			return false
		}
	}
	return true
}

// capText cuts an agent's error to model.ExecutionErrorMaxBytes, on a UTF-8
// boundary.
func capText(s string) string { return cutText(s, model.ExecutionErrorMaxBytes) }

// cutText cuts s to limit bytes at most, on a UTF-8 boundary: when the cut
// would split a rune, it falls before that rune, stepping back three bytes at
// most.
func cutText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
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
