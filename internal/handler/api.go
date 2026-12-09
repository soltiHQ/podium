package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"

	"github.com/rs/zerolog"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/internal/auth/identity"
	"github.com/soltiHQ/control-plane/internal/changefeed"
	"github.com/soltiHQ/control-plane/internal/cluster"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/service"
	"github.com/soltiHQ/control-plane/internal/service/access"
	"github.com/soltiHQ/control-plane/internal/service/agent"
	clustersvc "github.com/soltiHQ/control-plane/internal/service/cluster"
	"github.com/soltiHQ/control-plane/internal/service/credential"
	"github.com/soltiHQ/control-plane/internal/service/desired"
	"github.com/soltiHQ/control-plane/internal/service/history"
	"github.com/soltiHQ/control-plane/internal/service/logs"
	"github.com/soltiHQ/control-plane/internal/service/session"
	"github.com/soltiHQ/control-plane/internal/service/spec"
	"github.com/soltiHQ/control-plane/internal/service/user"
	"github.com/soltiHQ/control-plane/internal/service/workload"
	"github.com/soltiHQ/control-plane/internal/transport/http/middleware"
	"github.com/soltiHQ/control-plane/internal/transport/http/responder"
	"github.com/soltiHQ/control-plane/internal/transport/http/response"
	"github.com/soltiHQ/control-plane/internal/transport/http/route"
	"github.com/soltiHQ/control-plane/internal/transport/httpctx"
	"github.com/soltiHQ/control-plane/internal/transportctx"
	"github.com/soltiHQ/control-plane/internal/uikit/routepath"

	restv1 "github.com/soltiHQ/control-plane/api/rest/v1"
	wire "github.com/soltiHQ/control-plane/domain/wire"
)

// upsertMode selects create/update branch in upsert handlers.
type upsertMode uint8

const (
	modeCreate upsertMode = iota
	modeUpdate
)

// API handlers.
type API struct {
	credentialSVC *credential.Service
	sessionSVC    *session.Service
	accessSVC     *access.Service
	agentSVC      *agent.Service
	specSVC       *spec.Service
	historySVC    *history.Service
	desiredSVC    *desired.Service
	logsSVC       *logs.Service
	userSVC       *user.Service
	feed          *changefeed.Feed
	hub           *event.Hub
	streamLimit   *middleware.StreamLimiter
	logAccess     func(*http.Request) error
	// clusterSVC serves the cluster routes; nil, as in memory, registers none.
	clusterSVC *clustersvc.Service
	// catalogSVC serves the workload type routes; nil registers none.
	catalogSVC *workload.Service

	// drained ends with Drain, and the task log streams with it.
	drained context.Context
	drain   context.CancelFunc

	logger zerolog.Logger
}

// APIOption configures an API beyond the services every node has.
type APIOption func(*API)

// WithCluster serves the cluster routes with svc: GET /api/v1/cluster, POST
// /api/v1/cluster/members and DELETE /api/v1/cluster/members/{id}. Only a raft
// node has a cluster service. Without one, as in memory, the routes are not
// registered, and their paths answer as any other unknown path.
func WithCluster(svc *clustersvc.Service) APIOption {
	return func(a *API) { a.clusterSVC = svc }
}

// WithCatalog serves the workload type routes with svc: GET
// /api/v1/workload-types and GET /api/v1/workload-types/{group}/{version}/{kind}.
func WithCatalog(svc *workload.Service) APIOption {
	return func(a *API) { a.catalogSVC = svc }
}

