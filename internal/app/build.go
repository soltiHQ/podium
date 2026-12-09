package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/internal/auth"
	"github.com/soltiHQ/control-plane/internal/auth/kit"
	"github.com/soltiHQ/control-plane/internal/bootstrap"
	"github.com/soltiHQ/control-plane/internal/changefeed"
	"github.com/soltiHQ/control-plane/internal/cluster"
	"github.com/soltiHQ/control-plane/internal/cluster/database"
	"github.com/soltiHQ/control-plane/internal/cluster/discovery"
	"github.com/soltiHQ/control-plane/internal/cluster/memory"
	"github.com/soltiHQ/control-plane/internal/config"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/handler"
	"github.com/soltiHQ/control-plane/internal/metrics"
	raftpkg "github.com/soltiHQ/control-plane/internal/raft"
	"github.com/soltiHQ/control-plane/internal/server"
	"github.com/soltiHQ/control-plane/internal/server/runner/base"
	"github.com/soltiHQ/control-plane/internal/service/access"
	"github.com/soltiHQ/control-plane/internal/service/agent"
	clustersvc "github.com/soltiHQ/control-plane/internal/service/cluster"
	"github.com/soltiHQ/control-plane/internal/service/credential"
	"github.com/soltiHQ/control-plane/internal/service/desired"
	"github.com/soltiHQ/control-plane/internal/service/history"
	"github.com/soltiHQ/control-plane/internal/service/logs"
	"github.com/soltiHQ/control-plane/internal/service/report"
	"github.com/soltiHQ/control-plane/internal/service/role"
	"github.com/soltiHQ/control-plane/internal/service/session"
	"github.com/soltiHQ/control-plane/internal/service/spec"
	"github.com/soltiHQ/control-plane/internal/service/user"
	"github.com/soltiHQ/control-plane/internal/service/workload"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
	"github.com/soltiHQ/control-plane/internal/transport/clientip"
	"github.com/soltiHQ/control-plane/internal/transport/grpc/interceptor"
	"github.com/soltiHQ/control-plane/internal/transport/http/middleware"
	"github.com/soltiHQ/control-plane/internal/transport/http/responder"
	"github.com/soltiHQ/control-plane/internal/transport/http/route"
	"github.com/soltiHQ/control-plane/internal/uikit/routepath"
)

// services groups all domain services constructed at startup.
type services struct {
	credential *credential.Service
	history    *history.Service
	logs       *logs.Service
	desired    *desired.Service
	report     *report.Service
	session    *session.Service
	access     *access.Service
	agent      *agent.Service
	workload   *workload.Service
	spec       *spec.Service
	user       *user.Service
	role       *role.Service
	// cluster is the membership service of a raft node, nil in memory.
	cluster *clustersvc.Service
}

// initServices constructs the domain services. passwordCost is the bcrypt cost
// of the passwords the credential service stores. cfg.AgentAuth gives the agent
// service the enrollment secret that closes enrollment to unknown agent IDs and
// that derived credentials derive from, and tells it when agent auth is off;
// cfg.Lifecycle the interval within which an agent polls. cfg.History bounds the
// archive and the task logs. The report service tells hub what reports change.
func initServices(store storage.Storage, authModel *kit.Auth, hub *event.Hub, cfg config.Config, logger zerolog.Logger, passwordCost int) (services, error) {
	historySVC, err := history.New(store, cfg.History.Archive)
	if err != nil {
		return services{}, err
	}
	if err := cfg.History.Logs.Validate(); err != nil {
		return services{}, err
	}
	agentOpts := []agent.Option{agent.WithEnrollSecret(cfg.AgentAuth.EnrollSecret), agent.WithHeartbeat(cfg.Lifecycle.Heartbeat())}
	if !cfg.AgentAuth.Require {
		agentOpts = append(agentOpts, agent.WithAuthDisabled())
	}
	workloadSVC := workload.New(store, logger)
	return services{
		history:    historySVC,
		logs:       logs.New(store, cfg.History.Logs, time.Now),
		desired:    desired.New(store, logger),
		report:     report.New(store, historySVC, hub, logger),
		access:     access.New(authModel, store, logger),
		credential: credential.New(store, logger, passwordCost),
		session:    session.New(store, logger),
		agent:      agent.New(store, logger, agentOpts...),
		workload:   workloadSVC,
		spec:       spec.New(store, logger),
		role:       role.New(store, logger),
		user:       user.New(store, logger),
	}, nil
}

// hubOptions are the options of the event hub that cfg asks for. A zero
// events.coalesce keeps the default window, so the hub is never silently left
// without one.
func hubOptions(cfg config.Config) []event.Option {
	return []event.Option{event.WithCoalesce(cfg.Events.WithDefaults().Coalesce)}
}

