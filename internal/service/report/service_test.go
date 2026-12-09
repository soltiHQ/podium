package report

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/service/history"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
)

const agentID = "agent-1"

// now is the time of every fixture's clock.
var now = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

// fixture is a store with its store meta and the row of agent-1, the report
// service over it, and the archive and the hub it writes to.
type fixture struct {
	store   *inmemory.Store
	meta    *model.StoreMeta
	history *history.Service
	hub     *event.Hub
	svc     *Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	store := inmemory.New()
	meta, err := storage.EnsureStoreMeta(ctx, store, now)
	if err != nil {
		t.Fatal(err)
	}
	a, err := model.NewAgent(agentID, "Agent One")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	hist, err := history.New(store, history.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub(zerolog.Nop())
	t.Cleanup(hub.Close)
	svc := New(store, hist, hub, zerolog.Nop())
	svc.now = func() time.Time { return now }
	return &fixture{store: store, meta: meta, history: hist, hub: hub, svc: svc}
}

// deployed stores the spec id, named "Spec <id>", and its rollout on agent-1
// at the spec generation generation, with the spec's manifest and the agent
// revision revision, as a deploy leaves them, and returns the rollout's task
// name.
func (f *fixture) deployed(t *testing.T, id string, generation int, revision uint64) string {
	t.Helper()
	ctx := context.Background()
	ts, err := model.NewSpec(id, "Spec "+id, "slot-"+id)
	if err != nil {
		t.Fatal(err)
	}
	ts.SetWorkload(model.Workload{APIVersion: "solti.io/v1", Kind: "Container", Body: map[string]any{"image": "busybox"}})
	if err := f.store.UpsertSpec(ctx, ts); err != nil {
		t.Fatal(err)
	}
	manifest, err := wire.SpecManifest(ts, f.meta.ID())
	if err != nil {
		t.Fatal(err)
	}
	r, err := model.NewRollout(id, agentID, generation)
	if err != nil {
		t.Fatal(err)
	}
	r.SetManifest(manifest)
	r.SetRevision(revision)
	if err := f.store.UpsertRollout(ctx, r); err != nil {
		t.Fatal(err)
	}
	return wire.TaskNameForSpec(id)
}

func (f *fixture) apply(t *testing.T, r *agentv1.ReportRequest) {
	t.Helper()
	if err := f.svc.Apply(context.Background(), agentID, r); err != nil {
		t.Fatalf("Apply: %v", err)
	}
}

func (f *fixture) rollout(t *testing.T, specID string) *model.Rollout {
	t.Helper()
	r, err := f.store.GetRollout(context.Background(), model.RolloutID(specID, agentID))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *fixture) tasks(t *testing.T) map[string]*model.AgentTask {
	t.Helper()
	list, err := f.store.ListAgentTasks(context.Background(), agentID)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]*model.AgentTask, len(list))
	for _, task := range list {
		out[task.Name()] = task
	}
	return out
}

