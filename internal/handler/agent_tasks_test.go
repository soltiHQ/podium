package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	restv1 "github.com/soltiHQ/control-plane/api/rest/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/auth/identity"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// otherStore is the ID of another podium store, whose label the orphans of
// the tests carry.
const otherStore = "0123456789abcdef0123456789abcdef"

// withStoreMeta gives the fixture's store its store meta, as its leader does,
// and returns the store's ID.
func (f *apiFixture) withStoreMeta(t *testing.T) string {
	t.Helper()
	meta, err := storage.EnsureStoreMeta(context.Background(), f.store, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return meta.ID()
}

// putAgent stores the agent id, active, as its poll leaves it.
func (f *apiFixture) putAgent(t *testing.T, id string) {
	t.Helper()
	a, err := model.NewAgent(id, id)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.UpsertAgent(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

// deployTo stores the rollout of the spec specID on the agent agentID, pending
// with a manifest of the slot slot, as a deploy leaves it, and returns the
// name of its task.
func (f *apiFixture) deployTo(t *testing.T, agentID, specID, slot string) string {
	t.Helper()
	ro, err := model.NewRollout(specID, agentID, 1)
	if err != nil {
		t.Fatal(err)
	}
	name := wire.TaskNameForSpec(specID)
	ro.SetManifest(&taskv1.TaskManifest{ApiVersion: "solti.io/v1", Kind: "Task", Metadata: &taskv1.TaskManifestMeta{Name: name}, Spec: &taskv1.TaskSpec{Slot: slot}})
	if err = f.store.UpsertRollout(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
	return name
}

// reportTask stores the task name, uid uid, of the store storeID, as the agent
// agentID reported it in phase.
func (f *apiFixture) reportTask(t *testing.T, agentID, name, uid, storeID string, phase taskv1.TaskPhase) {
	t.Helper()
	now := time.Now()
	task, err := model.NewAgentTask(agentID, name, uid, 1, storeID, &taskv1.TaskStatus{ObservedGeneration: 1, Phase: phase, Attempt: 1}, "", now, now)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.UpsertAgentTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
}

// cancelEpoch returns the cancel epoch of the rollout of the spec specID on the
// agent agentID.
func (f *apiFixture) cancelEpoch(t *testing.T, specID, agentID string) uint64 {
	t.Helper()
	ro, err := f.store.GetRollout(context.Background(), model.RolloutID(specID, agentID))
	if err != nil {
		t.Fatal(err)
	}
	return ro.CancelEpoch()
}

// changeRollout applies change to the rollout of the spec specID on the agent
// agentID and stores it.
func (f *apiFixture) changeRollout(t *testing.T, specID, agentID string, change func(*model.Rollout)) {
	t.Helper()
	ro, err := f.store.GetRollout(context.Background(), model.RolloutID(specID, agentID))
	if err != nil {
		t.Fatal(err)
	}
	change(ro)
	if err = f.store.UpsertRollout(context.Background(), ro); err != nil {
		t.Fatal(err)
	}
}

// storedAgent returns the row of the agent id.
func (f *apiFixture) storedAgent(t *testing.T, id string) *model.Agent {
	t.Helper()
	a, err := f.store.GetAgent(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// getJSON sends GET target as actor, wants 200 and decodes the answer.
func getJSON[T any](t *testing.T, f *apiFixture, target string, actor *identity.Identity) T {
	t.Helper()
	w := f.do(http.MethodGet, target, "", actor)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", target, w.Code, w.Body.String())
	}
	var out T
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func taskNames(tasks []restv1.AgentTask) []string {
	names := make([]string, 0, len(tasks))
	for _, task := range tasks {
		names = append(names, task.ID)
	}
	return names
}

// The task list of an agent is what it reported of this store's tasks, by
// name, a page at a time. A task of a rollout of the agent takes its slot from
// the manifest the rollout deployed and carries the rollout. The orphans, tasks
// of another store, are left out of the list, and the page shows them apart;
// the tasks of other agents are not there. The exact slot and phase filter the
// list.
func TestAgentTasksListFromStore(t *testing.T) {
	f := newAPIFixture(t)
	storeID := f.withStoreMeta(t)
	f.putAgent(t, "agent-1")
	f.putAgent(t, "agent-2")
	managed := f.deployTo(t, "agent-1", "spec-1", "lane-1")
	f.reportTask(t, "agent-1", managed, "uid-1", storeID, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	f.reportTask(t, "agent-1", "local", "uid-2", storeID, taskv1.TaskPhase_TASK_PHASE_SUCCEEDED)
	f.reportTask(t, "agent-1", "orphan", "uid-3", otherStore, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	f.reportTask(t, "agent-2", "elsewhere", "uid-4", storeID, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	viewer := &identity.Identity{UserID: "viewer", Permissions: []enum.Permission{enum.AgentsGet}}
	const target = "/api/v1/agents/agent-1/tasks"

	all := getJSON[restv1.AgentTaskList](t, f, target, viewer)
	if got, want := taskNames(all.Tasks), []string{"local", managed}; !slices.Equal(got, want) || all.Total != 2 || all.NextCursor != "" {
		t.Fatalf("tasks %v, total %d, next %q; want %v, total 2, no next page", got, all.Total, all.NextCursor, want)
	}
	if local := all.Tasks[0]; local.UID != "uid-2" || local.Status != "succeeded" || local.Slot != "" || local.Rollout != nil {
		t.Errorf("task without a rollout: %+v, want uid-2, succeeded, no slot, no rollout", local)
	}
	if m := all.Tasks[1]; m.UID != "uid-1" || m.Status != "running" || m.Slot != "lane-1" || m.Rollout == nil || m.Rollout.Status != "pending" {
		t.Errorf("managed task: %+v, want uid-1, running, slot lane-1 and its pending rollout", m)
	}

	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"?slot=lane-1", []string{managed}},
		{"?status=succeeded", []string{"local"}},
		{"?slot=lane-1&status=succeeded", []string{}},
	} {
		got := getJSON[restv1.AgentTaskList](t, f, target+tc.query, viewer)
		if names := taskNames(got.Tasks); !slices.Equal(names, tc.want) || got.Total != len(tc.want) {
			t.Errorf("%s: tasks %v, total %d; want %v", tc.query, names, got.Total, tc.want)
		}
	}

	first := getJSON[restv1.AgentTaskList](t, f, target+"?limit=1", viewer)
	if got := taskNames(first.Tasks); !slices.Equal(got, []string{"local"}) || first.Total != 2 || first.NextCursor != "local" {
		t.Fatalf("first page: tasks %v, total %d, next %q; want [local], total 2, next local", got, first.Total, first.NextCursor)
	}
	second := getJSON[restv1.AgentTaskList](t, f, target+"?limit=1&cursor="+first.NextCursor, viewer)
	if got := taskNames(second.Tasks); !slices.Equal(got, []string{managed}) || second.NextCursor != "" {
		t.Fatalf("second page: tasks %v, next %q; want [%s] and no next page", got, second.NextCursor, managed)
	}

	if w := f.do(http.MethodGet, target, "", viewer); strings.Contains(w.Body.String(), "uid-3") || strings.Contains(w.Body.String(), "uid-4") {
		t.Errorf("the list holds an orphan or another agent's task: %s", w.Body.String())
	}
	page := f.render(t, target, viewer)
	for _, want := range []string{"lane-1", managed, "Orphaned tasks", "orphan", "uid-3"} {
		if !strings.Contains(page, want) {
			t.Errorf("the task panel lacks %q", want)
		}
	}
	if strings.Contains(page, "elsewhere") {
		t.Error("the task panel shows a task of another agent")
	}

	if w := f.do(http.MethodGet, "/api/v1/agents/nobody/tasks", "", viewer); w.Code != http.StatusNotFound {
		t.Errorf("tasks of an unknown agent: %d %s, want 404", w.Code, w.Body.String())
	}
}

// The page lists apart the rollouts of the agent whose task it has not
// reported: a deploy the agent did not apply shows the task's name and slot and
// the rollout's status, with the hint once it has been pending for more than 2
// min while the agent is active, and a failed one shows its error. The list
// itself holds the reported tasks only.
func TestAgentTasksListShowsRolloutsTheAgentHasNotReported(t *testing.T) {
	f := newAPIFixture(t)
	storeID := f.withStoreMeta(t)
	f.putAgent(t, "agent-1")
	reported := f.deployTo(t, "agent-1", "spec-1", "lane-1")
	f.reportTask(t, "agent-1", reported, "uid-1", storeID, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	pending := f.deployTo(t, "agent-1", "spec-2", "lane-2")
	f.changeRollout(t, "spec-2", "agent-1", func(ro *model.Rollout) { ro.SetUpdatedAt(time.Now().Add(-3 * time.Minute)) })
	failed := f.deployTo(t, "agent-1", "spec-3", "lane-3")
	f.changeRollout(t, "spec-3", "agent-1", func(ro *model.Rollout) { ro.MarkFailed("RunnerNotFound: no runner") })
	viewer := &identity.Identity{UserID: "viewer", Permissions: []enum.Permission{enum.AgentsGet}}
	const target = "/api/v1/agents/agent-1/tasks"
	const hint = "Pending for more than 2 min"

	if got := taskNames(getJSON[restv1.AgentTaskList](t, f, target, viewer).Tasks); !slices.Equal(got, []string{reported}) {
		t.Fatalf("tasks %v, want the reported %s alone", got, reported)
	}

	page := f.render(t, target, viewer)
	at := strings.Index(page, `aria-label="Deployed tasks not reported"`)
	if at < 0 {
		t.Fatalf("no block of the rollouts the agent has not reported in %s", page)
	}
	block := page[at:]
	for _, want := range []string{pending, "lane-2", "Rollout pending", hint, failed, "lane-3", "Rollout failed", "RunnerNotFound: no runner"} {
		if !strings.Contains(block, want) {
			t.Errorf("the block lacks %q", want)
		}
	}
	if strings.Contains(block, reported) {
		t.Error("the block lists a task the agent reported")
	}

	a := f.storedAgent(t, "agent-1")
	a.SetStatus(enum.AgentStatusInactive)
	if err := f.store.UpsertAgent(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if page := f.render(t, target, viewer); !strings.Contains(page, pending) || strings.Contains(page, hint) {
		t.Error("with the agent inactive the block lost the rollout or still shows the hint")
	}
}

// A rollout without a manifest is in no desired state: the upgrade to agent
// pull leaves one whose spec was edited since its last deploy, or whose
// manifest it cannot build, failed with why. The page lists such a failed
// rollout with those the agent has not reported, by its task's name, with its
// status and its error, and a task the agent reports under that name carries
// it. A rollout without a manifest that did not fail is not listed.
func TestAgentTasksListShowsFailedRolloutsWithoutAManifest(t *testing.T) {
	f := newAPIFixture(t)
	storeID := f.withStoreMeta(t)
	f.putAgent(t, "agent-1")
	rollout := func(specID string, failure string) string {
		t.Helper()
		ro, err := model.NewRollout(specID, "agent-1", 2)
		if err != nil {
			t.Fatal(err)
		}
		if failure != "" {
			ro.MarkFailed(failure)
		}
		if err := f.store.UpsertRollout(context.Background(), ro); err != nil {
			t.Fatal(err)
		}
		return wire.TaskNameForSpec(specID)
	}
	const edited = "deployed before the agent pull upgrade with undeployed edits; deploy the spec to resume"
	const unbuildable = "deployed before the agent pull upgrade, and its spec's manifest cannot be built: no runner"
	failed := rollout("spec-edited", edited)
	reported := rollout("spec-unbuildable", unbuildable)
	f.reportTask(t, "agent-1", reported, "uid-1", storeID, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	quiet := rollout("spec-quiet", "")
	viewer := &identity.Identity{UserID: "viewer", Permissions: []enum.Permission{enum.AgentsGet}}
	const target = "/api/v1/agents/agent-1/tasks"

	list := getJSON[restv1.AgentTaskList](t, f, target, viewer)
	if got := taskNames(list.Tasks); !slices.Equal(got, []string{reported}) {
		t.Fatalf("tasks %v, want the reported %s alone", got, reported)
	}
	if ro := list.Tasks[0].Rollout; ro == nil || ro.Status != "failed" || ro.Error != unbuildable {
		t.Errorf("the reported task's rollout: %+v, want the failed one with its error", ro)
	}

	page := f.render(t, target, viewer)
	at := strings.Index(page, `aria-label="Deployed tasks not reported"`)
	if at < 0 {
		t.Fatalf("no block of the rollouts the agent has not reported in %s", page)
	}
	block := page[at:]
	if end := strings.Index(block, "</section>"); end >= 0 {
		block = block[:end]
	}
	for _, want := range []string{failed, "Rollout failed", edited} {
		if !strings.Contains(block, want) {
			t.Errorf("the block lacks %q", want)
		}
	}
	for _, unwanted := range []string{quiet, reported} {
		if strings.Contains(block, unwanted) {
			t.Errorf("the block lists %s", unwanted)
		}
	}
}

// The detail of a task is the task as the agent reported it, with its rollout,
// and the runs the archive holds of the agent, the task's name and its UID: not
// those of an earlier incarnation, of another task or of another agent.
func TestAgentTaskDetailRunsFromHistory(t *testing.T) {
	f := newAPIFixture(t)
	storeID := f.withStoreMeta(t)
	f.putAgent(t, "agent-1")
	name := f.deployTo(t, "agent-1", "spec-1", "lane-1")
	f.reportTask(t, "agent-1", name, "uid-2", storeID, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	archive := func(agentID, task, uid string, attempt uint32, status string) {
		t.Helper()
		rec, err := model.NewExecutionRecord(model.ExecutionRecordParams{
			AgentID: agentID, TaskName: task, TaskUID: uid, Generation: 1, Attempt: attempt, Status: status,
			StartedAtMs: 1_000, FinishedAtMs: 2_000, CapturedAt: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = f.store.UpsertExecution(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}
	archive("agent-1", name, "uid-2", 1, "failed")
	archive("agent-1", name, "uid-2", 2, "succeeded")
	archive("agent-1", name, "uid-1", 3, "succeeded")
	archive("agent-1", "other", "uid-2", 4, "succeeded")
	archive("agent-2", name, "uid-2", 5, "succeeded")
	viewer := &identity.Identity{UserID: "viewer", Permissions: []enum.Permission{enum.AgentsGet}}

	detail := getJSON[restv1.AgentTaskDetail](t, f, "/api/v1/agents/agent-1/tasks/"+name, viewer)
	if task := detail.Task; task.ID != name || task.UID != "uid-2" || task.Slot != "lane-1" || task.Status != "running" || task.Rollout == nil {
		t.Fatalf("task %+v, want %s, uid-2, slot lane-1, running, with its rollout", task, name)
	}
	statusOf := make(map[int]string, len(detail.Runs))
	for _, run := range detail.Runs {
		statusOf[run.Attempt] = run.Status
	}
	if len(detail.Runs) != 2 || statusOf[1] != "failed" || statusOf[2] != "succeeded" {
		t.Fatalf("runs %+v, want attempt 1 failed and attempt 2 succeeded, of uid-2 only", detail.Runs)
	}

	page := f.render(t, "/api/v1/agents/agent-1/tasks/"+name, viewer)
	for _, want := range []string{"Run history", "attempt 1", "attempt 2"} {
		if !strings.Contains(page, want) {
			t.Errorf("the task detail lacks %q", want)
		}
	}
	if strings.Contains(page, "attempt 3") || strings.Contains(page, "attempt 4") || strings.Contains(page, "attempt 5") {
		t.Error("the task detail shows a run of another incarnation, task or agent")
	}

	for _, target := range []string{"/api/v1/agents/agent-1/tasks/missing", "/api/v1/agents/nobody/tasks/" + name} {
		if w := f.do(http.MethodGet, target, "", viewer); w.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d %s, want 404", target, w.Code, w.Body.String())
		}
	}
}

// Cancel ends the current run of a task podium manages, one of a rollout of
// the agent that holds a manifest: it raises the rollout's cancel epoch and
// tells the agent views. A task without a rollout, an orphan, an unknown task
// and an unknown agent are not found, and nothing changes.
func TestCancelUnmanagedTaskIsNotFound(t *testing.T) {
	f := newAPIFixture(t)
	storeID := f.withStoreMeta(t)
	f.putAgent(t, "agent-1")
	managed := f.deployTo(t, "agent-1", "spec-1", "lane-1")
	f.reportTask(t, "agent-1", managed, "uid-1", storeID, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	f.reportTask(t, "agent-1", "local", "uid-2", storeID, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	f.reportTask(t, "agent-1", "orphan", "uid-3", otherStore, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	operator := &identity.Identity{UserID: "operator", Permissions: []enum.Permission{enum.AgentsGet, enum.AgentsEdit}}

	for _, target := range []string{"agent-1/tasks/local", "agent-1/tasks/orphan", "agent-1/tasks/missing", "nobody/tasks/" + managed} {
		if w := f.do(http.MethodPost, "/api/v1/agents/"+target+"/cancel", "", operator); w.Code != http.StatusNotFound {
			t.Errorf("cancel %s: %d %s, want 404", target, w.Code, w.Body.String())
		}
	}
	if epoch := f.cancelEpoch(t, "spec-1", "agent-1"); epoch != 0 {
		t.Fatalf("a refused cancel raised the cancel epoch to %d", epoch)
	}

	w := f.do(http.MethodPost, "/api/v1/agents/agent-1/tasks/"+managed+"/cancel", "", operator)
	if w.Code != http.StatusNoContent || w.Header().Get("HX-Trigger") != event.RefreshAgents {
		t.Fatalf("cancel of a managed task: %d, HX-Trigger %q, %s; want 204 and %s", w.Code, w.Header().Get("HX-Trigger"), w.Body.String(), event.RefreshAgents)
	}
	if epoch := f.cancelEpoch(t, "spec-1", "agent-1"); epoch != 1 {
		t.Fatalf("cancel epoch %d, want 1", epoch)
	}
}

// The purge of an agent's orphans needs AgentsEdit: a reader's is refused, and
// nothing changes. An editor's asks the agent to delete them, in its desired
// state at the next revision, and tells the agent views; an unknown agent is
// not found.
func TestPurgeOrphansRequiresAgentsEdit(t *testing.T) {
	f := newAPIFixture(t)
	f.withStoreMeta(t)
	f.putAgent(t, "agent-1")
	f.reportTask(t, "agent-1", "orphan", "uid-3", otherStore, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	const target = "/api/v1/agents/agent-1/orphans/purge"

	reader := f.user(t, "agent-reader", enum.RoleAgentReaderID)
	if w := f.do(http.MethodPost, target, "", reader); w.Code != http.StatusForbidden {
		t.Fatalf("agentReader: %d %s, want 403", w.Code, w.Body.String())
	}
	if a := f.storedAgent(t, "agent-1"); a.PurgeOrphans() || a.Revision() != 0 {
		t.Fatalf("a refused purge changed the agent: purge %v, revision %d", a.PurgeOrphans(), a.Revision())
	}

	editor := f.user(t, "agent-editor", enum.RoleAgentEditorID)
	w := f.do(http.MethodPost, target, "", editor)
	if w.Code != http.StatusNoContent || w.Header().Get("HX-Trigger") != event.RefreshAgents {
		t.Fatalf("agentEditor: %d, HX-Trigger %q, %s; want 204 and %s", w.Code, w.Header().Get("HX-Trigger"), w.Body.String(), event.RefreshAgents)
	}
	if a := f.storedAgent(t, "agent-1"); !a.PurgeOrphans() || a.Revision() == 0 {
		t.Fatalf("after the purge: purge %v, revision %d; want the purge asked at a new revision", a.PurgeOrphans(), a.Revision())
	}

	if w := f.do(http.MethodPost, "/api/v1/agents/nobody/orphans/purge", "", editor); w.Code != http.StatusNotFound {
		t.Fatalf("purge of an unknown agent: %d %s, want 404", w.Code, w.Body.String())
	}
}

// Without the store meta, which the leader creates, cancel and purge cannot
// issue the agent a revision: they answer 503, not 404, and change nothing.
func TestCancelAndPurgeWithoutStoreMetaAreUnavailable(t *testing.T) {
	f := newAPIFixture(t)
	f.putAgent(t, "agent-1")
	managed := f.deployTo(t, "agent-1", "spec-1", "lane-1")
	operator := &identity.Identity{UserID: "operator", Permissions: []enum.Permission{enum.AgentsGet, enum.AgentsEdit}}

	for _, target := range []string{"/api/v1/agents/agent-1/tasks/" + managed + "/cancel", "/api/v1/agents/agent-1/orphans/purge"} {
		if w := f.do(http.MethodPost, target, "", operator); w.Code != http.StatusServiceUnavailable {
			t.Errorf("POST %s: %d %s, want 503", target, w.Code, w.Body.String())
		}
	}
	if epoch := f.cancelEpoch(t, "spec-1", "agent-1"); epoch != 0 {
		t.Errorf("cancel epoch %d, want 0", epoch)
	}
	if f.storedAgent(t, "agent-1").PurgeOrphans() {
		t.Error("the purge was asked")
	}
}

// An agent's resource tells whether it is in sync, that is, whether it applied
// this store's current revision of its desired state, and its details list its
// orphans, the tasks of other stores on it; the list of agents leaves them out.
// Before the store meta exists no agent is in sync.
func TestAgentRESTShowsSyncStateAndOrphans(t *testing.T) {
	f := newAPIFixture(t)
	f.putAgent(t, "agent-1")
	viewer := &identity.Identity{UserID: "viewer", Permissions: []enum.Permission{enum.AgentsGet}}
	const target = "/api/v1/agents/agent-1"

	if a := getJSON[restv1.Agent](t, f, target, viewer); a.InSync {
		t.Fatal("an agent is in sync before the store meta exists")
	}

	storeID := f.withStoreMeta(t)
	for _, tc := range []struct {
		name              string
		revision, applied uint64
		store             string
		want              bool
	}{
		{"an older revision", 3, 2, storeID, false},
		{"another store's revision", 3, 3, otherStore, false},
		{"the current revision of this store", 3, 3, storeID, true},
	} {
		a := f.storedAgent(t, "agent-1")
		a.SetRevision(tc.revision)
		a.SetAppliedRevision(tc.applied)
		a.SetAppliedStoreID(tc.store)
		if err := f.store.UpsertAgent(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		got := getJSON[restv1.Agent](t, f, target, viewer)
		if got.InSync != tc.want || got.Revision != tc.revision || got.AppliedRevision != tc.applied {
			t.Errorf("%s: in sync %v, revision %d, applied %d; want %v, %d, %d", tc.name, got.InSync, got.Revision, got.AppliedRevision, tc.want, tc.revision, tc.applied)
		}
	}

	f.reportTask(t, "agent-1", "mine", "uid-1", storeID, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	f.reportTask(t, "agent-1", "orphan", "uid-3", otherStore, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	got := getJSON[restv1.Agent](t, f, target, viewer)
	if len(got.Orphans) != 1 || got.Orphans[0].ID != "orphan" || got.Orphans[0].UID != "uid-3" || got.Orphans[0].StoreID != otherStore {
		t.Fatalf("orphans %+v, want the orphan of the other store alone", got.Orphans)
	}

	list := getJSON[restv1.ListAgentsResponse](t, f, "/api/v1/agents", viewer)
	if len(list.Items) != 1 || !list.Items[0].InSync || list.Items[0].Orphans != nil {
		t.Fatalf("agent list %+v, want agent-1 in sync, without orphans", list.Items)
	}
}
