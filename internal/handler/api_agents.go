package handler

import (
	"errors"
	"net/http"

	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/service/agent"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/transport/http/responder"
	"github.com/soltiHQ/control-plane/internal/transport/http/response"
	"github.com/soltiHQ/control-plane/internal/transport/http/route"
	"github.com/soltiHQ/control-plane/internal/transport/httpctx"
	"github.com/soltiHQ/control-plane/internal/uikit/htmx"
	"github.com/soltiHQ/control-plane/internal/uikit/policy"
	"github.com/soltiHQ/control-plane/internal/uikit/routepath"

	restv1 "github.com/soltiHQ/control-plane/api/rest/v1"
	wire "github.com/soltiHQ/control-plane/domain/wire"
	contentAgent "github.com/soltiHQ/control-plane/ui/templates/content/agent"
)

// Agents handles /api/v1/agents.
//
// Supported:
//   - GET /api/v1/agents
func (a *API) Agents(w http.ResponseWriter, r *http.Request) {
	route.Resource(w, r, routepath.ApiAgents,
		route.Endpoint{Method: http.MethodGet, Perm: enum.AgentsGet, Fn: a.agentList},
	)
}

// AgentsRouter handles /api/v1/agents/{id} and subroutes.
//
// Supported:
//   - GET    /api/v1/agents/{id}
//   - DELETE /api/v1/agents/{id}
//   - PUT    /api/v1/agents/{id}/labels
//   - POST   /api/v1/agents/{id}/credential
//   - GET    /api/v1/agents/{id}/tasks
func (a *API) AgentsRouter(w http.ResponseWriter, r *http.Request) {
	route.Router(w, r, routepath.ApiAgent,
		route.Subroute{Action: "", Method: http.MethodGet, Perm: enum.AgentsGet, Fn: a.agentDetails},
		route.Subroute{Action: "", Method: http.MethodDelete, Perm: enum.AgentsDelete, Fn: a.agentDelete},
		route.Subroute{Action: "labels", Method: http.MethodPut, Perm: enum.AgentsEdit, Fn: a.agentPatchLabels},
		route.Subroute{Action: "credential", Method: http.MethodPost, Perm: enum.AgentsReset, Fn: a.agentResetCredential},
		route.Subroute{Action: "tasks", Method: http.MethodGet, Perm: enum.AgentsGet, Fn: a.agentTasksList},
	)
}

func (a *API) agentList(w http.ResponseWriter, r *http.Request, mode httpctx.RenderMode) {
	var (
		limit  = queryInt(r, "limit", 0)
		cursor = r.URL.Query().Get("cursor")
		q      = r.URL.Query().Get("q")
	)
	res, err := a.agentSVC.List(r.Context(), agent.ListQuery{
		Limit:    limit,
		Cursor:   cursor,
		Criteria: storage.AgentQueryCriteria{Query: q},
	})
	if err != nil {
		a.logger.Error().Err(err).Msg("agent list failed")
		response.Unavailable(w, r, mode)
		return
	}

	items := mapSlice(res.Items, wire.AgentToREST)
	response.OK(w, r, mode, &responder.View{
		Data: restv1.ListAgentsResponse{
			Items:      items,
			NextCursor: res.NextCursor,
		},
		Component: contentAgent.List(res.Items, res.NextCursor, q),
	})
}

func (a *API) agentDetails(w http.ResponseWriter, r *http.Request, mode httpctx.RenderMode, id string) {
	ag, err := a.agentSVC.Get(r.Context(), id)
	if err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			a.logger.Error().Err(err).Str("agent_id", id).Msg("agent get failed")
		}
		response.FromError(w, r, mode, err)
		return
	}

	apiAgent := wire.AgentToREST(ag)
	response.OK(w, r, mode, &responder.View{
		Data:      apiAgent,
		Component: contentAgent.Detail(apiAgent, policy.BuildAgentDetail(a.identity(r))),
	})
}

func (a *API) agentPatchLabels(w http.ResponseWriter, r *http.Request, mode httpctx.RenderMode, id string) {
	labels, err := decodeJSON[map[string]string](r)
	if err != nil {
		badBody(w, r, mode, err)
		return
	}

	_, err = a.agentSVC.PatchLabels(r.Context(), agent.PatchLabels{
		ID:     id,
		Labels: labels,
	})
	if err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			a.failure(err).Str("agent_id", id).Msg("agent patch labels failed")
		}
		response.FromError(w, r, mode, err)
		return
	}

	a.logger.Info().Str("agent_id", id).Msg("agent labels updated")
	htmx.Trigger(w, event.RefreshAgents)
	a.hub.Notify(event.RefreshAgents)
	response.NoContent(w, r)
}