func (f *fixture) agent(t *testing.T) *model.Agent {
	t.Helper()
	a, err := f.store.GetAgent(context.Background(), agentID)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// reconciled is the status of a task the agent's controller processed at
// generation, with its Reconciled condition at status.
func reconciled(generation uint64, status taskv1.ConditionStatus) *taskv1.TaskStatus {
	return &taskv1.TaskStatus{
		ObservedGeneration: generation,
		Phase:              taskv1.TaskPhase_TASK_PHASE_RUNNING,
		Attempt:            1,
		Conditions: []*taskv1.TaskCondition{{
			Type: "Reconciled", Status: status, ObservedGeneration: generation,
			Reason: "RunnerNotFound", Message: "no runner takes the workload",
		}},
	}
}

// finished is a finished run of the task name, uid-<name>, attempt attempt of
// generation 1, in phase.
func finished(name string, attempt uint32, phase taskv1.TaskPhase) *agentv1.RunReport {
	end, code := int64(2_000), int32(0)
	return &agentv1.RunReport{TaskName: name, TaskUid: "uid-" + name, Run: &taskv1.TaskRunInfo{
		Generation: 1, Attempt: attempt, Phase: phase, StartedAt: 1_000, FinishedAt: &end, ExitCode: &code,
		WorkloadApiVersion: "solti.io/v1", WorkloadKind: "Container",
	}}
}

// The rollout a task belongs to, by its name (wire.TaskNameForSpec), follows
// what the agent reports of the task once it applied the rollout's revision:
// Synced when its controller processed the task's generation and the
// Reconciled condition is not False, Failed with the reason when the agent
// refused the manifest or Reconciled is False, and Pending otherwise. Before
// the agent applied the rollout's revision, what it reports is of an earlier
// manifest, and the rollout stays Pending.
func TestRolloutStatusFollowsTheReport(t *testing.T) {
	for _, tc := range []struct {
		name    string
		applied uint64 // the rollout's revision is 7
		task    *agentv1.TaskReport
		status  enum.SyncStatus
		reason  string
	}{
		{"processed and reconciled", 7, &agentv1.TaskReport{Generation: 3, Status: reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)}, enum.SyncStatusSynced, ""},
		{"a later revision applied", 9, &agentv1.TaskReport{Generation: 3, Status: reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_UNKNOWN)}, enum.SyncStatusSynced, ""},
		{"the revision not applied yet", 6, &agentv1.TaskReport{Generation: 3, Status: reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)}, enum.SyncStatusPending, ""},
		{"the generation not processed yet", 7, &agentv1.TaskReport{Generation: 4, Status: reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)}, enum.SyncStatusPending, ""},
		{"no status yet", 7, &agentv1.TaskReport{Generation: 1}, enum.SyncStatusPending, ""},
		{"not reconciled", 7, &agentv1.TaskReport{Generation: 3, Status: reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_FALSE)}, enum.SyncStatusFailed, "RunnerNotFound: no runner takes the workload"},
		{"the manifest refused", 7, &agentv1.TaskReport{ApplyError: "the runner selector matches no runner"}, enum.SyncStatusFailed, "the runner selector matches no runner"},
		{"a refusal of an earlier manifest", 6, &agentv1.TaskReport{ApplyError: "the runner selector matches no runner"}, enum.SyncStatusPending, ""},
		{"the task deleted", 7, &agentv1.TaskReport{Deleted: true}, enum.SyncStatusPending, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			name := f.deployed(t, "spec-1", 2, 7)
			tc.task.Name, tc.task.Uid = name, "uid-1"
			f.apply(t, &agentv1.ReportRequest{AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: tc.applied, Tasks: []*agentv1.TaskReport{tc.task}})
			r := f.rollout(t, "spec-1")
			if r.Status() != tc.status || r.Error() != tc.reason {
				t.Fatalf("rollout %s %q, want %s %q", r.Status(), r.Error(), tc.status, tc.reason)
			}
			if tc.status == enum.SyncStatusSynced && r.ObservedGeneration() != 2 {
				t.Fatalf("synced rollout observed generation %d, want the spec's 2", r.ObservedGeneration())
			}
		})
	}
}