// clusterOptions are what buildCluster builds with besides its configuration.
type clusterOptions struct {
	// hub are the options of the event hub.
	hub []event.Option
	// digests are the digests of the settings every replica must share, which a
	// raft node answers its peers' configuration requests with and checks
	// against its leader's; nil leaves a raft node without either.
	digests *cluster.Digests
	// shared are the settings every replica must share, whose digests a replica
	// of the database mode heartbeats into the registry; the zero settings
	// unless set.
	shared cluster.SharedSettings
	// probes, when set, is filled with the hooks of the backend that is built.
	probes *probeHooks
	// metrics, when set, times the commits of the backend and, for a raft node,
	// registers the node's raft metrics, and for the database mode its pools',
	// lease's and events' metrics.
	metrics *metrics.Metrics
	// ctx bounds what buildCluster waits for: the database mode's startup retry
	// ends with it. Background unless set.
	ctx context.Context
	// database are the database mode's intervals.
	database databaseTimings
	// dbHooks, when set, is filled with the database mode's logger and the rest
	// of its startup retry (databaseHooks).
	dbHooks *databaseHooks
	// logSnapshotBytes are the bytes of task log records a raft node appends
	// between two snapshots (raftpkg.Config.LogSnapshotBytes); zero takes no such
	// snapshot.
	logSnapshotBytes int64
	// feed is told the keys of the changes the store commits, on this replica
	// whichever replica wrote them; one of buildCluster's own unless set.
	feed *changefeed.Feed
}

// clusterOption is an option of buildCluster.
type clusterOption func(*clusterOptions)

// withHubOptions configures the event hub with opts, before the Raft node can
// apply the first event to it.
func withHubOptions(opts ...event.Option) clusterOption {
	return func(o *clusterOptions) { o.hub = append(o.hub, opts...) }
}

// withMetrics makes buildCluster record the store commits of the backend it builds
// into m, and register a raft node's own metrics there.
func withMetrics(m *metrics.Metrics) clusterOption {
	return func(o *clusterOptions) { o.metrics = m }
}

// withConfigDigests gives a raft node d, the digests of the settings every
// replica must share (raftpkg.Config.ConfigDigests), which memory ignores.
func withConfigDigests(d cluster.Digests) clusterOption {
	return func(o *clusterOptions) { o.digests = &d }
}

// withSharedSettings gives a replica of the database mode s, the settings every
// replica must share, whose digests it heartbeats into the registry.
func withSharedSettings(s cluster.SharedSettings) clusterOption {
	return func(o *clusterOptions) { o.shared = s }
}

// withStartContext bounds what buildCluster waits for by ctx: the database mode's
// startup retry ends with it.
func withStartContext(ctx context.Context) clusterOption {
	return func(o *clusterOptions) { o.ctx = ctx }
}

// withTimings sets the database mode's intervals.
func withTimings(t databaseTimings) clusterOption {
	return func(o *clusterOptions) { o.database = t }
}

// withDatabaseHooks makes buildCluster fill h in the database mode.
func withDatabaseHooks(h *databaseHooks) clusterOption {
	return func(o *clusterOptions) { o.dbHooks = h }
}

// withLogSnapshotBytes makes a raft node take a snapshot once the task log
// records it appended since the last one exceed n bytes; memory and the
// database mode, which keep no raft log, ignore it.
func withLogSnapshotBytes(n int64) clusterOption {
	return func(o *clusterOptions) { o.logSnapshotBytes = n }
}

// withChangeFeed makes buildCluster tell f the keys of the changes the store
// commits, the feed that the waiters of this replica wait on.
func withChangeFeed(f *changefeed.Feed) clusterOption {
	return func(o *clusterOptions) { o.feed = f }
}

