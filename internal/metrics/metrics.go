package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/soltiHQ/control-plane/internal/buildinfo"
)

// The values of the rpc label of podium_agent_requests_total: the call of the
// agent service an agent made.
const (
	RPCPoll       = "poll"
	RPCReport     = "report"
	RPCUploadLogs = "upload_logs"
)

// The values of the outcome label of podium_agent_requests_total: how an agent's
// call ended, on the node that decided it.
const (
	// AgentOK is a call of an agent that podium knew, served.
	AgentOK = "ok"
	// AgentEnrolled is a poll that added a new agent.
	AgentEnrolled = "enrolled"
	// AgentUnauthenticated is a missing or wrong token.
	AgentUnauthenticated = "unauthenticated"
	// AgentRefused is a first contact whose token the enrollment secret does not derive.
	AgentRefused = "refused"
	// AgentInvalid is a request that fails validation, the size caps and the token
	// length included.
	AgentInvalid = "invalid"
	// AgentRateLimited is a call that the budget of its agent, the limit on token
	// failures, or the leader's log ingest rate refused.
	AgentRateLimited = "rate_limited"
	// AgentUnavailable is a call that this node could not serve: it does not lead,
	// no leader is known or reachable, the store failed or was not ready, or the
	// agent of a report or a log upload has no row.
	AgentUnavailable = "unavailable"
)

// The values of the server label of podium_forwarded_writes_total: the listener
// a forwarded write came in on.
const (
	ServerUI   = "ui"
	ServerGRPC = "grpc"
)

// The values of the outcome label of podium_logins_total.
const (
	LoginOK      = "ok"
	LoginFailed  = "failed"
	LoginLimited = "limited"
)

// commitBuckets are the buckets of podium_store_commit_duration_seconds, from
// 0.5 ms to 1 s: a commit syncs a disk, or a quorum.
var commitBuckets = []float64{.0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1}

// Metrics is the registry of podium and the instruments that record into it.
type Metrics struct {
	reg *prometheus.Registry

	httpRequests  *prometheus.CounterVec
	httpDuration  *prometheus.HistogramVec
	grpcRequests  *prometheus.CounterVec
	grpcDuration  *prometheus.HistogramVec
	agentRequests *prometheus.CounterVec
	agentLogBytes prometheus.Counter
	logins        *prometheus.CounterVec
	storeCommit   *prometheus.HistogramVec
	forwarded     *prometheus.CounterVec
	// renewals and losses are the database mode's, registered by Database.
	renewals, losses prometheus.Counter
}

