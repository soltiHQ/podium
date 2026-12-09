// Package app is the composition root for the podium control-plane binary.
//
// It assembles cluster state, services, transports, and background runners
// into a single [App] aggregate with a clean Build / Run / Shutdown contract.
package app

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	authcred "github.com/soltiHQ/control-plane/internal/auth/credentials"
	"github.com/soltiHQ/control-plane/internal/auth/kit"
	"github.com/soltiHQ/control-plane/internal/bootstrap"
	"github.com/soltiHQ/control-plane/internal/buildinfo"
	"github.com/soltiHQ/control-plane/internal/changefeed"
	"github.com/soltiHQ/control-plane/internal/cluster"
	"github.com/soltiHQ/control-plane/internal/config"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/handler"
	"github.com/soltiHQ/control-plane/internal/metrics"
	"github.com/soltiHQ/control-plane/internal/server"
	"github.com/soltiHQ/control-plane/internal/server/runner/grpcserver"
	historyrunner "github.com/soltiHQ/control-plane/internal/server/runner/history"
	"github.com/soltiHQ/control-plane/internal/server/runner/httpserver"
	"github.com/soltiHQ/control-plane/internal/server/runner/lifecycle"
	"github.com/soltiHQ/control-plane/internal/server/runner/ops"
	clustersvc "github.com/soltiHQ/control-plane/internal/service/cluster"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/transport/clientip"
	"github.com/soltiHQ/control-plane/internal/transport/http/responder"
	"github.com/soltiHQ/control-plane/internal/transport/http/response"
	"github.com/soltiHQ/control-plane/internal/uikit/htmx"
	"github.com/soltiHQ/control-plane/internal/uikit/routepath"

	pageSystem "github.com/soltiHQ/control-plane/ui/templates/page/system"
)

// options are the settings of [New] that production never changes.
type options struct {
	passwordCost int
	// database are the database mode's intervals, which tests shorten.
	database databaseTimings
	// leaderWork, a test hook, wraps the work that each leader-only runner runs
	// under WhenLeader (watchedLeadership), so that a test sees that work start
	// and end; nil leaves it as it is.
	leaderWork func(work func(context.Context) error) func(context.Context) error
}

// watchedLeadership is a leadership whose WhenLeader runs fn through watch:
// what the leader-only runners run under when a test watches their work
// (options.leaderWork). The rest is the leadership's own.
type watchedLeadership struct {
	cluster.Leadership
	watch func(work func(context.Context) error) func(context.Context) error
}

// WhenLeader runs fn, through watch, as the leadership runs it.
func (w watchedLeadership) WhenLeader(ctx context.Context, fn func(context.Context) error) error {
	if fn == nil {
		return w.Leadership.WhenLeader(ctx, nil)
	}
	return w.Leadership.WhenLeader(ctx, w.watch(fn))
}

// defaultOptions are the production settings.
func defaultOptions() options {
	return options{passwordCost: authcred.DefaultBcryptCost, database: defaultDatabaseTimings()}
}

// Option changes how [New] assembles the App.
type Option func(*options)

// WithPasswordCost sets the bcrypt cost of stored passwords and of the login
// dummy hash. The cost is 12 and operators cannot change it; this option is
// for tests, which pass bcrypt.MinCost to keep logins fast.
func WithPasswordCost(cost int) Option {
	return func(o *options) { o.passwordCost = cost }
}

// App is the fully wired control-plane runtime.
type App struct {
	logger zerolog.Logger

	store      storage.Storage
	leadership cluster.Leadership
	cluster    *clustersvc.Service // a test hook: only tests read it; the raft node's cluster service, nil in memory and in the database mode
	eventHub   *event.Hub
	// raftShutdown releases the cluster's resources: a raft node's, or the
	// database mode's (buildDatabase), each with the lookups of the members'
	// host names.
	raftShutdown func()
	authModel    *kit.Auth

	server        *server.Server
	ready         *readiness
	grpcHealth    *grpcHealth
	shutdownDelay time.Duration
	// sleep waits d, or until ctx ends; New sets it, and a test replaces it.
	sleep func(ctx context.Context, d time.Duration)
	// listeners are the runners that bind a port: the app is ready once all are
	// bound. ui and grpc are two of them, which tests dial. ops is the ops runner,
	// nil when ops.addr is empty; opsHandler, which serves it, takes the handlers
	// that other parts add to the listener.
	listeners    []listener
	ui           *httpserver.Runner
	grpc         *grpcserver.Runner
	ops          *httpserver.Runner
	opsHandler   *ops.Handler
	shutdownOnce sync.Once
	shutdownDone chan struct{}
}

