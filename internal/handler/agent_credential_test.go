package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	restv1 "github.com/soltiHQ/control-plane/api/rest/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/auth/identity"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/service/agent"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// resetSecret is the enrollment secret of the tests that reset a credential.
const resetSecret = "0123456789abcdef0123456789abcdef"

// lockedLogs is a log writer that tests read while the handler writes to it.
type lockedLogs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// text returns what the logger wrote.
func (l *lockedLogs) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// responseMessage returns the message of a JSON error response.
func responseMessage(t *testing.T, res *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("error response %q is not JSON: %v", res.Body.String(), err)
	}
	return body.Message
}

// enrolled stores agent-1 and enrolls its token with agents, as the agent's first
// request does.
func enrolled(t *testing.T, f *apiFixture, agents *agent.Service, token string) {
	t.Helper()
	ag, err := model.NewAgent("agent-1", "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.UpsertAgent(context.Background(), ag); err != nil {
		t.Fatal(err)
	}
	if err = agents.VerifyOrEnrollToken(context.Background(), "agent-1", token); err != nil {
		t.Fatalf("enroll agent-1: %v", err)
	}
}

// issuedBy sends the reset of agent id and decodes the credential it answers.
func issuedBy(t *testing.T, f *apiFixture, id string, actor *identity.Identity) (restv1.ResetAgentCredentialResponse, map[string]any) {
	t.Helper()
	w := f.do(http.MethodPost, "/api/v1/agents/"+id+"/credential", "", actor)
	if w.Code != http.StatusOK {
		t.Fatalf("reset of %s: %d %s, want 200", id, w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("the answer carries Cache-Control %q, want no-store: it holds a token", got)
	}
	var issued restv1.ResetAgentCredentialResponse
	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	return issued, raw
}

// recorded returns the events of the kind that the hub holds, newest first.
func recorded(f *apiFixture, kind string) []event.Record {
	var out []event.Record
	for _, rec := range f.hub.RecentEvents(event.RingSize) {
		if rec.Kind == kind {
			out = append(out, rec)
		}
	}
	return out
}

// holdsNoneOf fails the test when what contains one of secrets.
func holdsNoneOf(t *testing.T, what, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(text, secret) {
			t.Errorf("%s holds %q", what, secret)
		}
	}
}

// A reset ends the old token at once: it is refused from then on, and the new
// one accepted. The token travels in the answer to the reset, and in no event
// and no log line.
func TestResetCredentialRevokesTheOldToken(t *testing.T) {
	var logs lockedLogs
	logger := zerolog.New(&logs)
	f := newAPIFixtureLogging(t, nil, logger, agent.WithEnrollSecret(resetSecret))
	admin := f.user(t, "admin", enum.RoleAdminID)
	agents := agent.New(f.store, logger, agent.WithEnrollSecret(resetSecret))
	verify := func(token string) error { return agents.VerifyOrEnrollToken(context.Background(), "agent-1", token) }
	oldToken := agent.DeriveToken(resetSecret, "agent-1", 0)
	enrolled(t, f, agents, oldToken)

	before := time.Now().Unix()
	issued, raw := issuedBy(t, f, "agent-1", admin)
	after := time.Now().Unix()
	if issued.Generation == nil {
		t.Fatalf("answer %+v, want a generation", issued)
	}
	// The agent holds generation 0, so the reset issues the time of the reset in Unix seconds.
	generation := *issued.Generation
	if int64(generation) < before || int64(generation) > after {
		t.Fatalf("generation %d, want the time of the reset, from %d to %d", generation, before, after)
	}
	if issued.AgentID != "agent-1" || issued.Token != agent.DeriveToken(resetSecret, "agent-1", generation) {
		t.Fatalf("answer %+v, want agent-1 and its token at generation %d", issued, generation)
	}
	if len(raw) != 3 {
		t.Fatalf("answer %v, want exactly agent_id, token and generation", raw)
	}

	if err := verify(oldToken); !errors.Is(err, agent.ErrUnauthenticated) {
		t.Fatalf("the old token after the reset: %v, want ErrUnauthenticated", err)
	}
	if err := verify(issued.Token); err != nil {
		t.Fatalf("the new token: %v", err)
	}

	events := recorded(f, event.AgentCredentialReset)
	if len(events) != 1 || events[0].Payload.ID != "agent-1" || events[0].Payload.By != "admin" {
		t.Fatalf("events %+v, want one agent_credential_reset of agent-1 by admin", events)
	}
	everything := fmt.Sprintf("%+v %+v", f.hub.RecentEvents(event.RingSize), f.hub.RecentIssues(event.RingSize))
	holdsNoneOf(t, "the events", everything, oldToken, issued.Token, resetSecret)
	holdsNoneOf(t, "the logs", logs.text(), oldToken, issued.Token, resetSecret)
}