// New returns the metrics of a podium whose build is info, with the Go and process
// collectors registered.
func New(info buildinfo.Info) *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "podium_http_requests_total",
			Help: "HTTP requests by listener (ui), matched mux route (other when none), method and status code.",
		}, []string{"server", "route", "method", "code"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "podium_http_request_duration_seconds",
			Help:    "HTTP request duration by listener, matched mux route and method; streams are not timed.",
			Buckets: prometheus.DefBuckets,
		}, []string{"server", "route", "method"}),
		grpcRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "podium_grpc_requests_total",
			Help: "gRPC calls by full method and status code.",
		}, []string{"method", "code"}),
		grpcDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "podium_grpc_request_duration_seconds",
			Help:    "Unary gRPC call duration by full method; streams are not timed.",
			Buckets: prometheus.DefBuckets,
		}, []string{"method"}),
		agentRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "podium_agent_requests_total",
			Help: "Calls of the agent service whose outcome this node decided, by call (poll, report or upload_logs) and outcome.",
		}, []string{"rpc", "outcome"}),
		agentLogBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "podium_agent_log_bytes_total",
			Help: "Bytes of task log records this node took in from agents and stored, a record's line and 64 each, records sent again included.",
		}),
		logins: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "podium_logins_total",
			Help: "UI login attempts by outcome.",
		}, []string{"outcome"}),
		storeCommit: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "podium_store_commit_duration_seconds",
			Help:    "Duration of a store commit by backend: the raft apply on the leader.",
			Buckets: commitBuckets,
		}, []string{"backend"}),
		forwarded: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "podium_forwarded_writes_total",
			Help: "Writes this node sent to the leader, by the listener they came in on (ui or grpc), whatever the leader answered, a leader it could not reach included.",
		}, []string{"server"}),
		renewals: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "podium_database_lease_renewals_total",
			Help: "Renewals of the database lease that landed, on the replica that holds it.",
		}),
		losses: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "podium_database_lease_losses_total",
			Help: "Terms of this replica that ended before its stop: no renewal landed within two thirds of the lease, or a renewal or a write found the lease moved.",
		}),
	}
	commit := info.Commit
	if commit == "" {
		commit = "unknown"
	}
	build := prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "podium_build_info",
		Help:        "The build of this podium: its version, commit and Go toolchain; the value is 1.",
		ConstLabels: prometheus.Labels{"version": info.Version, "commit": commit, "goversion": info.GoVersion},
	})
	build.Set(1)
	m.reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		build,
		m.httpRequests, m.httpDuration, m.grpcRequests, m.grpcDuration,
		m.agentRequests, m.agentLogBytes, m.logins, m.storeCommit, m.forwarded,
	)
	// The series that are known in advance exist from the start, at zero, so that
	// a rate over them has a first sample and an alert can name them. Only a poll
	// enrolls.
	for _, rpc := range []string{RPCPoll, RPCReport, RPCUploadLogs} {
		for _, outcome := range []string{AgentOK, AgentEnrolled, AgentUnauthenticated, AgentRefused, AgentInvalid, AgentRateLimited, AgentUnavailable} {
			if outcome == AgentEnrolled && rpc != RPCPoll {
				continue
			}
			m.agentRequests.WithLabelValues(rpc, outcome)
		}
	}
	for _, outcome := range []string{LoginOK, LoginFailed, LoginLimited} {
		m.logins.WithLabelValues(outcome)
	}
	for _, server := range []string{ServerUI, ServerGRPC} {
		m.forwarded.WithLabelValues(server)
	}
	return m
}

// Handler serves the exposition of the registry. A collector that fails leaves
// its own metrics out and not the others.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError})
}

// Register adds c to the registry, which a raft node uses for the metrics it
// reads at scrape. It panics when c cannot be registered, as that is a bug of
// the build.
func (m *Metrics) Register(c prometheus.Collector) {
	if m == nil {
		return
	}
	m.reg.MustRegister(c)
}

// AgentRequest counts a call rpc of an agent that ended with outcome.
func (m *Metrics) AgentRequest(rpc, outcome string) {
	if m == nil {
		return
	}
	m.agentRequests.WithLabelValues(rpc, outcome).Inc()
}

// AgentLogBytes counts n bytes of task log records taken in from agents.
func (m *Metrics) AgentLogBytes(n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.agentLogBytes.Add(float64(n))
}

// Login counts a login attempt that ended with outcome.
func (m *Metrics) Login(outcome string) {
	if m == nil {
		return
	}
	m.logins.WithLabelValues(outcome).Inc()
}

// StoreCommit returns what records the duration of a commit of backend, "raft".
func (m *Metrics) StoreCommit(backend string) func(time.Duration) {
	if m == nil {
		return func(time.Duration) {}
	}
	h := m.storeCommit.WithLabelValues(backend)
	return func(d time.Duration) { h.Observe(d.Seconds()) }
}

// StoreFailed registers podium_store_failed, which is 1 at a scrape where failed
// returns true and 0 otherwise.
func (m *Metrics) StoreFailed(failed func() bool) {
	if m == nil {
		return
	}
	m.reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "podium_store_failed",
		Help: "1 while the store has failed and serves nothing, as /readyz reports it, otherwise 0.",
	}, func() float64 {
		if failed() {
			return 1
		}
		return 0
	}))
}

// Forwarded counts a write that this node sent to the leader, which came in on
// the listener server, ServerUI or ServerGRPC.
func (m *Metrics) Forwarded(server string) {
	if m == nil {
		return
	}
	m.forwarded.WithLabelValues(server).Inc()
}