// A report of the agent's store records what it applied, the tasks it reports
// with their status and the store they belong to, and the finished runs into
// the archive: with the spec of the task's rollout, the agent's name and the
// time podium received them. A run of a task without a rollout is archived
// without a spec; a run that is not terminal is not. The agent views and the
// spec views are told; a rollout that turns Failed records a SyncFailed issue.
func TestApplyRecordsTasksRunsAndAppliedRevision(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	name := f.deployed(t, "spec-1", 2, 7)
	pulses := f.hub.Subscribe(t.Context())

	f.apply(t, &agentv1.ReportRequest{
		AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 7,
		Tasks: []*agentv1.TaskReport{{Name: name, Uid: "uid-" + name, Generation: 3, Status: reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)}},
		Runs: []*agentv1.RunReport{
			finished(name, 1, taskv1.TaskPhase_TASK_PHASE_SUCCEEDED),
			finished("unmanaged", 1, taskv1.TaskPhase_TASK_PHASE_FAILED),
			finished(name, 2, taskv1.TaskPhase_TASK_PHASE_RUNNING),
		},
	})

	a := f.agent(t)
	if a.AppliedRevision() != 7 || a.AppliedStoreID() != f.meta.ID() || !a.AppliedAt().Equal(now) {
		t.Fatalf("agent applied revision %d of %q at %v, want 7 of %q at %v", a.AppliedRevision(), a.AppliedStoreID(), a.AppliedAt(), f.meta.ID(), now)
	}
	task := f.tasks(t)[name]
	if task == nil || task.UID() != "uid-"+name || task.Generation() != 3 || task.StoreID() != f.meta.ID() || task.Orphan(f.meta.ID()) ||
		!proto.Equal(task.Status(), reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)) || !task.ReportedAt().Equal(now) {
		t.Fatalf("stored task %+v, want the reported one of this store", task)
	}
	if r := f.rollout(t, "spec-1"); r.Status() != enum.SyncStatusSynced {
		t.Fatalf("rollout %s, want synced", r.Status())
	}

	rows, err := storage.AllExecutions(ctx, f.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(rows, func(a, b *model.ExecutionRecord) int { return strings.Compare(a.TaskName(), b.TaskName()) })
	if len(rows) != 2 {
		t.Fatalf("archived %d runs, want the two terminal ones", len(rows))
	}
	own, other := rows[0], rows[1]
	if own.TaskName() != name || own.SpecID() != "spec-1" || own.SpecName() != "Spec spec-1" || own.AgentName() != "Agent One" ||
		own.Status() != "succeeded" || own.Attempt() != 1 || own.FinishedAtMs() != 2_000 || !own.CapturedAt().Equal(now) ||
		own.WorkloadKind() != "Container" || own.TaskUID() != "uid-"+name {
		t.Fatalf("archived run %+v, want the rollout's spec, the agent's name and the receipt time", own.Params())
	}
	if other.TaskName() != "unmanaged" || other.SpecID() != "" || other.Status() != "failed" {
		t.Fatalf("archived run %+v, want the run of the task without a rollout, without a spec", other.Params())
	}
	if got := pulsed(pulses); !got[event.RefreshAgents] || !got[event.RefreshSpecs] {
		t.Fatalf("pulses %v, want the agent and the spec views told", got)
	}

	// The agent refuses the manifest: the rollout turns Failed and records an issue.
	f.apply(t, &agentv1.ReportRequest{
		AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 7,
		Tasks: []*agentv1.TaskReport{{Name: name, ApplyError: "the runner selector matches no runner"}},
	})
	if r := f.rollout(t, "spec-1"); r.Status() != enum.SyncStatusFailed || r.Error() != "the runner selector matches no runner" {
		t.Fatalf("rollout %s %q, want failed with the agent's reason", r.Status(), r.Error())
	}
	issues := f.hub.RecentIssues(10)
	if len(issues) != 1 || issues[0].Kind != event.SyncFailed || issues[0].Payload.ID != "spec-1" || issues[0].Payload.Name != "Spec spec-1" ||
		issues[0].Payload.Detail != "the runner selector matches no runner" {
		t.Fatalf("issues %+v, want one SyncFailed of spec-1 with the reason", issues)
	}
}

// pulsed returns the kinds of the pulses waiting on ch.
func pulsed(ch <-chan string) map[string]bool {
	got := map[string]bool{}
	for {
		select {
		case kind := <-ch:
			got[kind] = true
		default:
			return got
		}
	}
}

// A report applied twice, as a follower sends a write again after a leader
// handover, leaves what it left once: the same tasks and rollout, the archive
// without a second row of a run, and one SyncFailed issue.
func TestApplyIsSafeToRepeat(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	name := f.deployed(t, "spec-1", 2, 7)
	report := &agentv1.ReportRequest{
		AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 7, Full: true,
		Tasks:   []*agentv1.TaskReport{{Name: name, ApplyError: "refused"}},
		Runs:    []*agentv1.RunReport{finished(name, 1, taskv1.TaskPhase_TASK_PHASE_FAILED)},
		Orphans: []*agentv1.OrphanTask{{Name: "orphan", Uid: "uid-o", StoreId: strings.Repeat("e", 32)}},
	}
	f.apply(t, report)
	tasks, first := f.tasks(t), f.rollout(t, "spec-1")
	f.apply(t, report)

	if again := f.tasks(t); len(again) != len(tasks) || again[name] == nil || again["orphan"] == nil {
		t.Fatalf("tasks after the repeat: %v, want %v", again, tasks)
	}
	if r := f.rollout(t, "spec-1"); r.Status() != first.Status() || r.Error() != first.Error() {
		t.Fatalf("rollout after the repeat %s %q, want %s %q", r.Status(), r.Error(), first.Status(), first.Error())
	}
	rows, err := storage.AllExecutions(ctx, f.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("archived %d rows after the repeat, want 1", len(rows))
	}
	if issues := f.hub.RecentIssues(10); len(issues) != 1 {
		t.Fatalf("%d issues after the repeat, want 1", len(issues))
	}
}