// Without an enrollment secret a reset issues a new random token of 32 bytes, as
// 64 lowercase hex digits, and stores it, because trust on first use stores
// tokens. The answer has no generation. The old token is refused from then on,
// the new one is accepted, and a second reset issues another.
func TestResetWithoutSecretIssuesRandomToken(t *testing.T) {
	var logs lockedLogs
	logger := zerolog.New(&logs)
	f := newAPIFixtureLogging(t, nil, logger)
	admin := f.user(t, "admin", enum.RoleAdminID)
	agents := agent.New(f.store, logger)
	verify := func(token string) error { return agents.VerifyOrEnrollToken(context.Background(), "agent-1", token) }

	const chosen = "token-the-agent-chose"
	enrolled(t, f, agents, chosen)
	first, raw := issuedBy(t, f, "agent-1", admin)
	if _, has := raw["generation"]; has || first.Generation != nil {
		t.Fatalf("answer %v, want no generation for a stored credential", raw)
	}
	if first.AgentID != "agent-1" || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(first.Token) || first.Token == chosen {
		t.Fatalf("answer %+v, want a new token of 64 lowercase hex digits", first)
	}
	cred, err := f.store.GetAgentCredential(context.Background(), "agent-1")
	if err != nil || cred.Derived() || cred.Token() != first.Token {
		t.Fatalf("credential after the reset: %v, want a stored one with the new token", err)
	}

	if err := verify(chosen); !errors.Is(err, agent.ErrUnauthenticated) {
		t.Fatalf("the old token: %v, want ErrUnauthenticated", err)
	}
	if err := verify(first.Token); err != nil {
		t.Fatalf("the new token: %v", err)
	}

	second, _ := issuedBy(t, f, "agent-1", admin)
	if second.Token == first.Token || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(second.Token) {
		t.Fatalf("second reset issued %q after %q, want another random token", second.Token, first.Token)
	}
	if err := verify(first.Token); !errors.Is(err, agent.ErrUnauthenticated) {
		t.Fatalf("the token of the first reset: %v, want ErrUnauthenticated", err)
	}
	holdsNoneOf(t, "the logs", logs.text(), chosen, first.Token, second.Token)
	holdsNoneOf(t, "the events", fmt.Sprintf("%+v", f.hub.RecentEvents(event.RingSize)), chosen, first.Token, second.Token)
}