// buildCluster assembles the storage + leadership + event-hub trio declared
// by cfg. In raft mode the hub is also wired to replicate mutations through
// the Raft log, and in the database mode through the database (buildDatabase).
// opts configure the hub, a raft node's configuration digests and the database
// mode's shared settings. Returns the store/leadership/hub the rest of the app
// uses, plus a shutdown function for the storage resources (nil for memory)
// and, in raft mode, the node's cluster administration, which the cluster service
// changes the membership through and which gives the node's configuration check
// (nil in memory and in the database mode). A memory store gets its store meta
// here; on raft and in the database mode the leader creates it (seedingRunner).
// The change feed learns the keys of the store's commits from the in-memory
// store in memory, from the inner store that a raft node's FSM applies every
// command through on every node, and in the database mode from the change
// listener (buildDatabase).
func buildCluster(cfg cluster.Config, logger zerolog.Logger, opts ...clusterOption) (storage.Storage, cluster.Leadership, *event.Hub, func(), *raftpkg.Admin, error) {
	if err := cfg.Validate(); err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("cluster: %w", err)
	}
	o := clusterOptions{ctx: context.Background(), database: defaultDatabaseTimings(), feed: changefeed.New()}
	for _, opt := range opts {
		opt(&o)
	}
	inner := inmemory.New(inmemory.WithSink(o.feed.Notify))
	hub := event.NewHub(logger, o.hub...)
	switch cfg.Backend {
	case "", cluster.BackendMemory:
		logger.Warn().Msg("backend memory: control-plane state will be lost on restart")
		if _, err := storage.EnsureStoreMeta(o.ctx, inner, time.Now()); err != nil {
			return nil, nil, nil, nil, nil, err
		}
		return inner, memory.NewLeadership(), hub, nil, nil, nil
	case cluster.BackendRaft:
		disco, err := discovery.New(cfg.Discovery)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		node := raftNodeConfig(cfg.Raft)
		node.ConfigDigests = o.digests
		node.LogSnapshotBytes = o.logSnapshotBytes
		var raftOpts []raftpkg.Option
		if o.metrics != nil {
			raftOpts = append(raftOpts, raftpkg.WithCommitObserver(o.metrics.StoreCommit("raft")))
		}
		p, err := raftpkg.New(node, inner, hub, disco, logger, raftOpts...)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		o.metrics.Register(p.Collector())
		if o.probes != nil {
			o.probes.leader, o.probes.elected = p.Leadership().CurrentLeader, true
		}
		return p.Store(), p.Leadership(), hub, func() { _ = p.Shutdown() }, p.Admin(), nil
	case cluster.BackendDatabase:
		store, lead, shutdown, err := buildDatabase(cfg.Database, logger, hub, o)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		return store, lead, hub, shutdown, nil, nil
	default:
		return nil, nil, nil, nil, nil, fmt.Errorf("cluster: unknown backend %q", cfg.Backend)
	}
}

// raftNodeConfig is the configuration of the raft node that cfg describes.
func raftNodeConfig(cfg cluster.RaftConfig) raftpkg.Config {
	return raftpkg.Config{
		NodeID:                 cfg.NodeID,
		BindAddr:               cfg.BindAddr,
		AdvertiseAddr:          cfg.AdvertiseAddr,
		DataDir:                cfg.DataDir,
		ElectionTimeout:        msToDuration(cfg.ElectionTimeoutMs),
		HeartbeatTimeout:       msToDuration(cfg.HeartbeatTimeoutMs),
		SnapshotInterval:       cfg.SnapshotInterval,
		SnapshotThreshold:      entries(cfg.SnapshotThreshold),
		TrailingLogs:           entries(cfg.TrailingLogs),
		TLS:                    cfg.TLS,
		AllowInsecureTransport: cfg.AllowInsecureTransport,
		Join:                   cfg.Join,
	}
}