// A full report lists every task of the store on the agent and every orphan:
// a stored task it does not list left the agent, and the orphans it lists
// replace those stored. A full report without orphans ends the purge the
// desired state asked for. A report that is not full leaves the tasks it does
// not list, and the orphans.
func TestFullReportReplacesTasksAndOrphans(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	other := strings.Repeat("e", 32)
	for _, task := range []struct{ name, store string }{{"kept", f.meta.ID()}, {"left", f.meta.ID()}, {"old-orphan", other}} {
		row, err := model.NewAgentTask(agentID, task.name, "uid", 1, task.store, nil, "", now, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.UpsertAgentTask(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	a := f.agent(t)
	a.SetPurgeOrphans(true)
	if err := f.store.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	names := func() []string {
		var out []string
		for name := range f.tasks(t) {
			out = append(out, name)
		}
		slices.Sort(out)
		return out
	}

	f.apply(t, &agentv1.ReportRequest{AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 1, Tasks: []*agentv1.TaskReport{{Name: "new", Uid: "u"}}})
	if got := names(); !slices.Equal(got, []string{"kept", "left", "new", "old-orphan"}) {
		t.Fatalf("tasks after a report that is not full: %v", got)
	}

	f.apply(t, &agentv1.ReportRequest{
		AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 1, Full: true,
		Tasks:   []*agentv1.TaskReport{{Name: "kept", Uid: "u"}, {Name: "new", Uid: "u"}},
		Orphans: []*agentv1.OrphanTask{{Name: "orphan", Uid: "uid-o", StoreId: other}},
	})
	if got := names(); !slices.Equal(got, []string{"kept", "new", "orphan"}) {
		t.Fatalf("tasks after a full report: %v, want kept, new and the reported orphan", got)
	}
	if orphan := f.tasks(t)["orphan"]; !orphan.Orphan(f.meta.ID()) || orphan.StoreID() != other {
		t.Fatalf("the reported orphan is stored as %+v", orphan)
	}
	if !f.agent(t).PurgeOrphans() {
		t.Fatal("a full report with orphans ended the purge")
	}

	f.apply(t, &agentv1.ReportRequest{AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 1, Full: true, Tasks: []*agentv1.TaskReport{{Name: "kept", Uid: "u"}}})
	if got := names(); !slices.Equal(got, []string{"kept"}) {
		t.Fatalf("tasks after a full report without orphans: %v", got)
	}
	if f.agent(t).PurgeOrphans() {
		t.Fatal("a full report without orphans left the purge asked for")
	}
}

// A report of the agent's store whose applied revision is below the one podium
// holds is older than the agent's last, as one a follower sends again after a
// leader handover, which lands after the agent's next report: it is left out
// whole. The applied revision does not go down, the tasks it reports and the
// stored ones its full list leaves out stay as they are, the rollout keeps its
// status, and neither its runs nor the end of the purge are taken in. A report
// at the revision podium holds is taken in.
func TestApplyIgnoresAnOlderReportOfTheStore(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	name := f.deployed(t, "spec-1", 2, 7)
	a := f.agent(t)
	a.SetPurgeOrphans(true)
	if err := f.store.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	current := &agentv1.TaskReport{Name: name, Uid: "uid-new", Generation: 3, Status: reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)}
	f.apply(t, &agentv1.ReportRequest{
		AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 8, Tasks: []*agentv1.TaskReport{current},
	})
	pulses := f.hub.Subscribe(t.Context())

	f.apply(t, &agentv1.ReportRequest{
		AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 7, Full: true,
		Tasks: []*agentv1.TaskReport{{Name: "older", Uid: "uid-older", Generation: 1}, {Name: name, ApplyError: "refused at revision 7"}},
		Runs:  []*agentv1.RunReport{finished(name, 1, taskv1.TaskPhase_TASK_PHASE_FAILED)},
	})

	if a := f.agent(t); a.AppliedRevision() != 8 || a.AppliedStoreID() != f.meta.ID() || !a.PurgeOrphans() {
		t.Fatalf("agent applied %d of %q, purge %v; want 8 of the store, the purge still asked for", a.AppliedRevision(), a.AppliedStoreID(), a.PurgeOrphans())
	}
	tasks := f.tasks(t)
	if len(tasks) != 1 || tasks[name] == nil || tasks[name].UID() != "uid-new" || tasks[name].ApplyError() != "" {
		t.Fatalf("tasks after the older report: %v, want the one the agent's last report gave", tasks)
	}
	if r := f.rollout(t, "spec-1"); r.Status() != enum.SyncStatusSynced {
		t.Fatalf("rollout %s %q after the older report, want it left synced", r.Status(), r.Error())
	}
	if rows, err := storage.AllExecutions(ctx, f.store, nil); err != nil || len(rows) != 0 {
		t.Fatalf("the older report archived %d runs: %v", len(rows), err)
	}
	if got := pulsed(pulses); len(got) != 0 {
		t.Fatalf("pulses %v after the older report, want none", got)
	}

	f.apply(t, &agentv1.ReportRequest{
		AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 8, Tasks: []*agentv1.TaskReport{{Name: "next", Uid: "uid-next", Generation: 1}},
	})
	if tasks := f.tasks(t); tasks["next"] == nil {
		t.Fatalf("tasks after a report at the revision podium holds: %v, want next among them", tasks)
	}
}

// A report of another store, which the agent applied before this store's
// desired state reached it, records what the agent applied and nothing else:
// no task, no rollout status and no run.
func TestApplyOfAnotherStoreIgnoresItsContent(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	name := f.deployed(t, "spec-1", 2, 7)
	other := strings.Repeat("e", 32)
	f.apply(t, &agentv1.ReportRequest{
		AgentId: agentID, StoreId: other, AppliedRevision: 40, Full: true,
		Tasks:   []*agentv1.TaskReport{{Name: name, Uid: "u", Generation: 3, Status: reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)}},
		Runs:    []*agentv1.RunReport{finished(name, 1, taskv1.TaskPhase_TASK_PHASE_SUCCEEDED)},
		Orphans: []*agentv1.OrphanTask{{Name: "orphan", Uid: "o", StoreId: f.meta.ID()}},
	})
	if a := f.agent(t); a.AppliedStoreID() != other || a.AppliedRevision() != 40 {
		t.Fatalf("agent applied %d of %q, want 40 of the other store", a.AppliedRevision(), a.AppliedStoreID())
	}
	if tasks := f.tasks(t); len(tasks) != 0 {
		t.Fatalf("a report of another store stored tasks %v", tasks)
	}
	if r := f.rollout(t, "spec-1"); r.Status() != enum.SyncStatusPending {
		t.Fatalf("rollout %s, want it left pending", r.Status())
	}
	if rows, err := storage.AllExecutions(ctx, f.store, nil); err != nil || len(rows) != 0 {
		t.Fatalf("a report of another store archived %d runs: %v", len(rows), err)
	}
}

// What the agent reports is bounded before it is stored: the error of a
// task's status and the refusal of a manifest keep 32 KiB at most
// (model.ExecutionErrorMaxBytes), cut on a UTF-8 boundary, as the archive keeps
// a run's error; the reason a rollout and its issue keep is cut to
// model.MaxAgentTextBytes, as for every agent text kept as an error.
func TestApplyCapsTheAgentsText(t *testing.T) {
	f := newFixture(t)
	name := f.deployed(t, "spec-1", 2, 7)
	long := strings.Repeat("é", model.ExecutionErrorMaxBytes) // two bytes a rune
	status := reconciled(1, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)
	status.Error = &long
	f.apply(t, &agentv1.ReportRequest{AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 7, Tasks: []*agentv1.TaskReport{
		{Name: "running", Uid: "u", Generation: 1, Status: status},
		{Name: name, ApplyError: long},
	}})
	tasks := f.tasks(t)
	for _, got := range []string{tasks["running"].Status().GetError(), tasks[name].ApplyError()} {
		if len(got) > model.ExecutionErrorMaxBytes || len(got) < model.ExecutionErrorMaxBytes-1 || !utf8.ValidString(got) {
			t.Fatalf("stored agent text of %d bytes (valid UTF-8: %v), want the first 32 KiB cut on a rune", len(got), utf8.ValidString(got))
		}
	}
	if reason := f.rollout(t, "spec-1").Error(); reason != model.CapAgentText(long) {
		t.Fatalf("the rollout keeps %d bytes of the refusal, want CapAgentText's %d", len(reason), len(model.CapAgentText(long)))
	}
}

// A store restored from a backup holds older revisions than those it issued
// before: a report of the store with an applied revision above the one the
// store holds for the agent moves the store's revision past it and gives the
// agent the next one, in the report's transaction, logged at WARN with the
// word of a restore, so that the agent's next poll gets the store's desired
// state. The rest of the report is taken in as usual.
func TestApplyAfterARestoreAdvancesPastTheAppliedRevision(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	logs := f.logged()
	name := f.deployed(t, "spec-1", 2, 3)
	for range 3 {
		if err := storage.BumpAgentRevision(ctx, f.store, agentID); err != nil {
			t.Fatal(err)
		}
	}
	// The restored store is at revision 3, the agent's row too; the agent
	// applied 9 before the restore.
	f.apply(t, &agentv1.ReportRequest{
		AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 9,
		Tasks: []*agentv1.TaskReport{{Name: name, Uid: "u", Generation: 3, Status: reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)}},
	})
	meta, err := f.store.GetStoreMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a := f.agent(t)
	if meta.Revision() != 10 || a.Revision() != 10 || a.AppliedRevision() != 9 {
		t.Fatalf("store at revision %d, agent at %d having applied %d; want 10, 10 and 9", meta.Revision(), a.Revision(), a.AppliedRevision())
	}
	if f.tasks(t)[name] == nil {
		t.Fatal("the report's task was not stored")
	}
	if !strings.Contains(logs.String(), `"level":"warn"`) || !strings.Contains(logs.String(), "restored from a backup") {
		t.Fatalf("logs %q, want a WARN that names a restore", logs.String())
	}

	logs.Reset()
	f.apply(t, &agentv1.ReportRequest{AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 10})
	f.apply(t, &agentv1.ReportRequest{AgentId: agentID, StoreId: strings.Repeat("e", 32), AppliedRevision: 50})
	if meta, err := f.store.GetStoreMeta(ctx); err != nil || meta.Revision() != 10 || f.agent(t).Revision() != 10 {
		t.Fatalf("store at revision %d, agent at %d after reports that move nothing: %v; want both at 10", meta.Revision(), f.agent(t).Revision(), err)
	}
	if strings.Contains(logs.String(), "restored from a backup") {
		t.Fatalf("logs %q after reports that move nothing, want no word of a restore", logs.String())
	}
}