// With agent_auth.require false no token is checked or sent, so there is no
// credential to reset: the reset answers 409 and changes nothing, records
// nothing. So does a derived credential at the last generation. With auth on,
// an agent with no credential is 404, and creates none.
func TestResetRefusals(t *testing.T) {
	f := newAPIFixtureLogging(t, nil, zerolog.Nop(), agent.WithAuthDisabled())
	admin := f.user(t, "admin", enum.RoleAdminID)
	ctx := context.Background()
	cred, err := model.NewStoredAgentCredential("agent-1", "chosen-token")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.UpsertAgentCredential(ctx, cred); err != nil {
		t.Fatal(err)
	}

	w := f.do(http.MethodPost, "/api/v1/agents/agent-1/credential", "", admin)
	if w.Code != http.StatusConflict || !strings.Contains(strings.ToLower(responseMessage(t, w)), "agent authentication is off") {
		t.Fatalf("reset with agent auth off: %d %s, want 409 that says agent authentication is off", w.Code, w.Body.String())
	}
	after, err := f.store.GetAgentCredential(ctx, "agent-1")
	if err != nil || after.Derived() || after.Token() != "chosen-token" || !after.UpdatedAt().Equal(cred.UpdatedAt()) {
		t.Fatalf("credential after the refused reset: %v, want it unchanged", err)
	}
	if got := recorded(f, event.AgentCredentialReset); len(got) != 0 {
		t.Fatalf("the refused reset recorded %+v", got)
	}

	// A derived credential at the last generation has no next one.
	h := newAPIFixtureLogging(t, nil, zerolog.Nop(), agent.WithEnrollSecret(resetSecret))
	last, err := model.NewDerivedAgentCredential("agent-1", math.MaxUint32, agent.SecretID(resetSecret))
	if err != nil {
		t.Fatal(err)
	}
	if err = h.store.UpsertAgentCredential(ctx, last); err != nil {
		t.Fatal(err)
	}
	if w = h.do(http.MethodPost, "/api/v1/agents/agent-1/credential", "", h.user(t, "admin", enum.RoleAdminID)); w.Code != http.StatusConflict || !strings.Contains(responseMessage(t, w), "last generation") {
		t.Fatalf("reset at the last generation: %d %s, want 409 that names the last generation", w.Code, w.Body.String())
	}
	if kept, err := h.store.GetAgentCredential(ctx, "agent-1"); err != nil || kept.Generation() != math.MaxUint32 || !kept.UpdatedAt().Equal(last.UpdatedAt()) {
		t.Fatalf("credential after the refused reset: %v, want it unchanged", err)
	}

	// With agent authentication on, an agent with no credential is not found.
	g := newAPIFixture(t)
	if w = g.do(http.MethodPost, "/api/v1/agents/nobody/credential", "", g.user(t, "admin", enum.RoleAdminID)); w.Code != http.StatusNotFound {
		t.Fatalf("reset of an agent with no credential: %d %s, want 404", w.Code, w.Body.String())
	}
	if _, err = g.store.GetAgentCredential(ctx, "nobody"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("the refused reset created a credential: %v", err)
	}
	if got := recorded(g, event.AgentCredentialReset); len(got) != 0 {
		t.Fatalf("the refused reset recorded %+v", got)
	}

	// Agent authentication does not matter to a delete.
	ag, err := model.NewAgent("agent-1", "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.UpsertAgent(ctx, ag); err != nil {
		t.Fatal(err)
	}
	if w = f.do(http.MethodDelete, "/api/v1/agents/agent-1", "", admin); w.Code != http.StatusNoContent {
		t.Fatalf("delete with agent auth off: %d %s, want 204", w.Code, w.Body.String())
	}
}