// New assembles all dependencies. The memory backend seeds the initial data
// here. A raft node, or a replica of the database mode, waits for no leader: it
// checks what a seed needs, and once it runs, seeds at the start of each of its
// leadership terms (see [seedingRunner]); a first start of the database mode
// without the administrator's password stops here. The database mode retries
// its database here, within the startup retry, bounded by ctx too. Returned
// [App] is ready to [Run]. Caller must call [Shutdown] to release deferred
// resources (Raft node or database pools, event hub).
func New(ctx context.Context, cfg config.Config, logger zerolog.Logger, opts ...Option) (*App, error) {
	o := defaultOptions()
	for _, opt := range opts {
		opt(&o)
	}
	raftMode := cfg.Cluster.Backend == cluster.BackendRaft
	databaseMode := cfg.Cluster.Backend == cluster.BackendDatabase
	// elected: the replicas elect their leader, which alone seeds and writes, and
	// must share some settings.
	elected := raftMode || databaseMode
	var (
		hooks   probeHooks
		dbHooks databaseHooks
	)
	m := metrics.New(buildinfo.Read())
	// The store tells the feed of its commits, which the agents' polls wait on.
	feed := changefeed.New()
	clusterOpts := []clusterOption{
		withHubOptions(hubOptions(cfg)...), withProbes(&hooks), withMetrics(m),
		withStartContext(ctx), withTimings(o.database), withDatabaseHooks(&dbHooks),
		withLogSnapshotBytes(cfg.History.Logs.WithDefaults().MaxBytes), withChangeFeed(feed),
	}
	// A raft node, and a replica of the database mode, digests the settings that
	// every replica must share, and checks them against its leader's (configCheckRunner):
	// a raft node answers its peers' configuration requests with the digests, a
	// database replica heartbeats them into the registry. Memory does neither.
	var digests cluster.Digests
	if elected {
		// A replica cannot know at start whether a term of its own will seed: it
		// checks before anything starts what any seed needs, which would
		// otherwise fail at every term it leads.
		if err := bootstrapOptions(cfg).Check(); err != nil {
			return nil, err
		}
		cas, err := agentCAs(cfg)
		if err != nil {
			return nil, err
		}
		shared, err := sharedSettings(cfg, cas)
		if err != nil {
			return nil, err
		}
		digests = shared.Digests()
		if raftMode {
			clusterOpts = append(clusterOpts, withConfigDigests(digests))
		} else {
			clusterOpts = append(clusterOpts, withSharedSettings(shared))
		}
	}

	store, leadership, eventHub, raftShutdown, admin, err := buildCluster(cfg.Cluster, logger, clusterOpts...)
	if err != nil {
		return nil, err
	}

	m.Inventory(store)
	authModel := kit.New(store, cfg.Auth, o.passwordCost)
	svc, err := initServices(store, authModel, eventHub, cfg, logger, o.passwordCost)
	if err != nil {
		closeOnError(raftShutdown, eventHub)
		return nil, err
	}
	// A raft node serves the membership API through its cluster administration,
	// and its status names the fingerprint of the settings every replica must
	// share; memory has none, and registers no cluster route.
	if admin != nil {
		svc.cluster = clustersvc.New(admin, logger, clustersvc.WithFingerprint(digests.Fingerprint()))
	}

	// Default users/roles/credentials seeding must run through the store, on the
	// leader. The memory backend always leads: it seeds here, and a seed that
	// fails fails the start. A raft node, or a database replica, leads in some
	// terms only; its seeding runner seeds at the start of each, and the seed
	// replicates to the others, or lands in the database they share. A database
	// with no administrator needs SOLTI_BOOTSTRAP_ADMIN_PASSWORD: a start without
	// it stops here, naming it, rather than failing every term. Its read of the
	// user table takes the rest of the startup retry, as the store's opening did.
	if databaseMode {
		err = dbHooks.retry(ctx, func(ctx context.Context) error {
			return bootstrap.CheckSeed(ctx, bootstrapOptions(cfg), svc.user, svc.credential)
		})
		if err != nil {
			closeOnError(raftShutdown, eventHub)
			return nil, err
		}
	}
	if !elected {
		if err = bootstrap.Run(ctx, logger, bootstrapOptions(cfg), svc.role, svc.user, svc.credential); err != nil {
			closeOnError(raftShutdown, eventHub)
			return nil, err
		}
	}

	// TLS: the agents' gRPC listener and the UI listener serve tls.server's
	// certificate and ask for no client certificate: an agent authenticates with
	// its token alone. The client config for outbound calls is tls.client's with
	// tls.forward's CA and server name over it, from a follower to the leader when
	// it forwards a write. All opt-in (nil = plaintext).
	serverTLS, err := cfg.TLS.Server.BuildNoClientAuth()
	if err != nil {
		closeOnError(raftShutdown, eventHub)
		return nil, err
	}
	_, forwardTLS, err := outboundTLS(cfg)
	if err != nil {
		closeOnError(raftShutdown, eventHub)
		return nil, err
	}

	// Surface the actual state of BOTH directions so an operator can't silently
	// half-enable TLS (e.g. server on, but CP→agent still plaintext).
	logger.Info().
		Bool("server_tls", cfg.TLS.Server.Enabled()).
		Bool("client_tls", cfg.TLS.Client.Enabled()).
		Bool("client_mtls", cfg.TLS.Client.CertFile != "").
		Bool("forward_ca", cfg.TLS.Forward.CAFile != "").
		Str("forward_server_name", cfg.TLS.Forward.ServerName).
		Msg("tls configuration")
	warnOpenEnrollment(logger, cfg)
	if elected {
		warnForwarding(logger, cfg, cfg.Cluster.Backend)
	}

	// With an elected leader the resolver trusts the hosts of the members too, the
	// raft configuration's or the database registry's, so the leader believes the
	// client a follower forwards a write for. Those hosts live as long as the
	// cluster, and close with it.
	resolver, closeHosts, err := clientResolver(cfg, leadership)
	if err != nil {
		closeOnError(raftShutdown, eventHub)
		return nil, err
	}
	raftShutdown = before(closeHosts, raftShutdown)

	htmx.Configure(cfg.Triggers)

	// UI → transport hooks: plug the templ-based error page and the login
	// redirect path into the generic response/responder layer. Without these
	// calls the binary still works — error HTML bodies are empty and 401
	// responses stay as JSON, which is the correct behaviour when the UI is
	// disabled.
	response.ErrorPageRenderer = pageSystem.ErrorPage
	responder.LoginPath = routepath.PageLogin

	// The leader-only runners run their work under WhenLeader: through
	// watchedLeadership when a test watches that work.
	leaderOnly := leadership
	if o.leaderWork != nil {
		leaderOnly = watchedLeadership{Leadership: leadership, watch: o.leaderWork}
	}

	lifecycleRunner, err := lifecycle.New(cfg.Lifecycle, logger, store, eventHub, leaderOnly)
	if err != nil {
		closeOnError(raftShutdown, eventHub)
		return nil, err
	}

	historyRunner, err := historyrunner.New(cfg.History.Collector, logger, svc.history, svc.logs, leaderOnly)
	if err != nil {
		closeOnError(raftShutdown, eventHub)
		return nil, err
	}

	// What /readyz and the gRPC health service report; the health service is
	// registered on the gRPC listener below, without auth like the ops routes.
	ready := newReadiness(hooks)
	grpcHealth := newGRPCHealth(ready)
	m.StoreFailed(func() bool { return ready.failure != nil && ready.failure() != nil })

	mainHandler, apiHandler := buildMainHandler(cfg, logger, svc, authModel, eventHub, feed, leadership, resolver, forwardTLS, m)
	httpCfg := cfg.HTTP
	httpCfg.TLSConfig = serverTLS
	// The streams end as the UI listener starts to shut down, so that one that
	// stays open cannot hold the requests in flight until the timeout. A listener
	// that stops without a signal, because a runner exited, is not ready either.
	httpCfg.OnShutdown = func() {
		ready.shuttingDown.Store(true)
		grpcHealth.sync()
		eventHub.Close()
		apiHandler.Drain()
	}
	httpRunner, err := httpserver.New(httpCfg, logger, mainHandler)
	if err != nil {
		closeOnError(raftShutdown, eventHub)
		return nil, err
	}

	// A follower sends the agents' writes and the heartbeats of their polls to
	// the leader. The forwarder lives as long as the cluster, and closes first.
	forwarder := agentForwarder(cfg, leadership, forwardTLS)
	if forwarder != nil {
		raftShutdown = before(func() { _ = forwarder.Close() }, raftShutdown)
	}
	// With an elected leader the agents' calls a follower forwards carry the
	// agent's IP in x-forwarded-for; memory keeps the peer's.
	var agentClients *clientip.Resolver
	if _, elected := leadership.(cluster.Membership); elected {
		agentClients = resolver
	}
	agentAPI := handler.NewAgentAPI(logger, svc.agent, svc.desired, svc.report, svc.logs, feed, svc.workload,
		leadership, forwarder, kit.NewLimiter(cfg.Auth), agentClients, cfg.AgentAuth.Require)
	agentAPI.UseHub(eventHub)
	agentAPI.Observe(m)
	grpcSrv := buildGRPCServer(logger, leadership, agentAPI, serverTLS, addrPort(cfg.GRPC.Addr), forwarder, m)
	healthpb.RegisterHealthServer(grpcSrv, grpcHealth)

	grpcCfg := cfg.GRPC
	// The polls that wait end as the listener starts its graceful stop.
	grpcCfg.OnShutdown = func() {
		grpcHealth.end()
		agentAPI.Drain()
	}
	grpcRunner, err := grpcserver.New(grpcCfg, logger, grpcSrv)
	if err != nil {
		closeOnError(raftShutdown, eventHub)
		return nil, err
	}

	opsHandler := ops.NewHandler(ops.Probes{
		Ready:   ready.reason,
		Leader:  func() string { return ready.leaderReason(leadership.AmLeader) },
		Version: buildinfo.Read(),
	})
	opsHandler.Handle("GET /metrics", m.Handler())
	listeners := []listener{httpRunner, grpcRunner}
	runners := []server.Runner{httpRunner, grpcRunner, lifecycleRunner, historyRunner, logsRunner(logger, leaderOnly, svc.logs)}
	var opsRunner *httpserver.Runner
	if cfg.Ops.Enabled() {
		opsRunner, err = httpserver.New(cfg.Ops.HTTP(), logger, opsHandler)
		if err != nil {
			closeOnError(raftShutdown, eventHub)
			return nil, err
		}
		listeners = append(listeners, opsRunner)
		runners = append(runners, opsRunner)
	}
	if cfg.AgentAuth.Require {
		runners = append(runners, credentialSweepRunner(logger, leaderOnly, svc.agent))
	}
	// The runners that read or write the cluster's state for themselves, the seed
	// and the check of the shared settings, log as the cluster does: in the
	// database mode, naming the primary's host, port and database.
	clusterLogger := logger
	if databaseMode {
		clusterLogger = dbHooks.logger
	}
	if elected {
		runners = append(runners, seedingRunner(cfg, replicaLogger(cfg, clusterLogger, leadership), leaderOnly, store, svc))
	}
	// While another replica leads, the check compares this replica's digests
	// with the leader's, at each change of leader.
	if check := configCheckRunner(clusterLogger, admin, leadership, digests); check != nil {
		runners = append(runners, check)
	}
	srv, err := server.New(cfg.Server, logger, runners...)
	if err != nil {
		closeOnError(raftShutdown, eventHub)
		return nil, err
	}

	return &App{
		logger:       logger,
		store:        store,
		leadership:   leadership,
		cluster:      svc.cluster,
		eventHub:     eventHub,
		raftShutdown: raftShutdown,
		authModel:    authModel,
		server:       srv, shutdownDone: make(chan struct{}),

		ready: ready, grpcHealth: grpcHealth, shutdownDelay: cfg.Server.ShutdownDelay, sleep: sleepCtx,
		listeners: listeners, ui: httpRunner, grpc: grpcRunner, ops: opsRunner, opsHandler: opsHandler,
	}, nil
}