// logged makes the fixture's service log into a buffer, which it returns.
func (f *fixture) logged() *bytes.Buffer {
	var buf bytes.Buffer
	f.svc = New(f.store, f.history, f.hub, zerolog.New(&buf))
	f.svc.now = func() time.Time { return now }
	return &buf
}

// storedTasks stores n tasks of agent-1 named task-0000 and on, of the store.
func (f *fixture) storedTasks(t *testing.T, n int) {
	t.Helper()
	for i := range n {
		row, err := model.NewAgentTask(agentID, fmt.Sprintf("task-%04d", i), "uid", 1, f.meta.ID(), nil, "", now, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.UpsertAgentTask(context.Background(), row); err != nil {
			t.Fatal(err)
		}
	}
}

// An agent keeps MaxAgentTasks tasks at most, its orphans among them: a task it
// reports beyond them is left out, and logged at WARN, while a task it holds
// already is still replaced. What a report removes, a task reported deleted or
// one its full list leaves out, makes room first, and a full report keeps its
// tasks before its orphans.
func TestApplyCapsTheTasksOfAnAgent(t *testing.T) {
	f := newFixture(t)
	logs := f.logged()
	f.storedTasks(t, MaxAgentTasks-1)

	f.apply(t, &agentv1.ReportRequest{AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 1, Tasks: []*agentv1.TaskReport{
		{Name: "new-1", Uid: "u"}, {Name: "new-2", Uid: "u"}, {Name: "task-0000", Uid: "uid-replaced"},
	}})
	tasks := f.tasks(t)
	if len(tasks) != MaxAgentTasks || tasks["new-1"] == nil || tasks["new-2"] != nil || tasks["task-0000"].UID() != "uid-replaced" {
		t.Fatalf("%d tasks, new-1 %v, new-2 %v, task-0000 %v; want %d, new-1 kept, new-2 left out, task-0000 replaced",
			len(tasks), tasks["new-1"] != nil, tasks["new-2"] != nil, tasks["task-0000"], MaxAgentTasks)
	}
	if !strings.Contains(logs.String(), `"level":"warn"`) || !strings.Contains(logs.String(), `"over_cap":1`) {
		t.Fatalf("logs %q, want a WARN that one task was left out", logs.String())
	}

	// At the cap, a deletion listed after the new task makes room for it.
	f.apply(t, &agentv1.ReportRequest{AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 1, Tasks: []*agentv1.TaskReport{
		{Name: "new-3", Uid: "u"}, {Name: "task-0001", Deleted: true},
	}})
	if tasks := f.tasks(t); len(tasks) != MaxAgentTasks || tasks["new-3"] == nil || tasks["task-0001"] != nil {
		t.Fatalf("%d tasks, new-3 %v, task-0001 %v; want %d, new-3 in place of task-0001", len(tasks), tasks["new-3"] != nil, tasks["task-0001"] != nil, MaxAgentTasks)
	}

	// A full report over the cap: what it leaves out goes first, then its tasks
	// fill the cap before its orphans.
	full := &agentv1.ReportRequest{AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 1, Full: true}
	for i := range MaxAgentTasks - 1 {
		full.Tasks = append(full.Tasks, &agentv1.TaskReport{Name: fmt.Sprintf("full-%04d", i), Uid: "u"})
	}
	full.Orphans = []*agentv1.OrphanTask{{Name: "orphan-1", Uid: "o", StoreId: strings.Repeat("e", 32)}, {Name: "orphan-2", Uid: "o", StoreId: strings.Repeat("e", 32)}}
	f.apply(t, full)
	tasks = f.tasks(t)
	if len(tasks) != MaxAgentTasks || tasks["full-0000"] == nil || tasks["orphan-1"] == nil || tasks["orphan-2"] != nil || tasks["new-1"] != nil {
		t.Fatalf("%d tasks after the full report, orphan-1 %v, orphan-2 %v; want %d, its tasks and its first orphan", len(tasks), tasks["orphan-1"] != nil, tasks["orphan-2"] != nil, MaxAgentTasks)
	}
}

// What a task's stored status keeps is bounded, well above what an agent of
// the SDK sends: its first 16 conditions (maxTaskConditions), each condition's
// type and reason cut to 1 KiB and its message to 32 KiB, as the task's error,
// each on a UTF-8 boundary, and the cut logged at WARN. A task whose name, UID
// or store ID runs over 1 KiB is left out. The rollout's status follows the
// report as it was sent.
func TestApplyCapsTheStatusOfATask(t *testing.T) {
	f := newFixture(t)
	logs := f.logged()
	name := f.deployed(t, "spec-1", 2, 7)
	long := func(n int) string { return strings.Repeat("é", n/2+1) } // two bytes a rune, over n bytes
	status := reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)
	status.Conditions[0].Type, status.Conditions[0].Reason, status.Conditions[0].Message = long(1<<10), long(1<<10), long(model.ExecutionErrorMaxBytes)
	for i := range 20 {
		status.Conditions = append(status.Conditions, &taskv1.TaskCondition{Type: fmt.Sprintf("Extra%02d", i), Status: taskv1.ConditionStatus_CONDITION_STATUS_TRUE})
	}
	within := reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)

	f.apply(t, &agentv1.ReportRequest{AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 7, Tasks: []*agentv1.TaskReport{
		{Name: name, Uid: "u", Generation: 3, Status: status},
		{Name: "within", Uid: "u", Generation: 3, Status: within},
		{Name: long(1 << 10), Uid: "u"},
		{Name: "long-uid", Uid: long(1 << 10)},
	}})

	tasks := f.tasks(t)
	if len(tasks) != 2 || tasks["long-uid"] != nil {
		t.Fatalf("stored %d tasks, want the two whose name and UID are within 1 KiB", len(tasks))
	}
	got := tasks[name].Status().GetConditions()
	if len(got) != 16 {
		t.Fatalf("stored %d conditions, want 16", len(got))
	}
	for field, text := range map[string]struct {
		got   string
		limit int
	}{"type": {got[0].GetType(), 1 << 10}, "reason": {got[0].GetReason(), 1 << 10}, "message": {got[0].GetMessage(), model.ExecutionErrorMaxBytes}} {
		if len(text.got) > text.limit || len(text.got) < text.limit-1 || !utf8.ValidString(text.got) {
			t.Errorf("stored condition %s of %d bytes (valid UTF-8: %v), want it cut to %d on a rune", field, len(text.got), utf8.ValidString(text.got), text.limit)
		}
	}
	if !proto.Equal(tasks["within"].Status(), within) {
		t.Fatalf("a status within the bounds is stored as %v, want it as it was sent", tasks["within"].Status())
	}
	if r := f.rollout(t, "spec-1"); r.Status() != enum.SyncStatusSynced {
		t.Fatalf("rollout %s, want synced, as the report says", r.Status())
	}
	for _, want := range []string{`"skipped":2`, `"trimmed":1`} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("logs %q, want %s", logs.String(), want)
		}
	}
}

