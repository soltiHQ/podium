package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	restv1 "github.com/soltiHQ/control-plane/api/rest/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/auth/identity"
)

// No task of an agent is known until agents report them: the task list of an
// agent that exists is empty, and a task of it, its cancel and its log stream
// are not found. An agent that does not exist is not found either.
func TestAgentTasksAreEmptyUntilAgentsReport(t *testing.T) {
	f := newAPIFixture(t)
	ag, err := model.NewAgent("agent-1", "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.UpsertAgent(context.Background(), ag); err != nil {
		t.Fatal(err)
	}
	actor := &identity.Identity{UserID: "u", Permissions: []enum.Permission{enum.AgentsGet, enum.AgentsEdit}}

	w := f.do(http.MethodGet, "/api/v1/agents/agent-1/tasks", "", actor)
	if w.Code != http.StatusOK {
		t.Fatalf("task list: %d %s, want 200", w.Code, w.Body.String())
	}
	var list restv1.AgentTaskList
	if err = json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Tasks == nil || len(list.Tasks) != 0 || list.Total != 0 {
		t.Fatalf("task list %s, want an empty list", w.Body.String())
	}

	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, "/api/v1/agents/nobody/tasks"},
		{http.MethodGet, "/api/v1/agents/agent-1/tasks/task-1"},
		{http.MethodGet, "/api/v1/agents/nobody/tasks/task-1"},
		{http.MethodPost, "/api/v1/agents/agent-1/tasks/task-1/cancel"},
		{http.MethodPost, "/api/v1/agents/nobody/tasks/task-1/cancel"},
		{http.MethodGet, "/api/v1/agents/agent-1/tasks/task-1/logs/stream"},
	} {
		if w := f.do(tc.method, tc.target, "", actor); w.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d %s, want 404", tc.method, tc.target, w.Code, w.Body.String())
		}
	}
}