func msToDuration(ms int) time.Duration {
	if ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

// entries converts a number of log entries; zero or less leaves raft.New its own
// default.
func entries(n int) uint64 {
	if n <= 0 {
		return 0
	}
	return uint64(n)
}

// agentCAs reads the bundle of tls.server.client_ca_file, as
// tlsconf.ServerConfig.Build reads it, and fails as Build fails on it, with its
// error: a bundle that cannot be read, or holds no certificate, fails the start
// of a raft node, or of a replica of the database mode, here, before the
// cluster starts. A raft node or a database replica digests what it read
// (sharedSettings). No listener asks agents for a client certificate: the
// agents' gRPC listener serves TLS without one (BuildNoClientAuth).
func agentCAs(cfg config.Config) ([]*x509.Certificate, error) {
	cas, err := cfg.TLS.Server.ClientCAs()
	if err != nil {
		return nil, fmt.Errorf("tls server: client CA: %w", err)
	}
	return cas, nil
}

// sharedSettings are the settings of cfg that every replica of a raft cluster,
// or of the database mode, must share (cluster.SharedSettings), as the replica
// applies them: auth with its
// defaults, trusted_proxies as the client IP resolver parses them, cors with
// the defaults that the CORS middleware fills in, and cas, the bundle of
// tls.server.client_ca_file as agentCAs read it.
// cluster.Fingerprint cannot take cfg itself: config imports cluster.
func sharedSettings(cfg config.Config, cas []*x509.Certificate) (cluster.SharedSettings, error) {
	proxies, err := clientip.ParseTrusted(cfg.TrustedProxies)
	if err != nil {
		return cluster.SharedSettings{}, fmt.Errorf("trusted_proxies: %w", err)
	}
	agentCAs := make([][]byte, 0, len(cas))
	for _, ca := range cas {
		agentCAs = append(agentCAs, ca.Raw)
	}
	authCfg := cfg.Auth.WithDefaults()
	return cluster.SharedSettings{
		JWTSecret:        authCfg.JWTSecret,
		CookieSecure:     authCfg.CookieSecure,
		Issuer:           authCfg.Issuer,
		Audience:         authCfg.Audience,
		AgentAuthRequire: cfg.AgentAuth.Require,
		EnrollSecret:     cfg.AgentAuth.EnrollSecret,
		TrustedProxies:   proxies,
		CORS:             cluster.CORSSettings(cfg.CORS.WithDefaults()),
		AgentMTLS:        cas != nil,
		AgentCAs:         agentCAs,
	}, nil
}

// bootstrapOptions tells bootstrap where this node keeps its state, which is
// where a generated administrator password goes: a file in the data directory,
// or the log when the state is explicitly ephemeral; in the database mode,
// which has neither, the password must come from the operator. It also passes
// the password the operator chose.
func bootstrapOptions(cfg config.Config) bootstrap.Options {
	return bootstrap.Options{
		DataDir:          cfg.Cluster.DataDir(),
		Ephemeral:        cfg.Cluster.Ephemeral(),
		PasswordRequired: cfg.Cluster.Backend == cluster.BackendDatabase,
		AdminPassword:    cfg.BootstrapAdminPassword,
	}
}

// seedingRunner is the runner that seeds the shared state on a raft node, or a
// replica of the database mode. At the start of each leadership term of the
// replica, once the term's WaitReady saw every committed write applied (the
// database mode's terms need no wait), it creates the store meta through store
// unless the state holds one (storage.EnsureStoreMeta), then runs the whole
// bootstrap.Run: the built-in roles are reconciled to this replica's
// definitions, and the administrator is seeded only when the user table is
// empty or a first seed stopped halfway, through the store, whose writes only
// the leader makes. It retries a failure while the replica leads, and leaves a
// lost term to the next one (see [base.NewTermTask]). Its log lines go to
// logger, which New makes name the replica (replicaLogger): on raft, the node
// whose line says a password was generated holds the password file.
func seedingRunner(cfg config.Config, logger zerolog.Logger, leadership cluster.Leadership, store storage.Storage, svc services) *base.Runner {
	opts := bootstrapOptions(cfg)
	return base.NewTermTask("bootstrap", leadership, logger, func(ctx context.Context) error {
		if _, err := storage.EnsureStoreMeta(ctx, store, time.Now()); err != nil {
			return err
		}
		return bootstrap.Run(ctx, logger, opts, svc.role, svc.user, svc.credential)
	})
}

// logsRunner is the runner that counts the task logs (logs.Service.Resume) at
// the start of each leadership term of this replica, once the term's state is
// ready: once at start in memory, which always leads, and once per term on a
// raft node or a replica of the database mode, where another replica may have
// written logs while this one did not lead. The logs service refuses to append
// and to prune until it has. A failure is retried while the term lasts (see
// [base.NewTermTask]).
func logsRunner(logger zerolog.Logger, leadership cluster.Leadership, svc *logs.Service) *base.Runner {
	return base.NewTermTask("logs", leadership, logger, svc.Resume)
}

// replicaLogger is logger naming this replica: a raft node by its node_id, a
// replica of the database mode by its random replica_id.
func replicaLogger(cfg config.Config, logger zerolog.Logger, leadership cluster.Leadership) zerolog.Logger {
	if lead, ok := leadership.(*database.Leadership); ok {
		return logger.With().Str("replica_id", lead.ID()).Logger()
	}
	return logger.With().Str("node_id", cfg.Cluster.Raft.NodeID).Logger()
}

// configCheckRunner returns the runner that compares this replica's digests of the
// settings every replica must share with its leader's, at each change of leader,
// and logs a mismatch as raft does (raftpkg.ConfigCheck): a raft node's, which
// fetches the leader's over the raft port, or a replica's of the database mode,
// which reads them from the leader's row of the replica registry; nil in memory,
// and for a raft node without digests.
func configCheckRunner(logger zerolog.Logger, admin *raftpkg.Admin, leadership cluster.Leadership, digests cluster.Digests) server.Runner {
	if admin != nil {
		if check := admin.ConfigCheck(logger); check != nil {
			return check
		}
		return nil
	}
	lead, ok := leadership.(*database.Leadership)
	if !ok {
		return nil
	}
	return raftpkg.NewConfigCheck(lead.ID(), digests, lead.Leader, func(ctx context.Context, id, _ string) (cluster.Digests, error) {
		return lead.Digests(ctx, id)
	}, lead.WatchLeader, logger)
}

// What credentialSweepRunner logs of a sweep (agent.CredentialSweep).
const (
	convertedCredentials = "agent credentials: stored tokens that the enrollment secret derives are now derived credentials: no snapshot or log entry written from now on holds them"
	storedCredentials    = "agent credentials: stored tokens are left, kept raw in podium's state and in its backups: tokens agents chose while no enrollment secret was set, and tokens an earlier secret derived, which stay valid and which that secret still derives; resetting an agent's credential (POST /api/v1/agents/{id}/credential) while an enrollment secret is set moves it to a derived credential"
	otherSecretCreds     = "agent credentials: derived credentials of another enrollment secret than the current one: podium refuses these agents and makes no call to them until the secret they derive from is set again, each is re-provisioned with the token podium agent-token prints for it under the current secret, or its credential is reset (POST /api/v1/agents/{id}/credential), which issues a token derived under the current secret"
	noSecretCreds        = "agent credentials: derived credentials and no enrollment secret is set: podium refuses these agents and makes no call to them until the secret they derive from is set again, or each credential is reset (POST /api/v1/agents/{id}/credential), which issues a stored token"
)

// credentialSweepRunner is the runner that sweeps the agent credentials
// (agent.Service.SweepCredentials) at the start of each leadership term of this
// replica, through Leadership.WhenLeader: once at start in memory, which
// always leads, and once per term on a raft leader, a leader write like any
// other. It converts the stored credentials whose token the enrollment secret
// derives at generation 0, and logs what it found (logCredentialSweep). A
// failure is retried while the term lasts (see [base.NewTermTask]). New runs it
// only while agent auth is required: with agent_auth.require false podium checks
// no token and presents none.
func credentialSweepRunner(logger zerolog.Logger, leadership cluster.Leadership, agents *agent.Service) *base.Runner {
	return base.NewTermTask("agent-credentials", leadership, logger, func(ctx context.Context) error {
		res, err := agents.SweepCredentials(ctx)
		if err != nil {
			return err
		}
		logCredentialSweep(logger, res, agents.EnrollSecretSet())
		return nil
	})
}

// logCredentialSweep logs, with its count, each finding of a sweep: an INFO for
// the stored credentials it converted, a WARN for the stored ones left, whose
// tokens stay in the state and its backups (tokens agents chose without a
// secret, and tokens a former secret derived), and an ERROR for the derived
// ones podium cannot use, which says whether no secret is set (secretSet false)
// or they derive from another one, and every way back. A sweep that found
// nothing logs nothing.
func logCredentialSweep(logger zerolog.Logger, res agent.CredentialSweep, secretSet bool) {
	if res.Converted > 0 {
		logger.Info().Int("converted_credentials", res.Converted).Msg(convertedCredentials)
	}
	if res.Stored > 0 {
		logger.Warn().Int("stored_credentials", res.Stored).Msg(storedCredentials)
	}
	if res.Unusable > 0 {
		msg := otherSecretCreds
		if !secretSet {
			msg = noSecretCreds
		}
		logger.Error().Int("unusable_credentials", res.Unusable).Msg(msg)
	}
}

// buildMainHandler wires the UI and API listener. resolver gives client IPs to
// the login limiter and the stream limiter, and tells the auth and device
// cookies whether the client used HTTPS. The listener has no limit on failed authentication:
// its tokens and session IDs cannot be guessed, and passwords go through the
// login limiter. Cross-origin browser mutations are refused before any route,
// and on a follower before the Leader middleware forwards anything to the
// leader, so a refused request never crosses nodes. A follower forwards writes
// to the leader with forwardTLS, see [leaderOptions]. The cluster routes exist
// only with a cluster service, which a raft node alone has. m counts and times
// every request the listener answers, outside the other middleware, and counts
// the logins and the writes a follower forwards; nil records nothing. The task
// log streams wait on feed, which the store tells of its commits; the API it
// returns ends them (handler.API.Drain).
func buildMainHandler(cfg config.Config, logger zerolog.Logger, svc services, authModel *kit.Auth, eventHub *event.Hub, feed *changefeed.Feed, leadership cluster.Leadership, resolver *clientip.Resolver, forwardTLS *tls.Config, m *metrics.Metrics) (http.Handler, *handler.API) {
	apiOpts := []handler.APIOption{handler.WithCatalog(svc.workload)}
	if svc.cluster != nil {
		apiOpts = append(apiOpts, handler.WithCluster(svc.cluster))
	}
	var (
		secure                 = cookieSecure(cfg.Auth.CookieSecure, resolver)
		streamLimit            = middleware.NewStreamLimiter(streamsPerIP, resolver)
		logAccess, eventAccess = streamChecks(authModel, logger)
		apiHandler             = handler.NewAPI(logger, svc.user, svc.access, svc.session, svc.credential, svc.agent, svc.spec, svc.history, svc.desired, svc.logs, feed, eventHub, streamLimit, logAccess, apiOpts...)
		authMW                 = middleware.Auth(authModel.Verifier, authModel.Session, secure, logger)
		optAuthMW              = middleware.OptionalAuth(authModel.Verifier, authModel.Session, secure, logger)
		uiHandler              = handler.NewUI(logger, svc.access, svc.spec, eventHub, resolver, secure)
		staticHandler          = handler.NewStatic(logger)
		logMW                  = middleware.Logger(logger)
		ridMW                  = middleware.RequestID()
		mux                    = http.NewServeMux()

		permMW = route.PermMW(func(p enum.Permission) route.BaseMW {
			return middleware.RequirePermission(p)
		})
	)
	uiHandler.ObserveLogins(m.Login)
	apiHandler.Routes(mux, authMW, permMW, ridMW, logMW)
	uiHandler.Routes(mux, authMW, optAuthMW, permMW)
	staticHandler.Routes(mux)

	route.HandleFunc(mux, routepath.ApiEventStream, eventHub.SSEHandler(eventAccess), ridMW, logMW, authMW, middleware.StreamLimit(streamLimit))

	// Outermost first: metrics, Recovery, CORS, Negotiate, CrossOrigin, Leader,
	// ReadOnly. CrossOrigin answers through the Responder that Negotiate picks,
	// and runs before Leader. ReadOnly marks the GET and HEAD requests, whose
	// listings a read replica may serve; it wraps Route, as the metrics take the
	// route from the request Route hands to the mux.
	leaderOpts := leaderOptions(addrPort(cfg.HTTP.Addr), cfg.TLS.Server.Enabled(), forwardTLS)
	leaderOpts.Forwarded = func() { m.Forwarded(metrics.ServerUI) }
	// No access log wraps the forwards of this listener: the Leader middleware logs the writes it cannot send.
	leaderOpts.Log = logger
	h := metrics.Route(mux)
	h = middleware.ReadOnly(h)
	h = middleware.Leader(leadership, leaderOpts)(h)
	h = middleware.CrossOrigin(cfg.CORS, logger)(h)
	h = middleware.Negotiate(responder.NewJSON(), responder.NewHTML())(h)
	h = middleware.CORS(cfg.CORS)(h)
	h = middleware.Recovery(logger)(h)
	h = m.HTTP("ui")(h)
	return h, apiHandler
}

// streamsPerIP caps the concurrent long-lived streams of one client IP: the
// event stream and the task log streams.
const streamsPerIP = 10

// streamChecks returns the access re-checks of the two long-lived streams, built
// on the session service Auth uses: the task log stream needs AgentsGet, like
// its route; the event stream needs authentication only, like its route. Each
// stream runs its check every keepalive interval and ends when it fails.
func streamChecks(authModel *kit.Auth, logger zerolog.Logger) (logs, events func(*http.Request) error) {
	return middleware.Recheck(authModel.Session, enum.AgentsGet, logger), middleware.Recheck(authModel.Session, "", logger)
}

// cookieSecure decides whether the auth and device cookies of a response carry
// the Secure attribute: always with auth.cookie_secure "always", otherwise when
// the client used HTTPS, directly or through a trusted proxy.
func cookieSecure(mode string, resolver *clientip.Resolver) func(*http.Request) bool {
	always := mode == auth.CookieSecureAlways
	return func(r *http.Request) bool {
		return always || resolver.HTTPS(r)
	}
}

// warnOpenEnrollment logs who can register agents through the agents' gRPC
// listener. agent_auth.require authenticates enrolled agents only: the first
// request of an unknown agent ID enrolls its token. Besides the network, only an
// enrollment secret (SOLTI_AGENT_AUTH_ENROLL_SECRET) keeps other hosts out of
// enrollment: the listener asks for no client certificate.
func warnOpenEnrollment(logger zerolog.Logger, cfg config.Config) {
	switch {
	case !cfg.AgentAuth.Require:
		logger.Warn().Msg("agent authentication disabled: any host that reaches the agents' gRPC listener can register agents")
	case cfg.AgentAuth.EnrollSecret == "":
		logger.Warn().
			Str("grpc_addr", cfg.GRPC.Addr).
			Msg("agent authentication covers enrolled agents only: the first request of an unknown agent ID enrolls it, so set SOLTI_AGENT_AUTH_ENROLL_SECRET, or keep the agents' gRPC listener reachable only from agent networks")
	}
}

// warnForwarding logs, once at the start of a raft node or of a replica of the
// database mode, backend, that its forwards to the leader run plaintext when
// tls.server is unset: a follower forwards the writes it gets, logins, cookies
// and tokens included, over HTTP and gRPC alike. Memory forwards nothing, and
// New calls it with an elected leader only.
func warnForwarding(logger zerolog.Logger, cfg config.Config, backend cluster.Backend) {
	if cfg.TLS.Server.Enabled() {
		return
	}
	logger.Warn().
		Msg(string(backend) + " forwarding runs plaintext: without tls.server a follower forwards the writes it gets, logins, cookies and tokens included, to the leader over plain HTTP and gRPC; set tls.server on every node, tls.forward.ca_file to the CA of the nodes' server certificates, and tls.forward.server_name to a name every one of them carries when the nodes' addresses change")
}

// outboundTLS builds the client sides of podium's outbound TLS from cfg: client,
// tls.client's configuration, for the calls to agents, and forward, the same
// with tls.forward's CA and server name over it, for the forwards of a follower
// to the leader. Each is nil when nothing configures it: podium then dials
// agents in plaintext, an https:// endpoint aside, and a follower verifies a
// leader that serves TLS against the system roots, for the leader's host.
func outboundTLS(cfg config.Config) (client, forward *tls.Config, err error) {
	if client, err = cfg.TLS.Client.Build(); err != nil {
		return nil, nil, err
	}
	if forward, err = cfg.TLS.Forward.Build(client); err != nil {
		return nil, nil, err
	}
	return client, forward, nil
}

// leaderOptions makes a follower forward writes to port on the leader's host:
// over TLS when tls.server is set (targetTLS), with forwardTLS, the forward
// configuration of outboundTLS, which verifies the leader's certificate against
// tls.forward.ca_file, or tls.client.ca_file without one, for
// tls.forward.server_name, or the leader's host without one, and presents
// tls.client's certificate when it has one.
func leaderOptions(port int, targetTLS bool, forwardTLS *tls.Config) middleware.LeaderOptions {
	return middleware.LeaderOptions{ForwardPort: port, TargetTLS: targetTLS, TLSClientConfig: forwardTLS}
}

// addrPort extracts the port number from a listen address like ":8080" or
// "0.0.0.0:8080". Returns 0 if the address is malformed.
func addrPort(addr string) int {
	i := strings.LastIndex(addr, ":")
	if i < 0 {
		return 0
	}
	n, err := strconv.Atoi(addr[i+1:])
	if err != nil {
		return 0
	}
	return n
}

// maxAgentMessageBytes caps a message of the agents' gRPC listener: a full report
// of hundreds of tasks whose errors run to 32 KiB. The agent API caps its polls
// and uploads below it.
const maxAgentMessageBytes = 64 << 20

// agentWrites are the methods of the agent service that write: a follower sends
// them to the leader (agentForwarder).
var agentWrites = map[string]struct{}{
	agentv1.AgentService_Report_FullMethodName:     {},
	agentv1.AgentService_UploadLogs_FullMethodName: {},
}

// buildGRPCServer wires the agents' gRPC listener, which serves api, the agent
// service, on port. Poll runs on every replica; on a follower, forwarder sends
// Report and UploadLogs to the leader's listener, at the host of the leader's
// raft address and port, which every replica is assumed to serve it on, and a
// write it cannot send answers Unavailable with that address in the x-leader
// hint. It takes messages of up to maxAgentMessageBytes and headers of up to 16
// KiB. m counts and times the calls, first in the chain, counts the writes a
// follower forwards, and each it cannot send as an unavailable call of its
// method.
func buildGRPCServer(logger zerolog.Logger, leadership cluster.Leadership, api agentv1.AgentServiceServer, serverTLS *tls.Config, port int, forwarder *interceptor.Forwarder, m *metrics.Metrics) *grpc.Server {
	isWrite := func(full string) bool { _, ok := agentWrites[full]; return ok }
	leaderOpts := interceptor.LeaderOptions{
		IsWrite: isWrite, Port: port, Forwarder: forwarder,
		Refused:   func(method string) { m.AgentRequest(agentRPC(method), metrics.AgentUnavailable) },
		Forwarded: func() { m.Forwarded(metrics.ServerGRPC) },
	}

	opts := []grpc.ServerOption{
		// Bounded messages, headers, streams, pings and idle connections.
		grpc.MaxRecvMsgSize(maxAgentMessageBytes),
		grpc.MaxHeaderListSize(16 << 10),
		grpc.MaxConcurrentStreams(256),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second}),
		grpc.KeepaliveParams(keepalive.ServerParameters{MaxConnectionIdle: 5 * time.Minute}),
		grpc.ChainUnaryInterceptor(
			m.UnaryInterceptor(),
			interceptor.UnaryRecovery(logger),
			interceptor.UnaryRequestID(),
			interceptor.UnaryLogger(logger),
			interceptor.UnaryLeader(leadership, leaderOpts),
		),
		grpc.ChainStreamInterceptor(
			m.StreamInterceptor(),
			interceptor.StreamRecovery(logger),
			interceptor.StreamRequestID(),
			interceptor.StreamLogger(logger),
			interceptor.StreamLeader(leadership, leaderOpts),
		),
	}
	if serverTLS != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(serverTLS)))
	}
	srv := grpc.NewServer(opts...)
	agentv1.RegisterAgentServiceServer(srv, api)
	return srv
}