// The fields of a status that podium does not know, as an agent of a newer
// schema sends them or one that would store past the bounds, are not stored:
// neither those of the status nor those of a condition, of a task or of an
// orphan. A status keeps its known fields, and the bounds of what is stored
// hold whatever the message carries. Dropping them alone is no cut: no WARN.
func TestApplyDropsUnknownFieldsOfStatuses(t *testing.T) {
	f := newFixture(t)
	logs := f.logged()
	name := f.deployed(t, "spec-1", 2, 7)
	unknown := protowire.AppendBytes(protowire.AppendTag(nil, 99, protowire.BytesType), make([]byte, 1<<20))
	padded := func() *taskv1.TaskStatus {
		st := reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE)
		st.ProtoReflect().SetUnknown(unknown)
		st.Conditions[0].ProtoReflect().SetUnknown(unknown)
		return st
	}

	f.apply(t, &agentv1.ReportRequest{
		AgentId: agentID, StoreId: f.meta.ID(), AppliedRevision: 7, Full: true,
		Tasks:   []*agentv1.TaskReport{{Name: name, Uid: "u", Generation: 3, Status: padded()}},
		Orphans: []*agentv1.OrphanTask{{Name: "orphan", Uid: "o", StoreId: strings.Repeat("e", 32), Status: padded()}},
	})

	tasks := f.tasks(t)
	for _, task := range []string{name, "orphan"} {
		if tasks[task] == nil {
			t.Fatalf("the report stored no task %s", task)
		}
		st := tasks[task].Status()
		if n, m := len(st.ProtoReflect().GetUnknown()), len(st.GetConditions()[0].ProtoReflect().GetUnknown()); n != 0 || m != 0 {
			t.Errorf("the stored status of %s keeps %d bytes of unknown fields, and its condition %d; want none", task, n, m)
		}
		if want := reconciled(3, taskv1.ConditionStatus_CONDITION_STATUS_TRUE); !proto.Equal(st, want) {
			t.Errorf("the stored status of %s, %d bytes encoded, is not its known fields, %d bytes", task, proto.Size(st), proto.Size(want))
		}
	}
	if strings.Contains(logs.String(), `"trimmed"`) {
		t.Errorf("logs %q: dropping unknown fields logged a cut", logs.String())
	}
}