// listener is a runner that binds a port.
type listener interface {
	// Bound returns a channel that closes once the runner tried to bind, or once
	// a Stop that came before Start has run.
	Bound() <-chan struct{}
	// Addr returns the bound address, "" before the bind, when it failed, or
	// after a Stop that came before Start.
	Addr() string
}

// Run starts the server runners and blocks until ctx is cancelled or a runner
// exits unexpectedly. Returns the first error encountered, if any.
//
// The values of ctx reach the runners; its cancellation and deadline do not, the
// shutdown below stops them.
//
// The cancellation of ctx starts a graceful shutdown: readiness turns to
// "shutting down" and the gRPC health service to NOT_SERVING at once, Run waits
// server.shutdown_delay for the load balancers to notice, and only then do the
// listeners stop accepting. The requests in flight finish within
// server.shutdown_timeout, and the streams end as the UI listener starts to shut
// down.
func (a *App) Run(ctx context.Context) error {
	runCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	// However Run ends, the node is not ready: a runner that exited on its own
	// ends it without the signal.
	defer func() {
		a.ready.shuttingDown.Store(true)
		a.grpcHealth.sync()
	}()
	go a.awaitBound(runCtx)
	go a.grpcHealth.run(runCtx)
	go a.drain(ctx, runCtx, stop)
	return a.server.Run(runCtx)
}