// NewAPI creates a new API handler. The task log streams wait on feed, which
// the store tells of its commits, and logAccess re-checks, for a stream that is
// still open, the access its route required (see AgentTaskLogsStream).
func NewAPI(
	logger zerolog.Logger,
	userSVC *user.Service,
	accessSVC *access.Service,
	sessionSVC *session.Service,
	credentialSVC *credential.Service,
	agentSVC *agent.Service,
	specSVC *spec.Service,
	historySVC *history.Service,
	desiredSVC *desired.Service,
	logsSVC *logs.Service,
	feed *changefeed.Feed,
	hub *event.Hub,
	streamLimit *middleware.StreamLimiter,
	logAccess func(*http.Request) error,
	opts ...APIOption,
) *API {
	if accessSVC == nil {
		panic(service.ErrNilService)
	}
	if userSVC == nil {
		panic(service.ErrNilService)
	}
	if sessionSVC == nil {
		panic(service.ErrNilService)
	}
	if credentialSVC == nil {
		panic(service.ErrNilService)
	}
	if agentSVC == nil {
		panic(service.ErrNilService)
	}
	if specSVC == nil {
		panic(service.ErrNilService)
	}
	if historySVC == nil {
		panic(service.ErrNilService)
	}
	if desiredSVC == nil {
		panic(service.ErrNilService)
	}
	if logsSVC == nil {
		panic(service.ErrNilService)
	}
	if feed == nil {
		panic("handler.NewAPI: nil change feed")
	}
	if hub == nil {
		panic(event.ErrNilHub)
	}
	if streamLimit == nil {
		panic("handler.NewAPI: nil stream limiter")
	}
	if logAccess == nil {
		panic("handler.NewAPI: nil log stream access check")
	}
	drained, drain := context.WithCancel(context.Background())
	a := &API{
		logger: logger.With().Str("handler", "api").Logger(),

		credentialSVC: credentialSVC,
		sessionSVC:    sessionSVC,
		accessSVC:     accessSVC,
		agentSVC:      agentSVC,
		specSVC:       specSVC,
		historySVC:    historySVC,
		desiredSVC:    desiredSVC,
		logsSVC:       logsSVC,
		userSVC:       userSVC,
		feed:          feed,
		hub:           hub,
		streamLimit:   streamLimit,
		logAccess:     logAccess,
		drained:       drained,
		drain:         drain,
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

// Drain ends the open task log streams, and those that open later at once: the
// UI listener calls it as it starts to shut down.
func (a *API) Drain() { a.drain() }

// Routes registers API routes.
// Auth runs at mux level once. Permissions are enforced per-method/per-subroute below.
func (a *API) Routes(mux *http.ServeMux, auth route.BaseMW, _ route.PermMW, common ...route.BaseMW) {
	route.HandleFunc(mux, routepath.ApiUsers, a.Users, append(common, auth)...)
	route.HandleFunc(mux, routepath.ApiUser, a.UsersRouter, append(common, auth)...)
	route.HandleFunc(mux, routepath.ApiSession, a.SessionsRouter, append(common, auth)...)
	route.HandleFunc(mux, routepath.ApiAgents, a.Agents, append(common, auth)...)
	route.HandleFunc(mux, "GET /api/v1/agents/{id}/tasks/{taskID}/logs/stream", a.AgentTaskLogsStream, append(common, auth, middleware.RequirePermission(enum.AgentsGet), middleware.StreamLimit(a.streamLimit))...)
	route.HandleFunc(mux, "POST /api/v1/agents/{id}/tasks/{taskID}/cancel", a.AgentTaskCancel, append(common, auth, middleware.RequirePermission(enum.AgentsEdit))...)
	route.HandleFunc(mux, "POST /api/v1/agents/{id}/orphans/purge", a.AgentOrphansPurge, append(common, auth, middleware.RequirePermission(enum.AgentsEdit))...)
	route.HandleFunc(mux, "GET /api/v1/agents/{id}/tasks/{taskID}", a.AgentTaskDetail, append(common, auth, middleware.RequirePermission(enum.AgentsGet))...)
	route.HandleFunc(mux, routepath.ApiAgent, a.AgentsRouter, append(common, auth)...)
	route.HandleFunc(mux, routepath.ApiHistory, a.History, append(common, auth)...)
	route.HandleFunc(mux, routepath.ApiSpecs, a.Specs, append(common, auth)...)
	route.HandleFunc(mux, routepath.ApiSpec, a.SpecsRouter, append(common, auth)...)
	if a.catalogSVC != nil {
		route.HandleFunc(mux, routepath.ApiWorkloadTypes, a.WorkloadTypes, append(common, auth)...)
		route.HandleFunc(mux, routepath.ApiWorkloadType, a.WorkloadTypeRouter, append(common, auth)...)
	}
	route.HandleFunc(mux, routepath.ApiDashboard, a.Dashboard, append(common, auth)...)
	route.HandleFunc(mux, routepath.ApiDashboardIssues, a.IssuesDelete, append(common, auth)...)
	route.HandleFunc(mux, routepath.ApiPermissions, a.Permissions, append(common, auth)...)
	route.HandleFunc(mux, routepath.ApiRoles, a.Roles, append(common, auth)...)
	if a.clusterSVC != nil {
		route.HandleFunc(mux, routepath.ApiCluster, a.Cluster, append(common, auth)...)
		route.HandleFunc(mux, routepath.ApiClusterMembers, a.ClusterMembers, append(common, auth)...)
		route.HandleFunc(mux, routepath.ApiClusterMember, a.ClusterMembersRouter, append(common, auth)...)
	}
}

// Permissions handles GET /api/v1/permissions: the permissions the caller may
// grant, which feed the user edit form.
func (a *API) Permissions(w http.ResponseWriter, r *http.Request) {
	route.Resource(w, r, "",
		route.Endpoint{Method: http.MethodGet, Perm: enum.UsersEdit, Fn: a.permissionsList},
	)
}

// Roles handles GET /api/v1/roles: the roles the caller may grant, which feed
// the user edit form.
func (a *API) Roles(w http.ResponseWriter, r *http.Request) {
	route.Resource(w, r, "",
		route.Endpoint{Method: http.MethodGet, Perm: enum.UsersEdit, Fn: a.rolesList},
	)
}

func (a *API) permissionsList(w http.ResponseWriter, r *http.Request, mode httpctx.RenderMode) {
	var (
		viewer = a.identity(r)
		perms  = a.accessSVC.GetPermissions()
		items  = make([]string, 0, len(perms))
	)
	for _, p := range perms {
		if user.CanGrant(viewer, p) {
			items = append(items, wire.PermissionToREST(p))
		}
	}
	response.OK(w, r, mode, &responder.View{
		Data: restv1.ListPermissionsResponse{Items: items},
	})
}

func (a *API) rolesList(w http.ResponseWriter, r *http.Request, mode httpctx.RenderMode) {
	roles, err := a.accessSVC.GetRoles(r.Context())
	if err != nil {
		a.logger.Error().Err(err).Msg("roles list failed")
		response.Unavailable(w, r, mode)
		return
	}

	viewer := a.identity(r)
	items := make([]restv1.Role, 0, len(roles))
	for _, role := range roles {
		if role != nil && user.CanGrant(viewer, role.PermissionsAll()...) {
			items = append(items, wire.RoleToREST(role))
		}
	}
	response.OK(w, r, mode, &responder.View{
		Data: restv1.ListRolesResponse{Items: items},
	})
}

// failure starts the log line of a write that the store failed, with err on it: an
// ERROR, except for a write that reached a follower or lost leadership
// (cluster.IsLeadershipError), which is a routing condition and not a failure of
// this node, so it is a WARN. The handler answers such a write with
// response.StoreFailed.
func (a *API) failure(err error) *zerolog.Event {
	if cluster.IsLeadershipError(err) {
		return a.logger.Warn().Err(err)
	}
	return a.logger.Error().Err(err)
}

// identity returns the authenticated identity from the request context.
func (a *API) identity(r *http.Request) *identity.Identity {
	id, _ := transportctx.Identity(r.Context())
	return id
}

// actor names the authenticated user of the request in an event or a log line:
// the display name, or the subject, the name the user signs in with, for a user
// who has no display name. Every user has a subject, so every event names its
// actor; "unknown" stands for a request without either.
func (a *API) actor(r *http.Request) string {
	id := a.identity(r)
	switch {
	case id == nil:
		return "unknown"
	case id.Name != "":
		return id.Name
	case id.Subject != "":
		return id.Subject
	default:
		return "unknown"
	}
}

// errNotJSON reports a request body that is not declared as application/json.
var errNotJSON = errors.New("request body is not declared as application/json")

// decodeJSON reads and decodes a JSON request body into v. The body must be
// declared as application/json (errNotJSON): an HTML form on another site
// cannot send that type, and a script there only after a CORS preflight.
func decodeJSON[T any](r *http.Request) (T, error) {
	var v T
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return v, errNotJSON
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, (2<<20)+1))
	if err != nil {
		return v, err
	}
	if len(raw) > 2<<20 {
		return v, errors.New("JSON request exceeds 2 MiB")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if err := d.Decode(&v); err != nil {
		return v, err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return v, errors.New("request body must contain one JSON value")
	}
	return v, nil
}

// badBody answers a decodeJSON error: 415 for a body not declared as JSON,
// 400 for anything else.
func badBody(w http.ResponseWriter, r *http.Request, mode httpctx.RenderMode, err error) {
	if errors.Is(err, errNotJSON) {
		response.UnsupportedMediaType(w, r, mode, "Content-Type must be application/json.")
		return
	}
	response.BadRequest(w, r, mode)
}

// queryInt reads a query parameter as int, returning fallback if absent or invalid.
func queryInt(r *http.Request, key string, fallback int) int {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return fallback
	}
	if n, err := strconv.Atoi(raw); err == nil {
		return n
	}
	return fallback
}

// mapSlice converts a slice of pointers using fn, skipping nils.
func mapSlice[T any, U any](src []*T, fn func(*T) U) []U {
	out := make([]U, 0, len(src))
	for _, v := range src {
		if v == nil {
			continue
		}
		out = append(out, fn(v))
	}
	return out
}