// A report of an agent without a row is refused with ErrUnknownAgent, which is
// a storage.ErrNotFound: the agent registers with a Poll before it reports. A
// store without its store meta refuses it with storage.ErrNoStoreMeta. Neither
// writes anything.
func TestApplyRefusals(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	report := &agentv1.ReportRequest{AgentId: "unknown", StoreId: f.meta.ID(), AppliedRevision: 1, Tasks: []*agentv1.TaskReport{{Name: "t", Uid: "u"}}}
	if err := f.svc.Apply(ctx, "unknown", report); !errors.Is(err, ErrUnknownAgent) || !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Apply of an unknown agent: %v, want ErrUnknownAgent", err)
	}
	if tasks, _ := f.store.ListAgentTasks(ctx, "unknown"); len(tasks) != 0 {
		t.Fatalf("the refused report stored tasks %v", tasks)
	}

	bare := inmemory.New()
	a, err := model.NewAgent(agentID, agentID)
	if err != nil {
		t.Fatal(err)
	}
	if err := bare.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	hist, err := history.New(bare, history.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	svc := New(bare, hist, f.hub, zerolog.Nop())
	if err := svc.Apply(ctx, agentID, &agentv1.ReportRequest{AgentId: agentID, AppliedRevision: 1}); !errors.Is(err, storage.ErrNoStoreMeta) {
		t.Fatalf("Apply without a store meta: %v, want ErrNoStoreMeta", err)
	}
}

// KnownTasks names the tasks of an agent that podium knows: those of its
// rollouts, and those it reported, orphans included. An agent without a row
// has none: ErrUnknownAgent, as for a report.
func TestKnownTasks(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	deployed := f.deployed(t, "spec-1", 1, 1)
	row, err := model.NewAgentTask(agentID, "reported", "uid", 1, strings.Repeat("e", 32), nil, "", now, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertAgentTask(ctx, row); err != nil {
		t.Fatal(err)
	}
	known, err := f.svc.KnownTasks(ctx, agentID)
	if err != nil {
		t.Fatal(err)
	}
	if len(known) != 2 || !known[deployed] || !known["reported"] {
		t.Fatalf("known tasks %v, want the deployed and the reported one", known)
	}
	if known, err := f.svc.KnownTasks(ctx, "unknown"); !errors.Is(err, ErrUnknownAgent) || known != nil {
		t.Fatalf("KnownTasks of an agent without a row: %v, %v; want ErrUnknownAgent", known, err)
	}
}
