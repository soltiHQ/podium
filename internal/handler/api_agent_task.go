package handler

import (
	"net/http"

	"github.com/soltiHQ/control-plane/internal/transport/http/response"
	"github.com/soltiHQ/control-plane/internal/transport/httpctx"
)

// AgentTaskDetail answers a task of an agent. No task of an agent is known
// until agents report them, so a task of an agent that exists is not found.
func (a *API) AgentTaskDetail(w http.ResponseWriter, r *http.Request) {
	mode := httpctx.ModeFromRequest(r)
	if _, err := a.agentSVC.Get(r.Context(), r.PathValue("id")); err != nil {
		response.FromError(w, r, mode, err)
		return
	}
	response.NotFound(w, r, mode)
}

// AgentTaskCancel cancels a task of an agent. No task of an agent is known
// until agents report them, so a task of an agent that exists is not found.
func (a *API) AgentTaskCancel(w http.ResponseWriter, r *http.Request) {
	mode := httpctx.ModeFromRequest(r)
	if _, err := a.agentSVC.Get(r.Context(), r.PathValue("id")); err != nil {
		response.FromError(w, r, mode, err)
		return
	}
	response.NotFound(w, r, mode)
}
