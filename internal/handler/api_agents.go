package handler

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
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
	storeID, err := a.storeID(r.Context())
	if err != nil {
		a.logger.Error().Err(err).Msg("agent list: store identity read failed")
		response.Unavailable(w, r, mode)
		return
	}

	items := mapSlice(res.Items, func(ag *model.Agent) restv1.Agent { return wire.AgentToREST(ag, storeID) })
	response.OK(w, r, mode, &responder.View{
		Data: restv1.ListAgentsResponse{
			Items:      items,
			NextCursor: res.NextCursor,
		},
		Component: contentAgent.List(res.Items, res.NextCursor, q),
	})
}

// agentDetails answers the agent with its orphans, the tasks on it that another
// store labelled.
func (a *API) agentDetails(w http.ResponseWriter, r *http.Request, mode httpctx.RenderMode, id string) {
	ag, err := a.agentSVC.Get(r.Context(), id)
	if err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			a.logger.Error().Err(err).Str("agent_id", id).Msg("agent get failed")
		}
		response.FromError(w, r, mode, err)
		return
	}
	storeID, err := a.storeID(r.Context())
	if err != nil {
		a.logger.Error().Err(err).Str("agent_id", id).Msg("agent get: store identity read failed")
		response.FromError(w, r, mode, err)
		return
	}
	tasks, err := a.agentSVC.Tasks(r.Context(), id)
	if err != nil {
		a.logger.Error().Err(err).Str("agent_id", id).Msg("agent get: task read failed")
		response.FromError(w, r, mode, err)
		return
	}

	apiAgent := wire.AgentToREST(ag, storeID)
	for _, t := range tasks {
		if orphaned(t, storeID) {
			apiAgent.Orphans = append(apiAgent.Orphans, wire.AgentTaskToREST(t, nil))
		}
	}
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
// next poll, with no rollouts: reset its credential first to keep it out. Once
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

// agentTasksList lists the tasks the agent reported of this store, a page at a
// time by name: limit of them after the name cursor, and the cursor of the next
// page. A task of a rollout that podium manages carries it, and its slot is the
// one of the rollout's manifest. The query filters by the exact slot and phase
// (status). The page shows apart the agent's orphans and the rollouts whose task
// it has not reported; the list leaves them out.
func (a *API) agentTasksList(w http.ResponseWriter, r *http.Request, mode httpctx.RenderMode, agentID string) {
	ag, err := a.agentSVC.Get(r.Context(), agentID)
	if err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			a.logger.Error().Err(err).
				Str("agent_id", agentID).
				Msg("agent tasks: agent lookup failed")
		}
		response.FromError(w, r, mode, err)
		return
	}
	views, err := a.agentTasks(r.Context(), agentID)
	if err != nil {
		a.logger.Error().Err(err).Str("agent_id", agentID).Msg("agent tasks: read failed")
		response.FromError(w, r, mode, err)
		return
	}

	var (
		query  = r.URL.Query()
		slot   = query.Get("slot")
		status = query.Get("status")
		cursor = query.Get("cursor")
		limit  = storage.NormalizeLimit(queryInt(r, "limit", 0))
		page   = restv1.AgentTaskList{Tasks: []restv1.AgentTask{}}
	)
	for _, t := range views.mine {
		if (slot != "" && t.Slot != slot) || (status != "" && t.Status != status) {
			continue
		}
		page.Total++
		switch {
		case t.ID <= cursor:
		case len(page.Tasks) == limit:
			page.NextCursor = page.Tasks[limit-1].ID
		default:
			page.Tasks = append(page.Tasks, t)
		}
	}
	response.OK(w, r, mode, &responder.View{
		Data: page,
		Component: contentAgent.Tasks(agentID, page, views.orphans, views.unreported, slot, contentAgent.TasksView{
			Policy: policy.BuildAgentDetail(a.identity(r)),
			Active: ag.Status() == enum.AgentStatusActive,
			Now:    time.Now(),
		}),
	})
}

// AgentOrphansPurge asks the agent to delete its orphans, the tasks on it that
// another store labelled, in its desired state at its next revision
// (desired.Service.PurgeOrphans). An unknown agent is 404, and a store that
// cannot issue revisions yet, without its store meta, 503.
func (a *API) AgentOrphansPurge(w http.ResponseWriter, r *http.Request) {
	mode := httpctx.ModeFromRequest(r)
	agentID := r.PathValue("id")
	if err := a.desiredSVC.PurgeOrphans(r.Context(), agentID); err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			a.failure(err).Str("agent_id", agentID).Msg("agent orphan purge failed")
		}
		response.FromError(w, r, mode, err)
		return
	}
	a.logger.Info().Str("agent_id", agentID).Str("by", a.actor(r)).Msg("agent orphan purge requested")
	htmx.Trigger(w, event.RefreshAgents)
	a.hub.Notify(event.RefreshAgents)
	response.NoContent(w, r)
}

// storeID returns the ID of this store, empty before its store meta exists.
func (a *API) storeID(ctx context.Context) (string, error) {
	id, err := a.desiredSVC.StoreID(ctx)
	if errors.Is(err, storage.ErrNoStoreMeta) {
		return "", nil
	}
	return id, err
}

// orphaned reports whether t is a task of another store than storeID; before
// the store meta exists, with no store ID, no task is.
func orphaned(t *model.AgentTask, storeID string) bool {
	return storeID != "" && t.Orphan(storeID)
}

// taskViews is what the store holds of the tasks of an agent, as REST tasks:
// mine, the tasks it reported of this store, by name, each with the rollout
// that manages it, the agent's rollout of the task's spec that holds a
// manifest, or failed without one, as the upgrade to agent pull leaves one, so
// that its error shows; orphans, the tasks of other stores; and unreported, by
// task name, the managing rollouts whose task it has not reported.
type taskViews struct {
	mine, orphans, unreported []restv1.AgentTask
}

// agentTasks returns the taskViews of the agent agentID.
func (a *API) agentTasks(ctx context.Context, agentID string) (taskViews, error) {
	storeID, err := a.storeID(ctx)
	if err != nil {
		return taskViews{}, err
	}
	tasks, err := a.agentSVC.Tasks(ctx, agentID)
	if err != nil {
		return taskViews{}, err
	}
	rollouts, err := a.specSVC.Rollouts(ctx, storage.RolloutQueryCriteria{AgentID: agentID})
	if err != nil {
		return taskViews{}, err
	}
	managing := make(map[string]*model.Rollout, len(rollouts))
	for _, ro := range rollouts {
		if ro.Manifest() != nil || ro.Status() == enum.SyncStatusFailed {
			managing[wire.TaskNameForSpec(ro.SpecID())] = ro
		}
	}
	views := taskViews{mine: make([]restv1.AgentTask, 0, len(tasks))}
	for _, t := range tasks {
		ro := managing[t.Name()]
		delete(managing, t.Name())
		if orphaned(t, storeID) {
			views.orphans = append(views.orphans, wire.AgentTaskToREST(t, nil))
			continue
		}
		views.mine = append(views.mine, wire.AgentTaskToREST(t, ro))
	}
	for _, ro := range managing {
		views.unreported = append(views.unreported, wire.RolloutTaskToREST(ro))
	}
	slices.SortFunc(views.unreported, func(x, y restv1.AgentTask) int { return strings.Compare(x.ID, y.ID) })
	return views, nil
}
