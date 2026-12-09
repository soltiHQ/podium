package handler

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/auth/ratelimit"
	"github.com/soltiHQ/control-plane/internal/buildinfo"
	"github.com/soltiHQ/control-plane/internal/changefeed"
	"github.com/soltiHQ/control-plane/internal/cluster"
	"github.com/soltiHQ/control-plane/internal/cluster/database"
	"github.com/soltiHQ/control-plane/internal/cluster/discovery"
	"github.com/soltiHQ/control-plane/internal/cluster/memory"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/metrics"
	"github.com/soltiHQ/control-plane/internal/raft"
	"github.com/soltiHQ/control-plane/internal/service/agent"
	"github.com/soltiHQ/control-plane/internal/service/desired"
	"github.com/soltiHQ/control-plane/internal/service/history"
	"github.com/soltiHQ/control-plane/internal/service/logs"
	"github.com/soltiHQ/control-plane/internal/service/report"
	"github.com/soltiHQ/control-plane/internal/service/spec"
	"github.com/soltiHQ/control-plane/internal/service/workload"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
	"github.com/soltiHQ/control-plane/internal/storage/sqlstore"
	"github.com/soltiHQ/control-plane/internal/storage/sqlstore/pgtest"
	"github.com/soltiHQ/control-plane/internal/transport/grpc/interceptor"
	"github.com/soltiHQ/control-plane/internal/workloadschema"
)

// The tests of the agent API serve it in process, over bufconn, behind the
// interceptors that route writes, on a store of one replica of each mode:
// memory, a one-node raft cluster, and Postgres through pgtest, which skips
// without a server. Each store tells a change feed of its commits, as the app
// wires it, and the API waits on that feed.

// agentSchema is the workload schema the fixture's agents declare, and
// agentFingerprint its fingerprint.
var (
	agentSchema      = []byte(`{"type":"object"}`)
	agentFingerprint = mustFingerprint(agentSchema)
)

func mustFingerprint(schema []byte) string {
	fp, err := workloadschema.Fingerprint(schema)
	if err != nil {
		panic(err)
	}
	return fp
}

// agentBackend opens the store of one replica of a mode, telling feed of its
// commits, with the replica's leadership and the hub its events go to.
type agentBackend struct {
	name string
	open func(t *testing.T, feed *changefeed.Feed) (storage.Storage, cluster.Leadership, *event.Hub)
}

var agentBackends = []agentBackend{
	{"memory", openMemoryReplica},
	{"raft", openRaftReplica},
	{"database", openDatabaseReplica},
}

func openMemoryReplica(t *testing.T, feed *changefeed.Feed) (storage.Storage, cluster.Leadership, *event.Hub) {
	t.Helper()
	hub := event.NewHub(zerolog.Nop())
	t.Cleanup(hub.Close)
	return inmemory.New(inmemory.WithSink(feed.Notify)), memory.NewLeadership(), hub
}

func openRaftReplica(t *testing.T, feed *changefeed.Feed) (storage.Storage, cluster.Leadership, *event.Hub) {
	t.Helper()
	hub := event.NewHub(zerolog.Nop())
	t.Cleanup(hub.Close)
	p, err := raft.New(raft.Config{
		NodeID:                 "agentapi",
		BindAddr:               "127.0.0.1:0",
		DataDir:                filepath.Join(t.TempDir(), "raft"),
		ElectionTimeout:        50 * time.Millisecond,
		HeartbeatTimeout:       50 * time.Millisecond,
		AllowInsecureTransport: true,
	}, inmemory.New(inmemory.WithSink(feed.Notify)), hub, discovery.NewStatic([]cluster.Peer{{ID: "agentapi", Address: "127.0.0.1:0"}}), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown() })
	for deadline := time.Now().Add(10 * time.Second); !p.Leadership().AmLeader(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the raft node did not lead within ten seconds")
		}
	}
	if err := cluster.AwaitLeaderReady(t.Context(), p.Leadership()); err != nil {
		t.Fatal(err)
	}
	return p.Store(), p.Leadership(), hub
}