// seedDeletable stores agent-2, with a rollout of spec-a, next to the agent-1
// that enrolled, with a rollout of spec-a and one of spec-b, a terminal run of
// each, and the label env=prod on agent-1.
func seedDeletable(t *testing.T, f *apiFixture) {
	t.Helper()
	ctx := context.Background()
	other, err := model.NewAgent("agent-2", "agent-2")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.UpsertAgent(ctx, other); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"spec-a", "agent-1"}, {"spec-b", "agent-1"}, {"spec-a", "agent-2"}} {
		ro, err := model.NewRollout(pair[0], pair[1], 1)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.store.UpsertRollout(ctx, ro); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"agent-1", "agent-2"} {
		rec, err := model.NewExecutionRecord(model.ExecutionRecordParams{
			AgentID: id, TaskName: "task", TaskUID: "uid-" + id, Generation: 1, Attempt: 1, Status: "succeeded", CapturedAt: time.Unix(1700000000, 0),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = f.store.UpsertExecution(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	ag, err := f.store.GetAgent(ctx, "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	ag.LabelAdd("env", "prod")
	if err = f.store.UpsertAgent(ctx, ag); err != nil {
		t.Fatal(err)
	}
}

// rolloutsOf returns the IDs of the rollouts of the agent, sorted.
func rolloutsOf(t *testing.T, f *apiFixture, agentID string) []string {
	t.Helper()
	all, err := storage.AllRollouts(context.Background(), f.store, f.store.BuildRolloutFilter(storage.RolloutQueryCriteria{AgentID: agentID}))
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(all))
	for _, ro := range all {
		ids = append(ids, ro.ID())
	}
	slices.Sort(ids)
	return ids
}

// Deleting an agent removes its row and every rollout of the agent, answers 204
// with a redirect to the agents page, records agent_removed with the actor, which
// is no issue, and closes the agent's open agent_inactive and agent_disconnected
// issues as a reconnect does. The rollouts and the issues of other agents, the
// credential and the execution history stay. A delete that finds neither a row
// nor a rollout of the ID is 404, and nothing is recorded for it.
func TestDeleteAgentRemovesRowAndRollouts(t *testing.T) {
	ctx := context.Background()
	var logs lockedLogs
	logger := zerolog.New(&logs)
	f := newAPIFixtureLogging(t, nil, logger, agent.WithEnrollSecret(resetSecret))
	admin := f.user(t, "admin", enum.RoleAdminID)
	token := agent.DeriveToken(resetSecret, "agent-1", 0)
	enrolled(t, f, agent.New(f.store, logger, agent.WithEnrollSecret(resetSecret)), token)
	seedDeletable(t, f)
	f.hub.Record(event.AgentInactive, event.Payload{ID: "agent-1", Name: "agent-1", By: "lifecycle"})
	f.hub.Record(event.AgentDisconnected, event.Payload{ID: "agent-1", Name: "agent-1", By: "lifecycle"})
	f.hub.Record(event.AgentInactive, event.Payload{ID: "agent-2", Name: "agent-2", By: "lifecycle"})

	w := f.do(http.MethodDelete, "/api/v1/agents/agent-1", "", admin)
	if w.Code != http.StatusNoContent || w.Header().Get("HX-Redirect") != "/agents" {
		t.Fatalf("delete: %d, HX-Redirect %q, %s; want 204 and a redirect to /agents", w.Code, w.Header().Get("HX-Redirect"), w.Body.String())
	}
	if _, err := f.store.GetAgent(ctx, "agent-1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("agent-1 after the delete: %v, want not found", err)
	}
	if got := rolloutsOf(t, f, "agent-1"); len(got) != 0 {
		t.Fatalf("rollouts of agent-1 after the delete: %v, want none", got)
	}
	if got := rolloutsOf(t, f, "agent-2"); !slices.Equal(got, []string{model.RolloutID("spec-a", "agent-2")}) {
		t.Fatalf("rollouts of agent-2 after the delete of agent-1: %v, want its own", got)
	}
	if _, err := f.store.GetAgent(ctx, "agent-2"); err != nil {
		t.Fatalf("agent-2 after the delete of agent-1: %v", err)
	}
	if cred, err := f.store.GetAgentCredential(ctx, "agent-1"); err != nil || !cred.Derived() || cred.Generation() != 0 {
		t.Fatalf("credential of agent-1 after the delete: %v, want it kept as it was", err)
	}
	for _, id := range []string{"agent-1", "agent-2"} {
		records, err := storage.AllExecutions(ctx, f.store, f.store.BuildExecutionFilter(storage.ExecutionQueryCriteria{AgentID: id}))
		if err != nil || len(records) != 1 {
			t.Fatalf("execution history of %s after the delete: %d records %v, want 1", id, len(records), err)
		}
	}
	events := recorded(f, event.AgentRemoved)
	if len(events) != 1 || events[0].Payload.ID != "agent-1" || events[0].Payload.By != "admin" {
		t.Fatalf("events %+v, want one agent_removed of agent-1 by admin", events)
	}
	if got := recorded(f, event.AgentDeleted); len(got) != 0 {
		t.Fatalf("the delete recorded %+v: agent_deleted is lifecycle's", got)
	}
	if hasIssue(f, event.AgentRemoved, "agent-1") {
		t.Fatalf("issues %+v, want the delete not among them: agent_removed is no issue kind", f.hub.RecentIssues(event.RingSize))
	}
	if hasIssue(f, event.AgentInactive, "agent-1") || hasIssue(f, event.AgentDisconnected, "agent-1") || !hasIssue(f, event.AgentInactive, "agent-2") {
		t.Fatalf("issues %+v, want those of agent-1 closed and that of agent-2 kept", f.hub.RecentIssues(event.RingSize))
	}
	if closed := recorded(f, event.IssueClosed); len(closed) != 1 || closed[0].Payload.ID != "agent-1" || closed[0].Payload.By != "admin" {
		t.Fatalf("events %+v, want one issue_closed of agent-1 by admin", closed)
	}
	holdsNoneOf(t, "the logs", logs.text(), token, resetSecret)

	if w = f.do(http.MethodDelete, "/api/v1/agents/nobody", "", admin); w.Code != http.StatusNotFound {
		t.Fatalf("delete of an unknown agent: %d %s, want 404", w.Code, w.Body.String())
	}
	if w = f.do(http.MethodDelete, "/api/v1/agents/agent-1", "", admin); w.Code != http.StatusNotFound {
		t.Fatalf("second delete: %d %s, want 404", w.Code, w.Body.String())
	}
	if got := recorded(f, event.AgentRemoved); len(got) != 1 {
		t.Fatalf("events %+v, want one agent_removed for the delete that took place", got)
	}
}

// An agent that lifecycle deleted has no row, and keeps its rollouts. Its delete
// drops them in one transaction, answers 204 and records agent_removed with the
// actor, as the delete of an agent with a row does, and leaves the rollouts of
// other agents. A delete that finds neither a row nor a rollout of the ID answers
// 404, changes nothing and records nothing.
func TestDeleteDropsTheRolloutsOfAnAgentWithoutARow(t *testing.T) {
	ctx := context.Background()
	f := newAPIFixture(t)
	admin := f.user(t, "admin", enum.RoleAdminID)
	for _, pair := range [][2]string{{"spec-a", "agent-1"}, {"spec-b", "agent-1"}, {"spec-a", "agent-2"}} {
		ro, err := model.NewRollout(pair[0], pair[1], 1)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.store.UpsertRollout(ctx, ro); err != nil {
			t.Fatal(err)
		}
	}
	kept := []string{model.RolloutID("spec-a", "agent-2")}

	if w := f.do(http.MethodDelete, "/api/v1/agents/agent-1", "", admin); w.Code != http.StatusNoContent {
		t.Fatalf("delete of the rollouts of an agent without a row: %d %s, want 204", w.Code, w.Body.String())
	}
	if got := rolloutsOf(t, f, "agent-1"); len(got) != 0 {
		t.Fatalf("rollouts of agent-1 after the delete: %v, want none", got)
	}
	if got := rolloutsOf(t, f, "agent-2"); !slices.Equal(got, kept) {
		t.Fatalf("rollouts of agent-2 after the delete of agent-1: %v, want %v", got, kept)
	}
	events := recorded(f, event.AgentRemoved)
	if len(events) != 1 || events[0].Payload.ID != "agent-1" || events[0].Payload.By != "admin" {
		t.Fatalf("events %+v, want one agent_removed of agent-1 by admin", events)
	}

	for _, id := range []string{"agent-1", "nobody"} {
		if w := f.do(http.MethodDelete, "/api/v1/agents/"+id, "", admin); w.Code != http.StatusNotFound {
			t.Fatalf("delete of %s, which has neither a row nor a rollout: %d %s, want 404", id, w.Code, w.Body.String())
		}
	}
	if got := recorded(f, event.AgentRemoved); len(got) != 1 {
		t.Fatalf("events %+v, want no agent_removed for a delete that found nothing", got)
	}
	if got := rolloutsOf(t, f, "agent-2"); !slices.Equal(got, kept) {
		t.Fatalf("rollouts of agent-2 after the refused deletes: %v, want %v", got, kept)
	}
}

// Of the built-in roles only Admin may reset a credential or delete an agent,
// and each of the two permissions opens its own route: agents:reset the reset,
// agents:delete the delete, and agents:edit neither.
func TestOnlyAdminMayResetOrDeleteAnAgent(t *testing.T) {
	type routeCase struct {
		name, method, target string
		perm                 enum.Permission
		code                 int
	}
	routes := []routeCase{
		{"reset", http.MethodPost, "/api/v1/agents/agent-1/credential", enum.AgentsReset, http.StatusOK},
		{"delete", http.MethodDelete, "/api/v1/agents/agent-1", enum.AgentsDelete, http.StatusNoContent},
	}
	// seeded is an apiFixture that holds agent-1 and its credential.
	seeded := func(t *testing.T) *apiFixture {
		t.Helper()
		f := newAPIFixture(t)
		ag, err := model.NewAgent("agent-1", "agent-1")
		if err != nil {
			t.Fatal(err)
		}
		cred, err := model.NewStoredAgentCredential("agent-1", "chosen-token")
		if err != nil {
			t.Fatal(err)
		}
		if err = f.store.UpsertAgent(context.Background(), ag); err != nil {
			t.Fatal(err)
		}
		if err = f.store.UpsertAgentCredential(context.Background(), cred); err != nil {
			t.Fatal(err)
		}
		return f
	}
	for _, br := range enum.BuiltinRoles {
		holds := slices.Contains(br.Permissions, enum.AgentsReset) || slices.Contains(br.Permissions, enum.AgentsDelete)
		if holds != (br.ID == enum.RoleAdminID) {
			t.Errorf("the built-in role %s holds the agent reset or delete permission: %v", br.Name, holds)
		}
		for _, rt := range routes {
			t.Run(br.Name+" "+rt.name, func(t *testing.T) {
				f := seeded(t)
				want := http.StatusForbidden
				if br.ID == enum.RoleAdminID {
					want = rt.code
				}
				if w := f.do(rt.method, rt.target, "", f.user(t, "user-"+br.ID, br.ID)); w.Code != want {
					t.Fatalf("HTTP %d %s, want %d", w.Code, w.Body.String(), want)
				}
			})
		}
	}
	for _, p := range []enum.Permission{enum.AgentsEdit, enum.AgentsGet, enum.AgentsReset, enum.AgentsDelete} {
		for _, rt := range routes {
			t.Run(string(p)+" alone "+rt.name, func(t *testing.T) {
				f := seeded(t)
				want := http.StatusForbidden
				if rt.perm == p {
					want = rt.code
				}
				if w := f.do(rt.method, rt.target, "", &identity.Identity{UserID: "operator", Permissions: []enum.Permission{p}}); w.Code != want {
					t.Fatalf("HTTP %d %s, want %d", w.Code, w.Body.String(), want)
				}
			})
		}
	}
}

// Every event names its actor: the display name of the user, or for a user
// without one the subject, the name the user signs in with. The reset and the
// delete of an agent record it.
func TestEventsNameTheActorWithoutADisplayName(t *testing.T) {
	for _, tc := range []struct {
		name  string
		actor identity.Identity
		want  string
	}{
		{"a display name", identity.Identity{UserID: "user-1", Subject: "operator", Name: "Operator"}, "Operator"},
		{"no display name", identity.Identity{UserID: "user-1", Subject: "operator"}, "operator"},
		{"neither a display name nor a subject", identity.Identity{UserID: "user-1"}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newAPIFixture(t)
			ag, err := model.NewAgent("agent-1", "agent-1")
			if err != nil {
				t.Fatal(err)
			}
			if err = f.store.UpsertAgent(ctx, ag); err != nil {
				t.Fatal(err)
			}
			cred, err := model.NewStoredAgentCredential("agent-1", "chosen-token")
			if err != nil {
				t.Fatal(err)
			}
			if err = f.store.UpsertAgentCredential(ctx, cred); err != nil {
				t.Fatal(err)
			}
			actor := tc.actor
			actor.Permissions = []enum.Permission{enum.AgentsReset, enum.AgentsDelete}

			if w := f.do(http.MethodPost, "/api/v1/agents/agent-1/credential", "", &actor); w.Code != http.StatusOK {
				t.Fatalf("reset: %d %s", w.Code, w.Body.String())
			}
			if w := f.do(http.MethodDelete, "/api/v1/agents/agent-1", "", &actor); w.Code != http.StatusNoContent {
				t.Fatalf("delete: %d %s", w.Code, w.Body.String())
			}
			for _, kind := range []string{event.AgentCredentialReset, event.AgentRemoved} {
				if events := recorded(f, kind); len(events) != 1 || events[0].Payload.By != tc.want {
					t.Fatalf("%s events %+v, want one by %q", kind, events, tc.want)
				}
			}
		})
	}
}