// agentDelete removes an agent's row, if it has one, and every rollout of the
// agent ID, in one transaction, so it also drops the rollouts that lifecycle
// deletion leaves with no row; 404 only when there is neither. Its credential and
// its execution history stay, so an agent that still runs registers again at its
// next sync, with no rollouts: reset its credential first to keep it out. Once
// the delete is committed agent_removed records who deleted it, which is no
// issue, and the agent's open agent_inactive and agent_disconnected issues are
// closed, as a reconnect closes them.
func (a *API) agentDelete(w http.ResponseWriter, r *http.Request, mode httpctx.RenderMode, id string) {
	removed, err := a.agentSVC.Delete(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			response.NotFound(w, r, mode)
			return
		}
		a.failure(err).Str("agent_id", id).Msg("agent delete failed")
		response.StoreFailed(w, r, mode, err)
		return
	}

	by := a.actor(r)
	var name string
	if removed != nil {
		name = removed.Name()
	}
	a.logger.Info().Str("agent_id", id).Bool("row", removed != nil).Str("by", by).Msg("agent deleted")
	a.hub.Record(event.AgentRemoved, event.Payload{ID: id, Name: name, By: by})
	n := a.hub.DeleteIssues(event.AgentInactive, id)
	n += a.hub.DeleteIssues(event.AgentDisconnected, id)
	if n > 0 {
		a.hub.Record(event.IssueClosed, event.Payload{ID: id, Name: name, By: by})
		a.hub.Notify(event.RefreshDashboard)
	}
	a.hub.Notify(event.RefreshAgents)
	htmx.Redirect(w, routepath.PageAgents)
	response.NoContent(w, r)
}

// agentResetCredential issues the agent a new credential and answers its token,
// once: no other response, no event and no log line holds it, though a reset
// without a secret keeps its random token in the state, as every stored token
// is. The old token is refused from the commit on. With agent authentication
// off there is nothing to reset: 409.
func (a *API) agentResetCredential(w http.ResponseWriter, r *http.Request, mode httpctx.RenderMode, id string) {
	issued, err := a.agentSVC.ResetCredential(r.Context(), id)
	switch {
	case err == nil:
	case errors.Is(err, storage.ErrNotFound):
		response.NotFound(w, r, mode)
		return
	case errors.Is(err, agent.ErrAuthDisabled):
		response.Conflict(w, r, mode, "Agent authentication is off (agent_auth.require is false), so there is no credential to reset.")
		return
	case errors.Is(err, agent.ErrGenerationExhausted):
		response.Conflict(w, r, mode, "The credential is at its last generation and cannot be reset.")
		return
	default:
		a.failure(err).Str("agent_id", id).Msg("agent credential reset failed")
		response.StoreFailed(w, r, mode, err)
		return
	}

	logged := a.logger.Info().Str("agent_id", id).Str("by", a.actor(r))
	if issued.Derived {
		logged = logged.Uint32("generation", issued.Generation)
	}
	logged.Msg("agent credential reset")
	var name string
	if ag, err := a.agentSVC.Get(r.Context(), id); err == nil {
		name = ag.Name()
	}
	a.hub.Record(event.AgentCredentialReset, event.Payload{ID: id, Name: name, By: a.actor(r)})
	a.hub.Notify(event.RefreshDashboard)

	out := restv1.ResetAgentCredentialResponse{AgentID: issued.AgentID, Token: issued.Token}
	if issued.Derived {
		generation := issued.Generation
		out.Generation = &generation
	}
	response.OK(w, r, mode, &responder.View{Data: out})
}

// AgentTaskLogsStream streams the logs of a task of an agent. No task of an
// agent is known until agents report them, so a task is not found.
func (a *API) AgentTaskLogsStream(w http.ResponseWriter, r *http.Request) {
	mode := httpctx.ModeFromRequest(r)
	if r.PathValue("id") == "" || r.PathValue("taskID") == "" {
		response.BadRequest(w, r, mode)
		return
	}
	response.NotFound(w, r, mode)
}

// agentTasksList lists the tasks of an agent. No task of an agent is known
// until agents report them, so the list of an agent that exists is empty.
func (a *API) agentTasksList(w http.ResponseWriter, r *http.Request, mode httpctx.RenderMode, agentID string) {
	if _, err := a.agentSVC.Get(r.Context(), agentID); err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			a.logger.Error().Err(err).
				Str("agent_id", agentID).
				Msg("agent tasks: agent lookup failed")
		}
		response.FromError(w, r, mode, err)
		return
	}
	result := restv1.AgentTaskList{Tasks: []restv1.AgentTask{}}
	response.OK(w, r, mode, &responder.View{
		Data:      result,
		Component: contentAgent.Tasks(agentID, result.Tasks, result.Total, r.URL.Query().Get("slot"), ""),
	})
}