// agentRPC is the rpc label of a write of the agent service, by its full
// method.
func agentRPC(method string) string {
	if method == agentv1.AgentService_UploadLogs_FullMethodName {
		return metrics.RPCUploadLogs
	}
	return metrics.RPCReport
}

// agentForwarder returns the forwarder of a follower's writes of the agent
// service, and of the heartbeats of its polls (handler.AgentAPI), with an
// elected leader, in raft mode and in the database mode; nil in memory. It sends
// a call through the generated client, over TLS with forwardTLS, the forward
// configuration of outboundTLS, when the gRPC listener serves TLS (tls.server),
// as the HTTP listeners forward their writes. The caller closes it.
func agentForwarder(cfg config.Config, leadership cluster.Leadership, forwardTLS *tls.Config) *interceptor.Forwarder {
	if _, elected := leadership.(cluster.Membership); !elected {
		return nil
	}
	return interceptor.NewForwarder(cfg.TLS.Server.Enabled(), forwardTLS, map[string]interceptor.ForwardFunc{
		agentv1.AgentService_Report_FullMethodName:     forwardReport,
		agentv1.AgentService_UploadLogs_FullMethodName: forwardUploadLogs,
	})
}

// forwardReport forwards a Report with the generated client.
func forwardReport(ctx context.Context, conn grpc.ClientConnInterface, req any, opts ...grpc.CallOption) (any, error) {
	in, ok := req.(*agentv1.ReportRequest)
	if !ok {
		return nil, fmt.Errorf("forward report: the request is a %T", req)
	}
	return agentv1.NewAgentServiceClient(conn).Report(ctx, in, opts...)
}

