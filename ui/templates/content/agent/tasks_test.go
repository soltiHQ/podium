package agent

import (
	"bytes"
	"context"
	"html"
	"strings"
	"testing"
	"time"

	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	restv1 "github.com/soltiHQ/control-plane/api/rest/v1"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/uikit/policy"
	"github.com/soltiHQ/control-plane/internal/uikit/routepath"
	"github.com/soltiHQ/control-plane/ui/templates/component/modal"
)

// renderTasks renders the task panel of the agent "agent", filtered by the
// slot "lane", with the orphans and the rollouts whose task the agent has not
// reported, as the markup the browser parses.
func renderTasks(t *testing.T, page restv1.AgentTaskList, orphans, unreported []restv1.AgentTask, v TasksView) string {
	t.Helper()
	var buf bytes.Buffer
	if err := Tasks("agent", page, orphans, unreported, "lane", v).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestTaskInspectorIsolatesSwapAndDoesNotLoadCollapsed(t *testing.T) {
	var buf bytes.Buffer
	if err := TaskRows("agent", []restv1.AgentTask{{ID: "task", UID: "uid", Slot: "lane", Status: "running"}}, TasksView{}).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	if !strings.Contains(html, `hx-target="this" hx-select=".task-execution" hx-trigger="toggle[event.target.open] from:closest details, every 5s`) {
		t.Fatalf("task inspector inherits parent target or eagerly loads: %s", html)
	}
	if !strings.Contains(html, `id="`+inspectorID("agent", "uid")+`" hx-preserve`) || !strings.Contains(html, `document.getElementById(`) {
		t.Fatal("open inspector is not preserved or independently refreshed")
	}
	if !strings.Contains(html, `task_uid=uid`) {
		t.Fatal("log URL is not bound to task incarnation")
	}
	if !strings.Contains(html, `Live logs`) || !strings.Contains(html, `Task details and run history`) {
		t.Fatal("task rows missing operations")
	}
}

func TestInspectorIdentityKeepsDistinctTaskIncarnations(t *testing.T) {
	if inspectorID("agent", "A") == inspectorID("agent", "a") || inspectorID("a-b", "c") == inspectorID("a", "b-c") {
		t.Fatal("inspector identity collision")
	}
	if !strings.Contains(inspectorTrigger("agent", "uid"), inspectorID("agent", "uid")) {
		t.Fatal("polling predicate targets a different inspector")
	}
}

func TestInspectorTriggerQuotesTheInspectorIdentity(t *testing.T) {
	agentID, uid := `a'b"c\d</script>`, "u\n '"
	trigger := inspectorTrigger(agentID, uid)
	want := `[document.getElementById("` + inspectorID(agentID, uid) + `").open]`
	if !strings.HasSuffix(trigger, want) {
		t.Fatalf("trigger %q does not end with %q", trigger, want)
	}
	for _, raw := range []string{"'", `\`, "<", "\n", " "} {
		if strings.Contains(trigger, raw) {
			t.Fatalf("trigger contains raw %q: %s", raw, trigger)
		}
	}
}

// A task row shows the task as the agent reported it, its phase, name and the
// slot of its rollout's manifest, and for a task podium manages the status of
// the rollout and its error. The header counts the matching tasks.
func TestTaskRowsShowStoredTasksAndTheirRollouts(t *testing.T) {
	markup := renderTasks(t, restv1.AgentTaskList{Total: 7, Tasks: []restv1.AgentTask{
		{ID: "podium-abc", UID: "uid-1", Slot: "lane-1", Status: "running", Rollout: &restv1.RolloutEntry{Status: "failed", Error: "RunnerNotFound: no runner"}},
		{ID: "local", UID: "uid-2", Status: "succeeded"},
	}}, nil, nil, TasksView{})
	for _, want := range []string{"lane-1", "podium-abc", "local", "running", "succeeded", "Rollout failed", "RunnerNotFound: no runner", ">7<"} {
		if !strings.Contains(markup, want) {
			t.Errorf("the task panel lacks %q", want)
		}
	}
	if got := strings.Count(markup, "Rollout "); got != 1 {
		t.Errorf("%d rollout badges, want 1: the task without a rollout has none", got)
	}
	if strings.Contains(markup, "Orphaned tasks") {
		t.Error("an orphan block without orphans")
	}
}

// A rollout pending for more than two minutes says so on its task, while its
// agent is active: an inactive agent explains a pending rollout already.
func TestPendingRolloutHintNeedsAnActiveAgent(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	task := func(status string, pendingFor time.Duration) restv1.AgentTask {
		r := &restv1.RolloutEntry{Status: status}
		if status == "pending" {
			r.PendingSince = now.Add(-pendingFor).Format(time.RFC3339)
		}
		return restv1.AgentTask{ID: "podium-abc", UID: "uid-1", Status: "running", Rollout: r}
	}
	const hint = "Pending for more than 2 min"
	for _, tc := range []struct {
		name   string
		task   restv1.AgentTask
		active bool
		want   bool
	}{
		{"pending for 3 min, agent active", task("pending", 3*time.Minute), true, true},
		{"pending for 1 min", task("pending", time.Minute), true, false},
		{"agent not active", task("pending", 3*time.Minute), false, false},
		{"synced", task("synced", 0), true, false},
		{"no rollout", restv1.AgentTask{ID: "local", UID: "uid-2", Status: "running"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			markup := renderTasks(t, restv1.AgentTaskList{Total: 1, Tasks: []restv1.AgentTask{tc.task}}, nil, nil, TasksView{Active: tc.active, Now: now})
			if got := strings.Contains(markup, hint); got != tc.want {
				t.Fatalf("hint shown: %v, want %v", got, tc.want)
			}
		})
	}
}

// The orphans, tasks of another store on the agent, are a block of their own,
// after the rows that a next page extends, with the action that deletes them
// for a viewer who may edit the agent: it posts to the agent's purge route.
// Without orphans there is no block.
func TestOrphanBlockOffersThePurgeOnlyWithAgentsEdit(t *testing.T) {
	orphans := []restv1.AgentTask{{ID: "old-task", UID: "uid-9", Status: "running", StoreID: "0123456789abcdef0123456789abcdef"}}
	editor := TasksView{Policy: policy.AgentDetail{CanOperateTasks: true}}

	markup := html.UnescapeString(renderTasks(t, restv1.AgentTaskList{}, orphans, nil, editor))
	for _, want := range []string{
		`aria-label="Orphaned tasks"`, "old-task", "uid-9", "0123456789abcdef0123456789abcdef",
		"Delete orphaned tasks", modal.OpenEvent(purgeOrphansModal), `hx-post="` + routepath.ApiAgentOrphansPurge("agent") + `"`,
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("the orphan block lacks %q", want)
		}
	}
	if strings.Index(markup, `id="tasks-rows"`) > strings.Index(markup, `aria-label="Orphaned tasks"`) {
		t.Error("the orphan block comes before the task rows")
	}

	viewer := renderTasks(t, restv1.AgentTaskList{}, orphans, nil, TasksView{})
	if !strings.Contains(viewer, "old-task") || strings.Contains(viewer, "Delete orphaned tasks") || strings.Contains(viewer, "hx-post") {
		t.Error("a viewer without AgentsEdit sees no orphans or is offered the purge")
	}

	if none := renderTasks(t, restv1.AgentTaskList{}, nil, nil, editor); strings.Contains(none, "Orphaned tasks") {
		t.Error("an orphan block without orphans")
	}
}

// The next page of tasks starts after the last name of this one and keeps the
// slot filter.
func TestTaskPagesContinueByName(t *testing.T) {
	markup := html.UnescapeString(renderTasks(t, restv1.AgentTaskList{Total: 3, NextCursor: "b-task", Tasks: []restv1.AgentTask{{ID: "a-task", UID: "u-a"}, {ID: "b-task", UID: "u-b"}}}, nil, nil, TasksView{}))
	if want := `hx-get="` + routepath.ApiAgentTasks("agent") + `?cursor=b-task&slot=lane"`; !strings.Contains(markup, want) {
		t.Fatalf("no next page %s in %s", want, markup)
	}
	if last := html.UnescapeString(renderTasks(t, restv1.AgentTaskList{Total: 1, Tasks: []restv1.AgentTask{{ID: "a-task", UID: "u-a"}}}, nil, nil, TasksView{})); strings.Contains(last, "tasks-sentinel") {
		t.Fatal("the last page asks for another")
	}
}

// A row's title is the task's slot, and the name of a task without one, which
// podium does not manage: no title is empty.
func TestTaskRowTitleIsTheSlotOrTheName(t *testing.T) {
	markup := renderTasks(t, restv1.AgentTaskList{Total: 2, Tasks: []restv1.AgentTask{
		{ID: "podium-abc", UID: "uid-1", Slot: "lane-1", Status: "running", Rollout: &restv1.RolloutEntry{Status: "synced"}},
		{ID: "local", UID: "uid-2", Status: "succeeded"},
	}}, nil, nil, TasksView{})
	for _, title := range []string{"lane-1", "local"} {
		if want := `<span class="text-sm font-medium text-fg truncate">` + title + `</span>`; !strings.Contains(markup, want) {
			t.Errorf("no title %q", title)
		}
	}
	if strings.Contains(markup, `<span class="text-sm font-medium text-fg truncate"></span>`) {
		t.Error("a row has an empty title")
	}
}

// The rollouts of the agent whose task it has not reported are a block of
// their own, after the rows a next page extends: each shows the task's slot and
// name and the rollout's status, with the hint once it has been pending for
// more than 2 min while the agent is active, or its error. Such a task has no
// details or logs to show.
func TestUnreportedRolloutsAreABlockOfTheirOwn(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	unreported := []restv1.AgentTask{
		{ID: "podium-new", Slot: "lane-2", Rollout: &restv1.RolloutEntry{Status: "pending", PendingSince: now.Add(-3 * time.Minute).Format(time.RFC3339)}},
		{ID: "podium-bad", Slot: "lane-3", Rollout: &restv1.RolloutEntry{Status: "failed", Error: "RunnerNotFound: no runner"}},
	}
	const hint = "Pending for more than 2 min"

	markup := renderTasks(t, restv1.AgentTaskList{}, nil, unreported, TasksView{Active: true, Now: now})
	at := strings.Index(markup, `aria-label="Deployed tasks not reported"`)
	if at < 0 {
		t.Fatalf("no block of the rollouts the agent has not reported in %s", markup)
	}
	if strings.Index(markup, `id="tasks-rows"`) > at {
		t.Error("the block comes before the task rows")
	}
	for _, want := range []string{"podium-new", "lane-2", "Rollout pending", hint, "podium-bad", "lane-3", "Rollout failed", "RunnerNotFound: no runner"} {
		if !strings.Contains(markup[at:], want) {
			t.Errorf("the block lacks %q", want)
		}
	}
	if strings.Contains(markup, "Live logs") || strings.Contains(markup, "Task details and run history") {
		t.Error("a task the agent has not reported offers its details or logs")
	}

	if inactive := renderTasks(t, restv1.AgentTaskList{}, nil, unreported, TasksView{Now: now}); !strings.Contains(inactive, "podium-new") || strings.Contains(inactive, hint) {
		t.Error("with the agent inactive the block lost the rollout or still shows the hint")
	}
	if none := renderTasks(t, restv1.AgentTaskList{}, nil, nil, TasksView{Active: true, Now: now}); strings.Contains(none, "Deployed tasks not reported") {
		t.Error("a block without such rollouts")
	}
}

// Every task phase an agent reports reaches the task's badge by a name the
// badge knows: the names wire.AgentTaskToREST gives are those taskStatusBadge
// colors.
func TestEveryTaskPhaseHasABadge(t *testing.T) {
	now := time.Now()
	for value, name := range taskv1.TaskPhase_name {
		task, err := model.NewAgentTask("agent", "task", "uid", 1, "store", &taskv1.TaskStatus{Phase: taskv1.TaskPhase(value)}, "", now, now)
		if err != nil {
			t.Fatal(err)
		}
		status := wire.AgentTaskToREST(task, nil).Status
		if _, ok := taskStatusVariants[status]; !ok {
			t.Errorf("%s reaches the badge as %q, which it does not color", name, status)
		}
	}
}