// awaitBound marks the app ready to serve once every listener is bound, unless
// one fails to bind or ctx ends first.
func (a *App) awaitBound(ctx context.Context) {
	for _, l := range a.listeners {
		select {
		case <-l.Bound():
		case <-ctx.Done():
			return
		}
		if l.Addr() == "" {
			return
		}
	}
	a.ready.bound.Store(true)
	a.grpcHealth.sync()
}

// drain waits for ctx, the shutdown signal, and then reports "not ready" and
// waits out the shutdown delay before it calls stop, which stops the listeners.
// It ends at once when runCtx does, which happens when a runner exits on its own.
func (a *App) drain(ctx, runCtx context.Context, stop context.CancelFunc) {
	select {
	case <-ctx.Done():
	case <-runCtx.Done():
		return
	}
	a.ready.shuttingDown.Store(true)
	a.grpcHealth.sync()
	a.logger.Info().Dur("shutdown_delay", a.shutdownDelay).Msg("shutdown started: not ready, listeners stop after the shutdown delay")
	if a.shutdownDelay > 0 {
		a.sleep(runCtx, a.shutdownDelay)
		if runCtx.Err() != nil {
			return
		}
	}
	stop()
}

// sleepCtx waits d, or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// Shutdown releases the resources [New] acquired, in this order: the event hub,
// then a raft node's or a database replica's lookups of the members' host names
// and the cluster itself: the raft node, or the database mode's ping, events
// transport, leadership, whose end releases the lease, and pools. Run, which
// returns first, stopped the leader-only work. Bounded by ctx — if any step
// (Raft fsync, hub drain, pool close) hangs past the deadline, Shutdown returns
// and the process exits dirty. The caller logs that case; subsequent calls are
// no-ops.
//
// Returns an error if the deadline elapses before cleanup completes.
func (a *App) Shutdown(ctx context.Context) error {
	a.shutdownOnce.Do(func() {
		if a.shutdownDone == nil {
			a.shutdownDone = make(chan struct{})
		}
		go func() {
			defer close(a.shutdownDone)
			if a.eventHub != nil {
				a.eventHub.Close()
			}
			if a.raftShutdown != nil {
				a.raftShutdown()
			}
		}()
	})
	select {
	case <-a.shutdownDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// closeOnError releases cluster-level resources when [New] aborts mid-build.
func closeOnError(raftShutdown func(), hub *event.Hub) {
	if hub != nil {
		hub.Close()
	}
	if raftShutdown != nil {
		raftShutdown()
	}
}