func openDatabaseReplica(t *testing.T, feed *changefeed.Feed) (storage.Storage, cluster.Leadership, *event.Hub) {
	t.Helper()
	url := pgtest.NewDatabase(t)
	db := pgtest.Open(t, url)
	if err := sqlstore.Migrate(t.Context(), db, sqlstore.Postgres{}); err != nil {
		t.Fatal(err)
	}
	store, err := sqlstore.Open(t.Context(), sqlstore.Options{Primary: db, Dialect: sqlstore.Postgres{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		database.NewChangeListener(url, feed, zerolog.Nop()).Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	// The listener listens once a notification it was sent wakes the feed.
	for deadline := time.Now().Add(10 * time.Second); ; {
		w := feed.Watch("probe")
		if _, err := db.ExecContext(t.Context(), "SELECT pg_notify($1, 'probe')", sqlstore.ChangesChannel); err != nil {
			t.Fatal(err)
		}
		if w.Wait(t.Context(), 100*time.Millisecond) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the change listener did not listen within ten seconds")
		}
	}
	hub := event.NewHub(zerolog.Nop())
	t.Cleanup(hub.Close)
	return store, memory.NewLeadership(), hub
}

// apiOptions change what newAgentAPI builds.
type apiOptions struct {
	// noStoreMeta leaves the store without its store meta.
	noStoreMeta bool
	// logs bounds the task logs; the zero value keeps the defaults.
	logs logs.Config
	// pollWait replaces PollWait when set.
	pollWait time.Duration
	// clock replaces the clock of the buckets and of the logs when set.
	clock func() time.Time
	// leadership replaces the replica's: a follower's, for one.
	leadership cluster.Leadership
	// leaderPort is the gRPC port of the leader that a follower sends the
	// heartbeat of a poll to, at the host of its leadership's leader: the API
	// gets a forwarder, and its listener the port. Zero gives neither.
	leaderPort int
	// enrollSecret is the agent service's enrollment secret, none when empty.
	enrollSecret string
}

// agentAPIFixture is the agent API of one replica, served, with the services and
// the store under it.
type agentAPIFixture struct {
	store   storage.Storage
	feed    *changefeed.Feed
	agents  *agent.Service
	desired *desired.Service
	specs   *spec.Service
	logs    *logs.Service
	hub     *event.Hub
	metrics *metrics.Metrics
	api     *AgentAPI
	client  agentv1.AgentServiceClient
}

func newAgentAPI(t *testing.T, backend agentBackend, opts apiOptions) *agentAPIFixture {
	t.Helper()
	ctx := context.Background()
	feed := changefeed.New()
	store, leadership, hub := backend.open(t, feed)
	if !opts.noStoreMeta {
		if _, err := storage.EnsureStoreMeta(ctx, store, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if opts.leadership != nil {
		leadership = opts.leadership
	}
	hist, err := history.New(store, history.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	logsClock := time.Now
	if opts.clock != nil {
		logsClock = opts.clock
	}
	logSVC := logs.New(store, opts.logs, logsClock)
	if err := logSVC.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	var agentOpts []agent.Option
	if opts.enrollSecret != "" {
		agentOpts = append(agentOpts, agent.WithEnrollSecret(opts.enrollSecret))
	}
	f := &agentAPIFixture{
		store:   store,
		feed:    feed,
		agents:  agent.New(store, zerolog.Nop(), agentOpts...),
		desired: desired.New(store, zerolog.Nop()),
		specs:   spec.New(store, zerolog.Nop()),
		logs:    logSVC,
		hub:     hub,
		metrics: metrics.New(buildinfo.Info{}),
	}
	limiter := ratelimit.New(ratelimit.Config{MaxAttempts: 5, Window: time.Minute, BlockWindow: time.Minute})
	var forwarder *interceptor.Forwarder
	if opts.leaderPort != 0 {
		forwarder = interceptor.NewForwarder(false, nil, nil)
		t.Cleanup(func() { _ = forwarder.Close() })
	}
	f.api = NewAgentAPI(zerolog.Nop(), f.agents, f.desired, report.New(store, hist, hub, zerolog.Nop()), logSVC, feed,
		workload.New(store, zerolog.Nop()), leadership, forwarder, limiter, nil, true)
	f.api.UseHub(hub)
	f.api.Observe(f.metrics)
	if f.api.pollWait != PollWait {
		t.Fatalf("NewAgentAPI waits %s, want PollWait", f.api.pollWait)
	}
	if opts.pollWait > 0 {
		f.api.pollWait = opts.pollWait
	}
	if opts.clock != nil {
		f.api.clock = opts.clock
	}

	lis := bufconn.Listen(1 << 20)
	writes := func(method string) bool {
		return method == agentv1.AgentService_Report_FullMethodName || method == agentv1.AgentService_UploadLogs_FullMethodName
	}
	srv := grpc.NewServer(grpc.MaxRecvMsgSize(64<<20), grpc.ChainUnaryInterceptor(
		interceptor.UnaryRequestID(),
		interceptor.UnaryLeader(leadership, interceptor.LeaderOptions{IsWrite: writes, Port: opts.leaderPort}),
	))
	agentv1.RegisterAgentServiceServer(srv, f.api)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20), grpc.MaxCallSendMsgSize(64<<20)),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	f.client = agentv1.NewAgentServiceClient(conn)
	return f
}

// eachBackend runs test on the agent API of a replica of each mode.
func eachBackend(t *testing.T, opts apiOptions, test func(t *testing.T, f *agentAPIFixture)) {
	for _, b := range agentBackends {
		t.Run(b.name, func(t *testing.T) { test(t, newAgentAPI(t, b, opts)) })
	}
}

// memoryAPI is the agent API of a memory replica.
func memoryAPI(t *testing.T, opts apiOptions) *agentAPIFixture {
	t.Helper()
	return newAgentAPI(t, agentBackends[0], opts)
}

// as is a context whose calls carry the bearer token of the agent id, token-<id>.
func as(id string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer token-"+id)
}

// pollOf is the poll of the agent id, which applied revision of the store
// storeID, and declares a runner of the fixture's workload and schema.
func pollOf(id, storeID string, revision uint64) *agentv1.PollRequest {
	return &agentv1.PollRequest{
		Id: id, Name: "Agent " + id, UptimeSeconds: 5, Os: "linux", Arch: "arm64", Platform: "linux",
		Capabilities: &agentv1.AgentCapabilities{Runners: []*agentv1.RunnerCapability{{
			Name:      "runner",
			Workloads: []*agentv1.WorkloadType{{ApiVersion: "solti.io/v1", Kind: "Container", SchemaFingerprint: agentFingerprint}},
		}}},
		StoreId: storeID, AppliedRevision: revision,
	}
}

// poll polls as the agent id, and fails the test when the poll fails.
func (f *agentAPIFixture) poll(t *testing.T, id, storeID string, revision uint64) *agentv1.PollResponse {
	t.Helper()
	resp, err := f.client.Poll(as(id), pollOf(id, storeID, revision))
	if err != nil {
		t.Fatalf("Poll of %s: %v", id, err)
	}
	return resp
}

// deploy stores the spec id, which targets the agents ids and runs the
// fixture's workload, deploys it, and returns its task name.
func (f *agentAPIFixture) deploy(t *testing.T, id string, ids ...string) string {
	t.Helper()
	ctx := context.Background()
	ts, err := model.NewSpec(id, "Spec "+id, "slot-"+id)
	if err != nil {
		t.Fatal(err)
	}
	ts.SetTargets(ids)
	ts.SetWorkload(model.Workload{APIVersion: "solti.io/v1", Kind: "Container", SchemaFingerprint: agentFingerprint, Body: map[string]any{"image": "busybox"}})
	if err := f.store.UpsertSpec(ctx, ts); err != nil {
		t.Fatal(err)
	}
	if err := f.specs.Deploy(ctx, id, nil); err != nil {
		t.Fatalf("Deploy %s: %v", id, err)
	}
	return wire.TaskNameForSpec(id)
}

// requests is the value of podium_agent_requests_total of rpc and outcome.
func (f *agentAPIFixture) requests(t *testing.T, rpc, outcome string) float64 {
	t.Helper()
	return f.series(t, `podium_agent_requests_total{outcome="`+outcome+`",rpc="`+rpc+`"}`)
}

// series is the value of the sample series of the fixture's metrics, 0 when it
// has none.
func (f *agentAPIFixture) series(t *testing.T, series string) float64 {
	t.Helper()
	w := httptest.NewRecorder()
	f.metrics.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if rest, ok := strings.CutPrefix(line, series+" "); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
	}
	return 0
}

// retryAfter returns the RetryInfo delay of err, and whether it carries one.
func retryAfter(err error) (time.Duration, bool) {
	for _, detail := range grpcstatus.Convert(err).Details() {
		if info, ok := detail.(*errdetails.RetryInfo); ok {
			return info.GetRetryDelay().AsDuration(), true
		}
	}
	return 0, false
}

// unavailableWithRetry fails the test unless err is Unavailable with a
// RetryInfo of two seconds.
func unavailableWithRetry(t *testing.T, what string, err error) {
	t.Helper()
	if grpcstatus.Code(err) != codes.Unavailable {
		t.Fatalf("%s: %v, want Unavailable", what, err)
	}
	if delay, ok := retryAfter(err); !ok || delay != 2*time.Second {
		t.Fatalf("%s: RetryInfo %v (%v), want 2s", what, delay, ok)
	}
}

// A new agent ID that presents a token enrolls with its first poll, which
// registers the agent at the store's next revision and answers at once with
// the store's ID, that revision and the desired state, the store being new to
// the agent. The poll counts as an enrollment, and the next one as a poll of a
// known agent.
func TestPollEnrollsAndReturnsDesired(t *testing.T) {
	eachBackend(t, apiOptions{pollWait: 200 * time.Millisecond}, func(t *testing.T, f *agentAPIFixture) {
		ctx := context.Background()
		meta, err := f.store.GetStoreMeta(ctx)
		if err != nil {
			t.Fatal(err)
		}
		resp := f.poll(t, "agent-1", "", 0)
		a, err := f.store.GetAgent(ctx, "agent-1")
		if err != nil {
			t.Fatalf("the enrolled agent's row: %v", err)
		}
		if resp.GetStoreId() != meta.ID() || resp.GetRevision() == 0 || resp.GetRevision() != a.Revision() || resp.GetDesired() == nil {
			t.Fatalf("Poll = %v, want store %s, the agent's revision %d and a desired state", resp, meta.ID(), a.Revision())
		}
		if a.Name() != "Agent agent-1" || len(a.Capabilities()) != 1 || a.Capabilities()[0].Workloads[0].SchemaFingerprint != agentFingerprint {
			t.Fatalf("the stored agent %s with capabilities %v, want what the poll declared", a.Name(), a.Capabilities())
		}
		if got := f.requests(t, metrics.RPCPoll, metrics.AgentEnrolled); got != 1 {
			t.Fatalf("enrolled polls: %v, want 1", got)
		}
		if again := f.poll(t, "agent-1", resp.GetStoreId(), resp.GetRevision()); again.GetDesired() != nil {
			t.Fatalf("a poll at the applied revision got %v, want no desired state", again.GetDesired())
		}
		if got := f.requests(t, metrics.RPCPoll, metrics.AgentOK); got != 1 {
			t.Fatalf("polls of a known agent: %v, want 1", got)
		}
	})
}

// A poll with a wrong token, or with none, is Unauthenticated, and registers
// nothing: no row of the agent. With an enrollment secret, a new ID whose token
// the secret does not derive is refused the same way, and counted as a
// refusal.
func TestPollWrongTokenIsUnauthenticated(t *testing.T) {
	ctx := context.Background()
	f := memoryAPI(t, apiOptions{})
	if err := f.agents.VerifyOrEnrollToken(ctx, "agent-1", "token-agent-1"); err != nil {
		t.Fatal(err)
	}
	wrong := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer another-token")
	for what, call := range map[string]context.Context{"a wrong token": wrong, "no token": ctx} {
		if _, err := f.client.Poll(call, pollOf("agent-1", "", 0)); grpcstatus.Code(err) != codes.Unauthenticated {
			t.Fatalf("Poll with %s: %v, want Unauthenticated", what, err)
		}
	}
	if _, err := f.store.GetAgent(ctx, "agent-1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("an unauthenticated poll stored the agent: %v", err)
	}
	if got := f.requests(t, metrics.RPCPoll, metrics.AgentUnauthenticated); got != 2 {
		t.Fatalf("unauthenticated polls: %v, want 2", got)
	}

	secret := memoryAPI(t, apiOptions{enrollSecret: strings.Repeat("s", 32)})
	if _, err := secret.client.Poll(as("agent-2"), pollOf("agent-2", "", 0)); grpcstatus.Code(err) != codes.Unauthenticated {
		t.Fatalf("Poll with a token the secret does not derive: %v, want Unauthenticated", err)
	}
	if _, err := secret.store.GetAgent(ctx, "agent-2"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("a refused enrollment stored the agent: %v", err)
	}
	if got := secret.requests(t, metrics.RPCPoll, metrics.AgentRefused); got != 1 {
		t.Fatalf("refused polls: %v, want 1", got)
	}
}

// A poll at the revision the agent applied waits for a change of its desired
// state, PollWait at most, 25 seconds, and then answers without one, with the
// store's ID and the revision, which did not move. The test waits a shorter
// PollWait.
func TestPollWaitsAndTimesOutAt25s(t *testing.T) {
	if PollWait != 25*time.Second {
		t.Fatalf("PollWait is %s, want 25s", PollWait)
	}
	const wait = 300 * time.Millisecond
	f := memoryAPI(t, apiOptions{pollWait: wait})
	first := f.poll(t, "agent-1", "", 0)
	start := time.Now()
	resp := f.poll(t, "agent-1", first.GetStoreId(), first.GetRevision())
	took := time.Since(start)
	if resp.GetDesired() != nil || resp.GetStoreId() != first.GetStoreId() || resp.GetRevision() != first.GetRevision() {
		t.Fatalf("the poll that waited answered %v, want the same store and revision and no desired state", resp)
	}
	if took < wait || took > wait+time.Second {
		t.Fatalf("the poll answered after %s, want PollWait, %s", took, wait)
	}
}

// A change of the agent's desired state ends the wait of its poll at once: a
// deploy to the agent while it waits answers the poll within a second, with
// the new revision and the deployed task.
func TestPollReturnsOnRevisionChange(t *testing.T) {
	eachBackend(t, apiOptions{}, func(t *testing.T, f *agentAPIFixture) {
		first := f.poll(t, "agent-1", "", 0)
		type answer struct {
			resp *agentv1.PollResponse
			err  error
			at   time.Time
		}
		answered := make(chan answer, 1)
		go func() {
			resp, err := f.client.Poll(as("agent-1"), pollOf("agent-1", first.GetStoreId(), first.GetRevision()))
			answered <- answer{resp, err, time.Now()}
		}()
		select {
		case a := <-answered:
			t.Fatalf("the poll answered before any change: %v, %v", a.resp, a.err)
		case <-time.After(300 * time.Millisecond):
		}
		deployed := time.Now()
		name := f.deploy(t, "spec-1", "agent-1")
		var a answer
		select {
		case a = <-answered:
		case <-time.After(10 * time.Second):
			t.Fatal("the poll did not answer within 10s of the deploy")
		}
		if a.err != nil {
			t.Fatal(a.err)
		}
		if took := a.at.Sub(deployed); took > time.Second {
			t.Fatalf("the poll answered %s after the deploy, want within a second", took)
		}
		tasks := a.resp.GetDesired().GetTasks()
		if a.resp.GetRevision() <= first.GetRevision() || len(tasks) != 1 || tasks[0].GetManifest().GetMetadata().GetName() != name {
			t.Fatalf("Poll after the deploy = %v, want a later revision with the deployed task %s", a.resp, name)
		}
	})
}

// A replica that lags sends no older desired state: an agent that applied a
// revision above the one this replica holds, from a replica ahead of it, gets
// no desired state until this replica holds a revision above the applied one.
// That is the wait of a poll on a follower (await), once the leader, which
// holds the agent's revision, wrote the heartbeat: on the leader, an applied
// revision above the agent's is one the store issued before it was restored
// from a backup, which the heartbeat moves the store past
// (TestPollAfterARestoreSendsAtOnce).
func TestPollNeverSendsOlderRevision(t *testing.T) {
	const wait = 300 * time.Millisecond
	eachBackend(t, apiOptions{pollWait: wait}, func(t *testing.T, f *agentAPIFixture) {
		ctx := context.Background()
		first := f.poll(t, "agent-1", "", 0)
		applied := first.GetRevision() + 5
		ahead := func() *agentv1.PollResponse {
			t.Helper()
			resp, err := f.api.await(ctx, pollOf("agent-1", first.GetStoreId(), applied), nil, true, f.api.clock().Add(wait))
			if err != nil {
				t.Fatalf("the wait of a poll ahead of the replica: %v", err)
			}
			return resp
		}
		if resp := ahead(); resp.GetDesired() != nil || resp.GetRevision() != first.GetRevision() {
			t.Fatalf("a poll ahead of the replica got %v, want no desired state at the replica's revision %d", resp, first.GetRevision())
		}
		// The replica catches up to the applied revision: still nothing to send.
		for range 5 {
			if err := storage.BumpAgentRevision(ctx, f.store, "agent-1"); err != nil {
				t.Fatal(err)
			}
		}
		if resp := ahead(); resp.GetDesired() != nil || resp.GetRevision() != applied {
			t.Fatalf("a poll at the replica's revision got %v, want no desired state at %d", resp, applied)
		}
		// One above it is sent at once.
		if err := storage.BumpAgentRevision(ctx, f.store, "agent-1"); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if resp := ahead(); resp.GetDesired() == nil || resp.GetRevision() != applied+1 {
			t.Fatalf("a poll below the replica's revision got %v, want the desired state at %d", resp, applied+1)
		}
		if took := time.Since(start); took >= wait {
			t.Fatalf("the desired state above the applied revision came after %s, want at once", took)
		}
	})
}

// A store restored from a backup holds older revisions than those it issued
// before. An agent that applied one of them, above the revision the store
// holds for it, polls with it: the leader's heartbeat moves the store's
// revision past it and gives the agent the next one, so that the poll answers
// at once with the store's desired state, which the agent applies in place of
// the state the restore lost.
func TestPollAfterARestoreSendsAtOnce(t *testing.T) {
	const wait = 2 * time.Second
	eachBackend(t, apiOptions{pollWait: wait}, func(t *testing.T, f *agentAPIFixture) {
		ctx := context.Background()
		first := f.poll(t, "agent-1", "", 0)
		name := f.deploy(t, "spec-1", "agent-1")
		applied := first.GetRevision() + 40
		start := time.Now()
		resp := f.poll(t, "agent-1", first.GetStoreId(), applied)
		if took := time.Since(start); took >= wait {
			t.Fatalf("the poll of a revision the restored store does not hold answered after %s, want at once", took)
		}
		tasks := resp.GetDesired().GetTasks()
		if resp.GetDesired() == nil || resp.GetRevision() != applied+1 || len(tasks) != 1 || tasks[0].GetManifest().GetMetadata().GetName() != name {
			t.Fatalf("Poll after the restore = %v, want the desired state with %s at revision %d", resp, name, applied+1)
		}
		meta, err := f.store.GetStoreMeta(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if meta.Revision() != applied+1 {
			t.Fatalf("the store is at revision %d, want %d, past the applied one", meta.Revision(), applied+1)
		}
	})
}

// A poll of an agent that applied a revision of another store gets this
// store's desired state at once, whatever revision it applied.
func TestPollAfterStoreChangeSendsAtOnce(t *testing.T) {
	eachBackend(t, apiOptions{}, func(t *testing.T, f *agentAPIFixture) {
		first := f.poll(t, "agent-1", "", 0)
		start := time.Now()
		resp := f.poll(t, "agent-1", strings.Repeat("e", 32), first.GetRevision()+100)
		if took := time.Since(start); took > time.Second {
			t.Fatalf("the poll of another store answered after %s, want at once", took)
		}
		if resp.GetDesired() == nil || resp.GetStoreId() != first.GetStoreId() || resp.GetRevision() != first.GetRevision() {
			t.Fatalf("Poll of another store = %v, want this store's desired state at %d", resp, first.GetRevision())
		}
	})
}

// Until the leader creates the store meta, a poll is Unavailable with a
// RetryInfo of two seconds: that of a new agent, whose row needs the store's
// next revision and is not written, and that of a known agent, whose desired
// state names the store.
func TestPollWithoutStoreMetaIsUnavailableWithRetryInfo(t *testing.T) {
	eachBackend(t, apiOptions{noStoreMeta: true}, func(t *testing.T, f *agentAPIFixture) {
		ctx := context.Background()
		_, err := f.client.Poll(as("agent-new"), pollOf("agent-new", "", 0))
		unavailableWithRetry(t, "Poll of a new agent", err)
		if _, err := f.store.GetAgent(ctx, "agent-new"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("the refused poll stored the agent: %v", err)
		}
		known, err := model.NewAgent("agent-known", "known")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.UpsertAgent(ctx, known); err != nil {
			t.Fatal(err)
		}
		_, err = f.client.Poll(as("agent-known"), pollOf("agent-known", "", 0))
		unavailableWithRetry(t, "Poll of a known agent", err)
	})
}

// reconciledStatus is the status of a task the agent's controller processed
// at generation 1.
func reconciledStatus() *taskv1.TaskStatus {
	return &taskv1.TaskStatus{
		ObservedGeneration: 1, Phase: taskv1.TaskPhase_TASK_PHASE_RUNNING, Attempt: 1,
		Conditions: []*taskv1.TaskCondition{{Type: "Reconciled", Status: taskv1.ConditionStatus_CONDITION_STATUS_TRUE, ObservedGeneration: 1}},
	}
}

// succeeded is the finished first run of the task name, uid uid.
func succeeded(name, uid string) *agentv1.RunReport {
	end, code := int64(2_000), int32(0)
	return &agentv1.RunReport{TaskName: name, TaskUid: uid, Run: &taskv1.TaskRunInfo{
		Generation: 1, Attempt: 1, Phase: taskv1.TaskPhase_TASK_PHASE_SUCCEEDED, StartedAt: 1_000, FinishedAt: &end, ExitCode: &code,
		WorkloadApiVersion: "solti.io/v1", WorkloadKind: "Container",
	}}
}

// A report of the agent's store stores the tasks it reports, marks the
// rollout of a task Synced once the agent applied its revision and processed
// it, archives the finished runs with the rollout's spec, and records the
// revision the agent applied. The same report sent again, as a follower sends
// a write again after a leader handover, changes nothing more.
func TestReportUpdatesTasksRolloutsAndHistory(t *testing.T) {
	eachBackend(t, apiOptions{}, func(t *testing.T, f *agentAPIFixture) {
		ctx := context.Background()
		first := f.poll(t, "agent-1", "", 0)
		name := f.deploy(t, "spec-1", "agent-1")
		resp := f.poll(t, "agent-1", first.GetStoreId(), first.GetRevision())
		report := &agentv1.ReportRequest{
			AgentId: "agent-1", StoreId: resp.GetStoreId(), AppliedRevision: resp.GetRevision(),
			Tasks: []*agentv1.TaskReport{{Name: name, Uid: "uid-1", Generation: 1, Status: reconciledStatus()}},
			Runs:  []*agentv1.RunReport{succeeded(name, "uid-1")},
		}
		for range 2 {
			if _, err := f.client.Report(as("agent-1"), report); err != nil {
				t.Fatalf("Report: %v", err)
			}
		}

		tasks, err := f.store.ListAgentTasks(ctx, "agent-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(tasks) != 1 || tasks[0].Name() != name || tasks[0].UID() != "uid-1" || tasks[0].StoreID() != resp.GetStoreId() {
			t.Fatalf("stored tasks %v, want the reported task of this store", tasks)
		}
		r, err := f.store.GetRollout(ctx, model.RolloutID("spec-1", "agent-1"))
		if err != nil {
			t.Fatal(err)
		}
		if r.Status() != enum.SyncStatusSynced {
			t.Fatalf("rollout %s, want synced", r.Status())
		}
		rows, err := storage.AllExecutions(ctx, f.store, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].SpecID() != "spec-1" || rows[0].SpecName() != "Spec spec-1" || rows[0].AgentName() != "Agent agent-1" || rows[0].Status() != "succeeded" {
			t.Fatalf("archived runs %d, want the one run with its spec", len(rows))
		}
		a, err := f.store.GetAgent(ctx, "agent-1")
		if err != nil {
			t.Fatal(err)
		}
		if a.AppliedRevision() != resp.GetRevision() || a.AppliedStoreID() != resp.GetStoreId() {
			t.Fatalf("agent applied %d of %q, want %d of %q", a.AppliedRevision(), a.AppliedStoreID(), resp.GetRevision(), resp.GetStoreId())
		}
		if got := f.requests(t, metrics.RPCReport, metrics.AgentOK); got != 2 {
			t.Fatalf("reports: %v, want 2", got)
		}
	})
}

// A report of another store, which the agent applied before this store's
// desired state reached it, stores none of what it reports: no task, no
// rollout status, no run.
func TestReportFromAnotherStoreIsIgnored(t *testing.T) {
	f := memoryAPI(t, apiOptions{})
	ctx := context.Background()
	f.poll(t, "agent-1", "", 0)
	name := f.deploy(t, "spec-1", "agent-1")
	_, err := f.client.Report(as("agent-1"), &agentv1.ReportRequest{
		AgentId: "agent-1", StoreId: strings.Repeat("e", 32), AppliedRevision: 99, Full: true,
		Tasks: []*agentv1.TaskReport{{Name: name, Uid: "uid-1", Generation: 1, Status: reconciledStatus()}},
		Runs:  []*agentv1.RunReport{succeeded(name, "uid-1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if tasks, err := f.store.ListAgentTasks(ctx, "agent-1"); err != nil || len(tasks) != 0 {
		t.Fatalf("a report of another store stored tasks %v: %v", tasks, err)
	}
	if r, err := f.store.GetRollout(ctx, model.RolloutID("spec-1", "agent-1")); err != nil || r.Status() != enum.SyncStatusPending {
		t.Fatalf("rollout after a report of another store: %v, %v; want it pending", r, err)
	}
	if rows, err := storage.AllExecutions(ctx, f.store, nil); err != nil || len(rows) != 0 {
		t.Fatalf("a report of another store archived %d runs: %v", len(rows), err)
	}
}

// A full report replaces the tasks of the agent and its orphans: what it does
// not list is gone, the orphans it lists replace those stored, and without
// orphans it ends the purge the desired state asked for.
func TestFullReportReplacesOrphansAndClearsPurge(t *testing.T) {
	f := memoryAPI(t, apiOptions{})
	ctx := context.Background()
	resp := f.poll(t, "agent-1", "", 0)
	other := strings.Repeat("e", 32)
	report := func(tasks []string, orphans ...string) {
		t.Helper()
		r := &agentv1.ReportRequest{AgentId: "agent-1", StoreId: resp.GetStoreId(), AppliedRevision: resp.GetRevision(), Full: true}
		for _, name := range tasks {
			r.Tasks = append(r.Tasks, &agentv1.TaskReport{Name: name, Uid: "uid-" + name, Generation: 1, Status: reconciledStatus()})
		}
		for _, name := range orphans {
			r.Orphans = append(r.Orphans, &agentv1.OrphanTask{Name: name, Uid: "uid-" + name, StoreId: other})
		}
		if _, err := f.client.Report(as("agent-1"), r); err != nil {
			t.Fatalf("Report: %v", err)
		}
	}
	stored := func() map[string]*model.AgentTask {
		t.Helper()
		list, err := f.store.ListAgentTasks(ctx, "agent-1")
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]*model.AgentTask{}
		for _, task := range list {
			out[task.Name()] = task
		}
		return out
	}

	report([]string{"a", "b"}, "orphan-1")
	if err := f.desired.PurgeOrphans(ctx, "agent-1"); err != nil {
		t.Fatal(err)
	}
	report([]string{"a"}, "orphan-2")
	got := stored()
	if len(got) != 2 || got["a"] == nil || got["orphan-2"] == nil || !got["orphan-2"].Orphan(resp.GetStoreId()) {
		t.Fatalf("tasks after the second full report: %v, want a and orphan-2", got)
	}
	if a, err := f.store.GetAgent(ctx, "agent-1"); err != nil || !a.PurgeOrphans() {
		t.Fatalf("a full report with orphans ended the purge: %v", err)
	}
	report([]string{"a"})
	if got := stored(); len(got) != 1 || got["a"] == nil {
		t.Fatalf("tasks after a full report without orphans: %v, want a", got)
	}
	if a, err := f.store.GetAgent(ctx, "agent-1"); err != nil || a.PurgeOrphans() {
		t.Fatalf("a full report without orphans left the purge asked for: %v", err)
	}
}

// pollingAgent is the agent id of a memory replica that polled once, with the
// task name of the spec deployed to it and the store's ID.
func pollingAgent(t *testing.T, f *agentAPIFixture, id string) (name, storeID string) {
	t.Helper()
	resp := f.poll(t, id, "", 0)
	return f.deploy(t, "spec-"+id, id), resp.GetStoreId()
}

// logBatch is a run of the task name, uid uid: its start, lines seq 0 and 1
// on stdout and 0 on stderr, its end, and a note of output the agent dropped.
func logBatch(name, uid string) []*agentv1.LogRecord {
	line := func(stream taskv1.OutputStreamKind, seq uint64, text string) *agentv1.LogRecord {
		return &agentv1.LogRecord{TaskName: name, TaskUid: uid, Kind: &agentv1.LogRecord_Chunk{Chunk: &taskv1.OutputChunk{
			Generation: 1, Attempt: 1, Stream: stream, Seq: seq, Ts: 1_500, Line: []byte(text),
		}}}
	}
	code := int32(0)
	return []*agentv1.LogRecord{
		{TaskName: name, TaskUid: uid, Kind: &agentv1.LogRecord_RunStarted{RunStarted: &taskv1.RunStarted{Generation: 1, Attempt: 1, StartedAt: 1_000}}},
		line(taskv1.OutputStreamKind_OUTPUT_STREAM_KIND_STDOUT, 0, "first"),
		line(taskv1.OutputStreamKind_OUTPUT_STREAM_KIND_STDOUT, 1, "second"),
		line(taskv1.OutputStreamKind_OUTPUT_STREAM_KIND_STDERR, 0, "oops"),
		{TaskName: name, TaskUid: uid, Kind: &agentv1.LogRecord_RunFinished{RunFinished: &taskv1.RunFinished{Generation: 1, Attempt: 1, ExitCode: &code, FinishedAt: 2_000}}},
		{TaskName: name, TaskUid: uid, Kind: &agentv1.LogRecord_Lagged{Lagged: &taskv1.Lagged{Skipped: 3, SkippedBytes: 10}}},
	}
}

// UploadLogs stores the records of the agent's tasks, those of its rollouts
// and those it reported, in order, and wakes the tail of the agent's logs; a
// record of a task podium does not know of is dropped. The bytes it takes in
// are counted. The same batch sent again stores nothing twice.
func TestUploadLogsStoresAndWakesTail(t *testing.T) {
	eachBackend(t, apiOptions{}, func(t *testing.T, f *agentAPIFixture) {
		ctx := context.Background()
		name, _ := pollingAgent(t, f, "agent-1")
		records := append(logBatch(name, "uid-1"), logBatch("stranger", "uid-2")...)
		w := f.feed.Watch(changefeed.LogsKey("agent-1"))
		if _, err := f.client.UploadLogs(as("agent-1"), &agentv1.UploadLogsRequest{AgentId: "agent-1", Records: records}); err != nil {
			t.Fatalf("UploadLogs: %v", err)
		}
		if !w.Wait(ctx, 5*time.Second) {
			t.Fatal("the upload did not wake the tail within 5s")
		}
		if _, err := f.client.UploadLogs(as("agent-1"), &agentv1.UploadLogsRequest{AgentId: "agent-1", Records: records}); err != nil {
			t.Fatalf("UploadLogs again: %v", err)
		}
		tail, err := f.logs.Tail(ctx, "agent-1", "uid-1", 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		var kinds []model.LogKind
		var bytes int64
		for _, r := range tail {
			kinds = append(kinds, r.Kind())
			bytes += r.Size()
		}
		want := []model.LogKind{model.LogRunStarted, model.LogChunk, model.LogChunk, model.LogChunk, model.LogRunFinished, model.LogLagged, model.LogLagged}
		if len(kinds) != len(want) {
			t.Fatalf("the tail holds kinds %v, want %v: the batch once, and its lagged note as sent each time", kinds, want)
		}
		for i := range want {
			if kinds[i] != want[i] {
				t.Fatalf("the tail holds kinds %v, want %v", kinds, want)
			}
		}
		if stranger, err := f.logs.Tail(ctx, "agent-1", "uid-2", 0, 100); err != nil || len(stranger) != 0 {
			t.Fatalf("records of an unknown task were stored: %d, %v", len(stranger), err)
		}
		if got := f.series(t, "podium_agent_log_bytes_total"); got < float64(bytes) {
			t.Fatalf("counted %v log bytes, want at least the %d stored", got, bytes)
		}
		if got := f.requests(t, metrics.RPCUploadLogs, metrics.AgentOK); got != 2 {
			t.Fatalf("uploads: %v, want 2", got)
		}
	})
}

// An upload over the leader's ingest rate is ResourceExhausted with the
// RetryInfo of when the bytes fit, and stores nothing.
func TestUploadLogsOverIngestRateIsThrottled(t *testing.T) {
	ctx := context.Background()
	f := memoryAPI(t, apiOptions{logs: logs.Config{IngestRate: 1 << 10}})
	name, _ := pollingAgent(t, f, "agent-1")
	batch := func(first uint64) []*agentv1.LogRecord {
		out := make([]*agentv1.LogRecord, 0, 4)
		for i := range uint64(4) {
			out = append(out, &agentv1.LogRecord{TaskName: name, TaskUid: "uid-1", Kind: &agentv1.LogRecord_Chunk{Chunk: &taskv1.OutputChunk{
				Generation: 1, Attempt: 1, Stream: taskv1.OutputStreamKind_OUTPUT_STREAM_KIND_STDOUT, Seq: first + i, Line: make([]byte, 512),
			}}})
		}
		return out
	}
	// A full bucket lets a batch of more than a second's worth pass, which then
	// owes the rest.
	if _, err := f.client.UploadLogs(as("agent-1"), &agentv1.UploadLogsRequest{AgentId: "agent-1", Records: batch(0)}); err != nil {
		t.Fatalf("the first upload: %v", err)
	}
	_, err := f.client.UploadLogs(as("agent-1"), &agentv1.UploadLogsRequest{AgentId: "agent-1", Records: batch(4)})
	if grpcstatus.Code(err) != codes.ResourceExhausted {
		t.Fatalf("the upload over the ingest rate: %v, want ResourceExhausted", err)
	}
	if delay, ok := retryAfter(err); !ok || delay <= 0 {
		t.Fatalf("RetryInfo %v (%v), want a delay", delay, ok)
	}
	if tail, err := f.logs.Tail(ctx, "agent-1", "uid-1", 0, 100); err != nil || len(tail) != 4 {
		t.Fatalf("the tail holds %d records, %v; want the first batch alone", len(tail), err)
	}
	if got := f.requests(t, metrics.RPCUploadLogs, metrics.AgentRateLimited); got != 1 {
		t.Fatalf("throttled uploads: %v, want 1", got)
	}
}

// An upload whose append fails, here as the logs are not resumed in the
// leadership term, gives back the bytes it took from the leader's ingest rate:
// the same upload sent again once the logs resumed is stored, where a bucket of
// 1 KiB a second, on a clock that stands still, lets an upload of over 2 KiB
// through only full. The rate still bounds what is stored: the next upload is
// throttled.
func TestUploadWhoseAppendFailsGivesItsBytesBack(t *testing.T) {
	ctx := context.Background()
	frozen := time.Now()
	f := memoryAPI(t, apiOptions{logs: logs.Config{IngestRate: 1 << 10}, clock: func() time.Time { return frozen }})
	name, _ := pollingAgent(t, f, "agent-1")
	upload := func(first uint64) *agentv1.UploadLogsRequest {
		req := &agentv1.UploadLogsRequest{AgentId: "agent-1"}
		for i := range uint64(4) {
			req.Records = append(req.Records, &agentv1.LogRecord{TaskName: name, TaskUid: "uid-1", Kind: &agentv1.LogRecord_Chunk{Chunk: &taskv1.OutputChunk{
				Generation: 1, Attempt: 1, Stream: taskv1.OutputStreamKind_OUTPUT_STREAM_KIND_STDOUT, Seq: first + i, Line: make([]byte, 512),
			}}})
		}
		return req
	}
	term, end := context.WithCancel(ctx)
	if err := f.logs.Resume(term); err != nil {
		t.Fatal(err)
	}
	end()
	_, err := f.client.UploadLogs(as("agent-1"), upload(0))
	unavailableWithRetry(t, "an upload while the logs are not resumed", err)

	if err := f.logs.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.UploadLogs(as("agent-1"), upload(0)); err != nil {
		t.Fatalf("the upload sent again once the logs resumed: %v, want it stored", err)
	}
	if tail, err := f.logs.Tail(ctx, "agent-1", "uid-1", 0, 100); err != nil || len(tail) != 4 {
		t.Fatalf("the tail holds %d records, %v; want the upload's four", len(tail), err)
	}
	if _, err := f.client.UploadLogs(as("agent-1"), upload(4)); grpcstatus.Code(err) != codes.ResourceExhausted {
		t.Fatalf("the upload after the stored one: %v, want ResourceExhausted", err)
	}
}

// A request that breaks a limit is InvalidArgument and writes nothing: a poll
// over 256 KiB, an agent ID that is no valid ID, an upload over 1 MiB.
func TestAgentCallsOverTheirLimitsAreInvalid(t *testing.T) {
	ctx := context.Background()
	f := memoryAPI(t, apiOptions{})
	big := pollOf("agent-big", "", 0)
	big.Os = strings.Repeat("x", MaxPollBytes)
	if _, err := f.client.Poll(as("agent-big"), big); grpcstatus.Code(err) != codes.InvalidArgument {
		t.Fatalf("Poll over %d bytes: %v, want InvalidArgument", MaxPollBytes, err)
	}
	if _, err := f.client.Poll(as("bad id"), pollOf("bad id", "", 0)); grpcstatus.Code(err) != codes.InvalidArgument {
		t.Fatalf("Poll of an invalid ID: %v, want InvalidArgument", err)
	}
	for _, id := range []string{"agent-big", "bad id"} {
		if _, err := f.store.GetAgent(ctx, id); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("an invalid poll stored %s: %v", id, err)
		}
	}
	name, _ := pollingAgent(t, f, "agent-1")
	line := &agentv1.LogRecord{TaskName: name, TaskUid: "uid-1", Kind: &agentv1.LogRecord_Chunk{Chunk: &taskv1.OutputChunk{Line: make([]byte, MaxUploadLogsBytes)}}}
	if _, err := f.client.UploadLogs(as("agent-1"), &agentv1.UploadLogsRequest{AgentId: "agent-1", Records: []*agentv1.LogRecord{line}}); grpcstatus.Code(err) != codes.InvalidArgument {
		t.Fatalf("UploadLogs over %d bytes: %v, want InvalidArgument", MaxUploadLogsBytes, err)
	}
	if _, err := f.client.Report(as("agent-1"), &agentv1.ReportRequest{AgentId: "bad id"}); grpcstatus.Code(err) != codes.InvalidArgument {
		t.Fatalf("Report of an invalid ID: %v, want InvalidArgument", err)
	}
	if got := f.requests(t, metrics.RPCPoll, metrics.AgentInvalid); got != 2 {
		t.Fatalf("invalid polls: %v, want 2", got)
	}
}

// malformedStoreIDs are store IDs that no podium issues, as a crafted agent
// would send them: one of 64 KiB, one of 33 characters, one in uppercase.
var malformedStoreIDs = map[string]string{
	"of 64 KiB":        strings.Repeat("a", 64<<10),
	"of 33 characters": strings.Repeat("e", 33),
	"in uppercase":     "0123456789ABCDEF0123456789ABCDEF",
}

// invalidStoreID fails the test unless err is the InvalidArgument of a store
// ID that is neither empty nor 32 lowercase hex characters.
func invalidStoreID(t *testing.T, what string, err error) {
	t.Helper()
	if grpcstatus.Code(err) != codes.InvalidArgument || !strings.Contains(grpcstatus.Convert(err).Message(), "store id") {
		t.Fatalf("%s: %v, want InvalidArgument for its store id", what, err)
	}
}

// A store ID from an agent is empty or 32 lowercase hex characters, as
// podium's own: a report or a poll whose store ID is not, however long, is
// InvalidArgument before it is charged to the agent's budget or authenticated,
// and stores nothing: neither the agent's applied store, nor a task, nor the
// row of a new agent. A valid store ID, empty included, is taken in.
func TestMalformedStoreIDsAreInvalid(t *testing.T) {
	eachBackend(t, apiOptions{}, func(t *testing.T, f *agentAPIFixture) {
		ctx := context.Background()
		first := f.poll(t, "agent-1", "", 0)
		report := func(storeID string) *agentv1.ReportRequest {
			return &agentv1.ReportRequest{
				AgentId: "agent-1", StoreId: storeID, AppliedRevision: first.GetRevision(),
				Tasks: []*agentv1.TaskReport{{Name: "task-1", Uid: "uid-1", Generation: 1, Status: reconciledStatus()}},
			}
		}
		for name, id := range malformedStoreIDs {
			_, err := f.client.Report(as("agent-1"), report(id))
			invalidStoreID(t, "a report of a store ID "+name, err)
			_, err = f.client.Poll(as("agent-1"), pollOf("agent-1", id, first.GetRevision()))
			invalidStoreID(t, "a poll of a store ID "+name, err)
			_, err = f.client.Poll(as("agent-new"), pollOf("agent-new", id, 1))
			invalidStoreID(t, "a new agent's poll of a store ID "+name, err)
		}
		row, err := f.store.GetAgent(ctx, "agent-1")
		if err != nil || row.AppliedStoreID() != "" || row.AppliedRevision() != 0 {
			t.Fatalf("the agent's row: %v; applied store of %d bytes at revision %v, want none", err, len(row.AppliedStoreID()), row.AppliedRevision())
		}
		if tasks, err := f.store.ListAgentTasks(ctx, "agent-1"); err != nil || len(tasks) != 0 {
			t.Fatalf("the refused reports stored %d tasks, %v; want none", len(tasks), err)
		}
		if _, err := f.store.GetAgent(ctx, "agent-new"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("a refused poll enrolled agent-new: %v", err)
		}
		if got := f.requests(t, metrics.RPCReport, metrics.AgentInvalid); got != 3 {
			t.Fatalf("invalid reports: %v, want 3", got)
		}
		if got := f.requests(t, metrics.RPCPoll, metrics.AgentInvalid); got != 6 {
			t.Fatalf("invalid polls: %v, want 6", got)
		}

		if _, err := f.client.Report(as("agent-1"), report(first.GetStoreId())); err != nil {
			t.Fatalf("a report of this store: %v", err)
		}
		if row, err := f.store.GetAgent(ctx, "agent-1"); err != nil || row.AppliedStoreID() != first.GetStoreId() {
			t.Fatalf("the agent's applied store after a valid report: %v, %v; want %s", row.AppliedStoreID(), err, first.GetStoreId())
		}
		if tasks, err := f.store.ListAgentTasks(ctx, "agent-1"); err != nil || len(tasks) != 1 {
			t.Fatalf("tasks after a valid report: %d, %v; want the reported one", len(tasks), err)
		}
		if _, err := f.client.Report(as("agent-1"), &agentv1.ReportRequest{AgentId: "agent-1"}); err != nil {
			t.Fatalf("a report of no store: %v", err)
		}
		f.poll(t, "agent-1", "", 0)
		f.poll(t, "agent-1", strings.Repeat("e", 32), 1)
	})
}

// A follower refuses a poll whose store ID is malformed as the leader would,
// before it sends the heartbeat: the leader hears nothing of it.
func TestFollowerRefusesAMalformedStoreIDBeforeItForwards(t *testing.T) {
	var forwarded atomic.Int32
	port := serveLeader(t, &stubLeader{poll: func(context.Context) (*agentv1.PollResponse, error) {
		forwarded.Add(1)
		return &agentv1.PollResponse{}, nil
	}})
	f := memoryAPI(t, apiOptions{pollWait: 300 * time.Millisecond, leadership: followerOf{"127.0.0.1:7000"}, leaderPort: port})
	for name, id := range malformedStoreIDs {
		_, err := f.client.Poll(as("agent-1"), pollOf("agent-1", id, 1))
		invalidStoreID(t, "a poll of a store ID "+name+" on a follower", err)
	}
	if n := forwarded.Load(); n != 0 {
		t.Fatalf("the follower sent %d heartbeats of refused polls to the leader, want none", n)
	}
}

// Each agent ID has a budget of each call: 10 polls at once, then one a
// second; 20 reports, then one per 500 ms; 40 uploads, then one per 250 ms.
// The call over its budget is ResourceExhausted with the RetryInfo of its
// refill.
func TestAgentCallsOverTheirBudgetAreThrottled(t *testing.T) {
	frozen := time.Now()
	f := memoryAPI(t, apiOptions{clock: func() time.Time { return frozen }})
	f.poll(t, "agent-1", "", 0)
	for _, tc := range []struct {
		rpc    string
		burst  int
		refill time.Duration
		call   func() error
	}{
		{metrics.RPCPoll, 10, time.Second, func() error {
			_, err := f.client.Poll(as("agent-1"), pollOf("agent-1", "", 0))
			return err
		}},
		{metrics.RPCReport, 20, 500 * time.Millisecond, func() error {
			_, err := f.client.Report(as("agent-1"), &agentv1.ReportRequest{AgentId: "agent-1"})
			return err
		}},
		{metrics.RPCUploadLogs, 40, 250 * time.Millisecond, func() error {
			_, err := f.client.UploadLogs(as("agent-1"), &agentv1.UploadLogsRequest{AgentId: "agent-1"})
			return err
		}},
	} {
		t.Run(tc.rpc, func(t *testing.T) {
			// The first poll took one token of the poll budget.
			calls := tc.burst
			if tc.rpc == metrics.RPCPoll {
				calls--
			}
			for i := range calls {
				if err := tc.call(); err != nil {
					t.Fatalf("call %d of %d: %v", i+1, calls, err)
				}
			}
			err := tc.call()
			if grpcstatus.Code(err) != codes.ResourceExhausted {
				t.Fatalf("the call over the budget: %v, want ResourceExhausted", err)
			}
			if delay, ok := retryAfter(err); !ok || delay != tc.refill {
				t.Fatalf("RetryInfo %v (%v), want %v", delay, ok, tc.refill)
			}
			if got := f.requests(t, tc.rpc, metrics.AgentRateLimited); got != 1 {
				t.Fatalf("throttled calls: %v, want 1", got)
			}
		})
	}
}

// Report and UploadLogs need the agent's token as Poll does: without one they
// are Unauthenticated.
func TestReportAndUploadNeedAnAuthenticatedAgent(t *testing.T) {
	ctx := context.Background()
	f := memoryAPI(t, apiOptions{})
	if _, err := f.client.Report(ctx, &agentv1.ReportRequest{AgentId: "agent-1"}); grpcstatus.Code(err) != codes.Unauthenticated {
		t.Fatalf("Report without a token: %v, want Unauthenticated", err)
	}
	if _, err := f.client.UploadLogs(ctx, &agentv1.UploadLogsRequest{AgentId: "agent-1"}); grpcstatus.Code(err) != codes.Unauthenticated {
		t.Fatalf("UploadLogs without a token: %v, want Unauthenticated", err)
	}
}

// A write of an authenticated agent without a row, as one deleted while it
// ran, is Unavailable with a RetryInfo of two seconds, as Poll answers a row
// that is gone, to be sent again once the agent's next poll registered it. It
// stores nothing, writes no row and takes nothing from the leader's ingest
// rate: after the poll, the same report and the same upload are stored, the
// upload of over 2 KiB passing a bucket of 1 KiB a second that lets it through
// only full.
func TestWritesOfAnUnregisteredAgentAreRetried(t *testing.T) {
	frozen := time.Now()
	eachBackend(t, apiOptions{logs: logs.Config{IngestRate: 1 << 10}, clock: func() time.Time { return frozen }}, func(t *testing.T, f *agentAPIFixture) {
		ctx := context.Background()
		meta, err := f.store.GetStoreMeta(ctx)
		if err != nil {
			t.Fatal(err)
		}
		report := &agentv1.ReportRequest{
			AgentId: "agent-1", StoreId: meta.ID(), AppliedRevision: 1,
			Tasks: []*agentv1.TaskReport{{Name: "task-1", Uid: "uid-1", Generation: 1, Status: reconciledStatus()}},
		}
		upload := &agentv1.UploadLogsRequest{AgentId: "agent-1"}
		for i := range uint64(4) {
			upload.Records = append(upload.Records, &agentv1.LogRecord{TaskName: "task-1", TaskUid: "uid-1", Kind: &agentv1.LogRecord_Chunk{Chunk: &taskv1.OutputChunk{
				Generation: 1, Attempt: 1, Stream: taskv1.OutputStreamKind_OUTPUT_STREAM_KIND_STDOUT, Seq: i, Line: []byte(strings.Repeat("x", 512)),
			}}})
		}

		_, reportErr := f.client.Report(as("agent-1"), report)
		_, uploadErr := f.client.UploadLogs(as("agent-1"), upload)
		for what, err := range map[string]error{"Report": reportErr, "UploadLogs": uploadErr} {
			unavailableWithRetry(t, what+" of an agent without a row", err)
			if msg := grpcstatus.Convert(err).Message(); msg != "agent not registered: poll again" {
				t.Fatalf("%s of an agent without a row: %q, want the hint to poll again", what, msg)
			}
		}
		if tasks, err := f.store.ListAgentTasks(ctx, "agent-1"); err != nil || len(tasks) != 0 {
			t.Fatalf("the refused report stored tasks %v: %v", tasks, err)
		}
		if recs, err := f.logs.Tail(ctx, "agent-1", "uid-1", 0, 100); err != nil || len(recs) != 0 {
			t.Fatalf("the refused upload stored %d records: %v", len(recs), err)
		}
		if _, err := f.store.GetAgent(ctx, "agent-1"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("a refused write wrote the agent's row: %v", err)
		}
		for _, rpc := range []string{metrics.RPCReport, metrics.RPCUploadLogs} {
			if got := f.requests(t, rpc, metrics.AgentUnavailable); got != 1 {
				t.Fatalf("unavailable %s calls: %v, want 1", rpc, got)
			}
		}

		f.poll(t, "agent-1", "", 0)
		if _, err := f.client.Report(as("agent-1"), report); err != nil {
			t.Fatalf("Report once the agent polled: %v", err)
		}
		if _, err := f.client.UploadLogs(as("agent-1"), upload); err != nil {
			t.Fatalf("UploadLogs once the agent polled: %v", err)
		}
		if tasks, err := f.store.ListAgentTasks(ctx, "agent-1"); err != nil || len(tasks) != 1 {
			t.Fatalf("tasks once the agent polled: %v, %v; want the reported one", tasks, err)
		}
		if recs, err := f.logs.Tail(ctx, "agent-1", "uid-1", 0, 100); err != nil || len(recs) != 4 {
			t.Fatalf("log records once the agent polled: %d, %v; want the four sent", len(recs), err)
		}
	})
}

// The token failures of an agent ID block that ID from its client IP, and no
// other agent behind the same IP.
func TestPollBlocksOnlyTheFailingAgent(t *testing.T) {
	f := memoryAPI(t, apiOptions{})
	for _, id := range []string{"agent-a", "agent-b"} {
		f.poll(t, id, "", 0)
	}
	stale := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer stale-token")
	for i := range 5 {
		if _, err := f.client.Poll(stale, pollOf("agent-a", "", 0)); grpcstatus.Code(err) != codes.Unauthenticated {
			t.Fatalf("bad token %d: %v, want Unauthenticated", i+1, err)
		}
	}
	f.poll(t, "agent-b", "", 0)
	if _, err := f.client.Poll(as("agent-a"), pollOf("agent-a", "", 0)); grpcstatus.Code(err) != codes.ResourceExhausted {
		t.Fatalf("agent-a after five failures: %v, want ResourceExhausted", err)
	}
}

// A poll that a follower forwarded, marked so, is the follower's heartbeat:
// the leader writes it and answers at once, with the schemas it wants and no
// desired state, which the follower reads and waits for itself.
func TestForwardedPollAnswersAtOnce(t *testing.T) {
	ctx := context.Background()
	f := memoryAPI(t, apiOptions{})
	first := f.poll(t, "agent-1", "", 0)
	forwarded := metadata.AppendToOutgoingContext(as("agent-1"), interceptor.ForwardedKey, "1")
	start := time.Now()
	resp, err := f.client.Poll(forwarded, pollOf("agent-1", first.GetStoreId(), first.GetRevision()))
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("the forwarded poll answered after %s, want at once", took)
	}
	if resp.GetDesired() != nil || len(resp.GetWantSchemas()) != 1 || resp.GetWantSchemas()[0] != agentFingerprint {
		t.Fatalf("the forwarded poll answered %v, want the wanted schema and no desired state", resp)
	}
	if _, err := f.store.GetAgent(ctx, "agent-1"); err != nil {
		t.Fatalf("the forwarded heartbeat: %v", err)
	}
}

// followerView is the leadership of a replica that does not lead and knows no
// leader.
type followerView struct{}

func (followerView) AmLeader() bool        { return false }
func (followerView) CurrentLeader() string { return "" }
func (followerView) WhenLeader(ctx context.Context, _ func(context.Context) error) error {
	<-ctx.Done()
	return nil
}

// A follower that cannot send a poll to a leader answers it Unavailable with a
// RetryInfo of two seconds, and so does one that gets a poll another node
// forwarded: it sends it no further. Neither writes.
func TestPollOnAFollowerWithoutALeaderIsUnavailable(t *testing.T) {
	ctx := context.Background()
	f := memoryAPI(t, apiOptions{leadership: followerView{}})
	_, err := f.client.Poll(as("agent-1"), pollOf("agent-1", "", 0))
	unavailableWithRetry(t, "Poll on a follower without a leader", err)
	forwarded := metadata.AppendToOutgoingContext(as("agent-1"), interceptor.ForwardedKey, "1")
	_, err = f.client.Poll(forwarded, pollOf("agent-1", "", 0))
	unavailableWithRetry(t, "a forwarded Poll on a follower", err)
	if _, err := f.store.GetAgent(ctx, "agent-1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("a follower wrote the agent: %v", err)
	}
	if got := f.requests(t, metrics.RPCPoll, metrics.AgentUnavailable); got != 2 {
		t.Fatalf("unavailable polls: %v, want 2", got)
	}
}

// followerOf is the leadership of a replica that does not lead and knows the
// leader at its raft address, leader.
type followerOf struct{ leader string }

func (followerOf) AmLeader() bool          { return false }
func (f followerOf) CurrentLeader() string { return f.leader }
func (followerOf) WhenLeader(ctx context.Context, _ func(context.Context) error) error {
	<-ctx.Done()
	return nil
}

// stubLeader stands in for the leader that a follower sends the heartbeat of a
// poll to: its Poll answers with poll.
type stubLeader struct {
	agentv1.UnimplementedAgentServiceServer
	poll func(ctx context.Context) (*agentv1.PollResponse, error)
}

func (s *stubLeader) Poll(ctx context.Context, _ *agentv1.PollRequest) (*agentv1.PollResponse, error) {
	return s.poll(ctx)
}

// serveLeader serves leader on a loopback port and returns the port.
func serveLeader(t *testing.T, leader *stubLeader) int {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(srv, leader)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().(*net.TCPAddr).Port
}

// heldAgent stores the agent id on the follower's own store, at its next
// revision, as the leader's write reaches it, and returns the store's ID and
// that revision: a poll that applied them waits on the follower.
func (f *agentAPIFixture) heldAgent(t *testing.T, id string) (string, uint64) {
	t.Helper()
	ctx := context.Background()
	a, err := model.NewAgent(id, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := storage.BumpAgentRevision(ctx, f.store, id); err != nil {
		t.Fatal(err)
	}
	st, err := f.desired.Read(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return st.StoreID, st.Revision
}

// The wait of a poll counts from the poll's entry, on the API's clock, and the
// time a follower takes to send the heartbeat to the leader is part of it: a
// heartbeat that the leader answers once the whole wait has passed has the poll
// answer at once, without a desired state, at the revision it applied.
func TestPollWaitCountsFromItsEntry(t *testing.T) {
	const wait = 2 * time.Second
	var (
		mu  sync.Mutex
		now = time.Now()
	)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	port := serveLeader(t, &stubLeader{poll: func(context.Context) (*agentv1.PollResponse, error) {
		mu.Lock()
		now = now.Add(wait)
		mu.Unlock()
		return &agentv1.PollResponse{}, nil
	}})
	f := memoryAPI(t, apiOptions{pollWait: wait, clock: clock, leadership: followerOf{"127.0.0.1:7000"}, leaderPort: port})
	storeID, revision := f.heldAgent(t, "agent-1")
	start := time.Now()
	resp, err := f.client.Poll(as("agent-1"), pollOf("agent-1", storeID, revision))
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= wait {
		t.Fatalf("the poll answered after %s, want at once: the heartbeat took the whole wait", took)
	}
	if resp.GetDesired() != nil || resp.GetStoreId() != storeID || resp.GetRevision() != revision {
		t.Fatalf("the poll answered %v, want no desired state at revision %d", resp, revision)
	}
}

// A follower sends the heartbeat of a poll to the leader within the poll's
// wait: a leader that has not answered by the end of it has the poll answer
// Unavailable "leader unreachable" with a RetryInfo of two seconds, as one that
// reached no leader, then and not at the caller's deadline, and the poll counts
// as unavailable.
func TestPollHeartbeatEndsWithTheWait(t *testing.T) {
	const wait = 300 * time.Millisecond
	port := serveLeader(t, &stubLeader{poll: func(ctx context.Context) (*agentv1.PollResponse, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	f := memoryAPI(t, apiOptions{pollWait: wait, leadership: followerOf{"127.0.0.1:7000"}, leaderPort: port})
	ctx, cancel := context.WithTimeout(as("agent-1"), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := f.client.Poll(ctx, pollOf("agent-1", "", 0))
	took := time.Since(start)
	unavailableWithRetry(t, "a poll whose heartbeat the leader did not answer", err)
	if msg := grpcstatus.Convert(err).Message(); msg != "leader unreachable" {
		t.Fatalf("a poll whose heartbeat the leader did not answer: %q, want leader unreachable", msg)
	}
	if took > wait+2*time.Second {
		t.Fatalf("the poll answered after %s, want once its wait of %s passed", took, wait)
	}
	if got := f.requests(t, metrics.RPCPoll, metrics.AgentUnavailable); got != 1 {
		t.Fatalf("unavailable polls: %v, want 1", got)
	}
}

// The leader takes in the workload schemas a poll offers and answers with the
// ones it still wants: a declared schema the catalog lacks is wanted until a
// poll sends it.
func TestPollExchangesWorkloadSchemas(t *testing.T) {
	f := memoryAPI(t, apiOptions{})
	resp := f.poll(t, "agent-1", "", 0)
	if want := resp.GetWantSchemas(); len(want) != 1 || want[0] != agentFingerprint {
		t.Fatalf("want_schemas %v, want the declared fingerprint", want)
	}
	req := pollOf("agent-1", "", 0)
	req.Schemas = []*agentv1.WorkloadSchema{{Fingerprint: agentFingerprint, Schema: agentSchema}}
	sent, err := f.client.Poll(as("agent-1"), req)
	if err != nil {
		t.Fatal(err)
	}
	if want := sent.GetWantSchemas(); len(want) != 0 {
		t.Fatalf("want_schemas %v after the schema was sent, want none", want)
	}
	if _, err := f.store.GetWorkloadSchema(context.Background(), agentFingerprint); err != nil {
		t.Fatalf("the schema sent: %v", err)
	}
}

// Drain answers a poll that waits at once, without a desired state, as a wait
// that ended does, and so it answers the polls that come after it.
func TestDrainAnswersWaitingPolls(t *testing.T) {
	f := memoryAPI(t, apiOptions{})
	first := f.poll(t, "agent-1", "", 0)
	answered := make(chan *agentv1.PollResponse, 1)
	go func() {
		resp, err := f.client.Poll(as("agent-1"), pollOf("agent-1", first.GetStoreId(), first.GetRevision()))
		if err != nil {
			t.Errorf("the waiting poll: %v", err)
		}
		answered <- resp
	}()
	select {
	case <-answered:
		t.Fatal("the poll answered before the drain")
	case <-time.After(300 * time.Millisecond):
	}
	drained := time.Now()
	f.api.Drain()
	select {
	case resp := <-answered:
		if resp.GetDesired() != nil || resp.GetRevision() != first.GetRevision() {
			t.Fatalf("the drained poll answered %v, want no desired state at revision %d", resp, first.GetRevision())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the poll did not answer within 5s of the drain")
	}
	if took := time.Since(drained); took > time.Second {
		t.Fatalf("the poll answered %s after the drain, want at once", took)
	}
	start := time.Now()
	if resp := f.poll(t, "agent-1", first.GetStoreId(), first.GetRevision()); resp.GetDesired() != nil {
		t.Fatalf("a poll after the drain answered %v, want no desired state", resp)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("a poll after the drain answered after %s, want at once", took)
	}
}