// forwardUploadLogs forwards an UploadLogs with the generated client.
func forwardUploadLogs(ctx context.Context, conn grpc.ClientConnInterface, req any, opts ...grpc.CallOption) (any, error) {
	in, ok := req.(*agentv1.UploadLogsRequest)
	if !ok {
		return nil, fmt.Errorf("forward logs: the request is a %T", req)
	}
	return agentv1.NewAgentServiceClient(conn).UploadLogs(ctx, in, opts...)
}

// clientResolver returns the client IP resolver of cfg, which trusts the
// forwarding headers of trusted_proxies, and with an elected leader, where a
// follower forwards writes to the leader, of the hosts of the members as well
// (raftHosts): the current raft configuration's, or the database mode's
// registry's. Those hosts' names are looked up until the returned function, nil
// in memory, closes them.
func clientResolver(cfg config.Config, leadership cluster.Leadership) (*clientip.Resolver, func(), error) {
	membership, raft := leadership.(cluster.Membership)
	if !raft {
		resolver, err := clientip.New(cfg.TrustedProxies)
		return resolver, nil, err
	}
	hosts := clientip.NewHosts(raftHosts(membership))
	resolver, err := clientip.New(cfg.TrustedProxies, clientip.TrustHosts(hosts))
	if err != nil {
		hosts.Close()
		return nil, nil, err
	}
	return resolver, hosts.Close, nil
}

// raftHosts lists the hosts of the members of membership, as written: the host
// of each member's raft address, or of each replica's advertise address in the
// database mode.
func raftHosts(membership cluster.Membership) func() []string {
	return func() []string {
		members := membership.Members()
		hosts := make([]string, 0, len(members))
		for _, m := range members {
			if host, _, err := net.SplitHostPort(m.Address); err == nil && host != "" {
				hosts = append(hosts, host)
			}
		}
		return hosts
	}
}

// before returns a function that runs first, then then; either may be nil, and
// so is the result when both are.
func before(first, then func()) func() {
	switch {
	case first == nil:
		return then
	case then == nil:
		return first
	}
	return func() {
		first()
		then()
	}
}
