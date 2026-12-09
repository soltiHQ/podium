package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/internal/config"
	"github.com/soltiHQ/control-plane/internal/service/desired"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/sqlstore/pgtest"
	"github.com/soltiHQ/control-plane/internal/transport/tlsconf"
)

// The tests of the agents' gRPC listener run whole apps, as main runs them: one
// memory node, for what the listener takes in, and a follower and its leader,
// raft or the database mode, for what a follower sends to the leader.

// agentClient dials the agents' gRPC listener at addr, in plaintext, and closes
// the connection when the test ends.
func agentClient(t *testing.T, addr string) agentv1.AgentServiceClient {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return agentv1.NewAgentServiceClient(conn)
}

// asAgent is a context whose calls carry the token of the agent id.
func asAgent(ctx context.Context, id string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer token-"+id)
}

// agentPoll is the poll of the agent id that applied revision of the store
// storeID.
func agentPoll(id, storeID string, revision uint64) *agentv1.PollRequest {
	return &agentv1.PollRequest{Id: id, Name: "Agent " + id, UptimeSeconds: 1, StoreId: storeID, AppliedRevision: revision}
}

// registered polls as the agent id through client until a poll answers, as an
// agent retries while the leader is not ready, and returns the answer.
func registered(t *testing.T, client agentv1.AgentServiceClient, id string) *agentv1.PollResponse {
	t.Helper()
	return registeredWith(t, client, agentPoll(id, "", 0))
}

// registeredWith is registered with poll, the poll of the agent it names.
func registeredWith(t *testing.T, client agentv1.AgentServiceClient, poll *agentv1.PollRequest) *agentv1.PollResponse {
	t.Helper()
	var (
		resp *agentv1.PollResponse
		err  error
	)
	waitFor(t, 15*time.Second, poll.GetId()+" registered with a poll", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err = client.Poll(asAgent(ctx, poll.GetId()), poll)
		return err == nil
	})
	return resp
}

// largeFullReport is a full report of 10 MiB of the agent id, which applied the
// store and the revision of resp: 320 tasks whose errors run to failure, 32
// KiB.
func largeFullReport(id string, resp *agentv1.PollResponse) (report *agentv1.ReportRequest, failure string) {
	failure = strings.Repeat("x", 32<<10)
	report = &agentv1.ReportRequest{AgentId: id, StoreId: resp.GetStoreId(), AppliedRevision: resp.GetRevision(), Full: true}
	for i := range 320 {
		report.Tasks = append(report.Tasks, &agentv1.TaskReport{
			Name: fmt.Sprintf("task-%03d", i), Uid: "uid", Generation: 1,
			Status: &taskv1.TaskStatus{ObservedGeneration: 1, Phase: taskv1.TaskPhase_TASK_PHASE_FAILED, Error: &failure},
		})
	}
	return report, failure
}

// The agents' gRPC listener takes in a message of up to 64 MiB: a full report
// of 10 MiB, as of hundreds of tasks whose errors run to 32 KiB, is stored.
func TestReportAcceptsLargeFullSnapshot(t *testing.T) {
	r := startApp(t, nil, nil)
	waitFor(t, 10*time.Second, "the gRPC listener binds", func() bool { return r.app.grpc.Addr() != "" })
	client := agentClient(t, r.app.grpc.Addr())
	resp := registered(t, client, "agent-1")

	report, failure := largeFullReport("agent-1", resp)
	if _, err := client.Report(asAgent(context.Background(), "agent-1"), report); err != nil {
		t.Fatalf("a full report of 10 MiB: %v", err)
	}
	tasks, err := r.app.store.ListAgentTasks(context.Background(), "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 320 || tasks[0].Status().GetError() != failure {
		t.Fatalf("stored %d tasks of the report, want 320 with their 32 KiB errors", len(tasks))
	}
}

// The agents' gRPC listener caps request headers at 16 KiB, as the HTTP
// listeners do: a poll with 12 KiB of metadata is served, one with 20 KiB never
// reaches the handler.
func TestAgentListenerCapsHeaders(t *testing.T) {
	r := startApp(t, nil, nil)
	waitFor(t, 10*time.Second, "the gRPC listener binds", func() bool { return r.app.grpc.Addr() != "" })
	client := agentClient(t, r.app.grpc.Addr())
	poll := func(id string, padding int) error {
		ctx := metadata.AppendToOutgoingContext(asAgent(context.Background(), id), "x-padding", strings.Repeat("p", padding))
		_, err := client.Poll(ctx, agentPoll(id, "", 0))
		return err
	}
	if err := poll("small-agent", 12<<10); err != nil {
		t.Fatalf("a poll with 12 KiB of metadata: %v", err)
	}
	if err := poll("large-agent", 20<<10); err == nil {
		t.Fatal("a poll with 20 KiB of metadata was served, want it refused")
	}
	if _, err := r.app.store.GetAgent(context.Background(), "large-agent"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("the oversized headers reached the handler: %v", err)
	}
}

// New hands the agent API the change feed its store tells of commits: in
// memory, a poll that waits for the agent's desired state answers within a
// second of a change of it.
func TestMemoryPollWakesOnAChange(t *testing.T) {
	r := startApp(t, nil, nil)
	waitFor(t, 10*time.Second, "the gRPC listener binds", func() bool { return r.app.grpc.Addr() != "" })
	client := agentClient(t, r.app.grpc.Addr())
	first := registered(t, client, "agent-1")
	answered := make(chan error, 1)
	var resp *agentv1.PollResponse
	go func() {
		var err error
		resp, err = client.Poll(asAgent(context.Background(), "agent-1"), agentPoll("agent-1", first.GetStoreId(), first.GetRevision()))
		answered <- err
	}()
	select {
	case err := <-answered:
		t.Fatalf("the poll answered before any change: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	changed := time.Now()
	if err := desired.New(r.app.store, zerolog.Nop()).PurgeOrphans(context.Background(), "agent-1"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-answered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the poll did not answer within 10s of the change")
	}
	if took := time.Since(changed); took > time.Second {
		t.Fatalf("the poll answered %s after the change, want within a second", took)
	}
	if !resp.GetDesired().GetPurgeOrphans() {
		t.Fatalf("Poll after the change = %v, want the purge", resp)
	}
}

// A poll that waits ends as the agents' listener shuts down: the poll answers
// at once without a desired state, and the listener stops gracefully instead of
// waiting for it until the shutdown timeout stops it hard.
func TestShutdownEndsWaitingPolls(t *testing.T) {
	r := startApp(t, func(c *config.Config) { c.Server.ShutdownDelay = 0 }, nil)
	waitFor(t, 10*time.Second, "the gRPC listener binds", func() bool { return r.app.grpc.Addr() != "" })
	client := agentClient(t, r.app.grpc.Addr())
	first := registered(t, client, "agent-1")
	type answer struct {
		resp *agentv1.PollResponse
		err  error
	}
	answered := make(chan answer, 1)
	go func() {
		resp, err := client.Poll(asAgent(context.Background(), "agent-1"), agentPoll("agent-1", first.GetStoreId(), first.GetRevision()))
		answered <- answer{resp, err}
	}()
	select {
	case a := <-answered:
		t.Fatalf("the poll answered before the shutdown: %v, %v", a.resp, a.err)
	case <-time.After(300 * time.Millisecond):
	}
	stopped := time.Now()
	r.cancel()
	if err := r.wait(t); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v, want a clean shutdown", err)
	}
	if took := time.Since(stopped); took > 5*time.Second {
		t.Fatalf("the shutdown took %s with a poll waiting, want it to end the poll at once", took)
	}
	select {
	case a := <-answered:
		if a.err != nil || a.resp.GetDesired() != nil || a.resp.GetRevision() != first.GetRevision() {
			t.Fatalf("the poll ended by the shutdown answered %v, %v; want no desired state at revision %d", a.resp, a.err, first.GetRevision())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the poll did not answer within 5s of the shutdown")
	}
	if strings.Contains(r.logs.String(), "grpc server hard-stopped") {
		t.Fatal("the agents' listener was stopped hard")
	}
}

// pollNodes starts the nodes of mode, a follower and its leader at least, all
// serving, and returns the leader and a follower.
func pollNodes(t *testing.T, mode string) (leader, follower *clusterNode) {
	t.Helper()
	switch mode {
	case "raft":
		nodes := startWholeNodes(t, loopbackIPs(t, 3), 3, nil, "n1", "n2", "n3")
		var followers []*clusterNode
		leader, followers = readyNodes(t, nodes)
		follower = followers[0]
	case "database":
		nodes := databaseNodes(t, pgtest.NewDatabase(t), loopbackIPs(t, 2)...)
		for _, n := range nodes {
			n.start(t)
		}
		serving(t, nodes...)
		var followers []*clusterNode
		leader, followers = databaseLeader(t, nodes)
		follower = followers[0]
	}
	waitFor(t, 10*time.Second, "the leader's store meta", func() bool {
		_, err := leader.app.store.GetStoreMeta(context.Background())
		return err == nil
	})
	return leader, follower
}

// grpcCalls returns the lines in which n logged a call of the agent service's
// method, and the durations they took.
func grpcCalls(t *testing.T, n *clusterNode, method string) []time.Duration {
	t.Helper()
	var out []time.Duration
	for _, line := range n.logged(t, map[string]any{"message": "grpc request", "method": "/solti.agent.v1.AgentService/" + method}) {
		d, err := time.ParseDuration(line.fields["duration"].(string))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// A poll that reaches a follower sends the agent's heartbeat to the leader,
// which writes it, and waits on the follower for the agent's desired state to
// change: a change written on the leader, which reaches the follower, ends the
// wait within a few seconds, with the new desired state. The leader serves the
// forwarded poll at once; the follower serves the wait.
func TestPollOnFollowerForwardsHeartbeatAndWaitsLocally(t *testing.T) {
	for _, mode := range []string{"raft", "database"} {
		t.Run(mode, func(t *testing.T) {
			leader, follower := pollNodes(t, mode)
			ctx := context.Background()
			client := agentClient(t, follower.cfg.GRPC.Addr)
			first := registered(t, client, "agent-1")
			row, err := leader.app.store.GetAgent(ctx, "agent-1")
			if err != nil {
				t.Fatalf("the heartbeat on the leader: %v", err)
			}

			type answer struct {
				resp *agentv1.PollResponse
				err  error
				at   time.Time
			}
			answered := make(chan answer, 1)
			go func() {
				resp, err := client.Poll(asAgent(ctx, "agent-1"), agentPoll("agent-1", first.GetStoreId(), first.GetRevision()))
				answered <- answer{resp, err, time.Now()}
			}()
			select {
			case a := <-answered:
				t.Fatalf("the poll answered before any change: %v, %v", a.resp, a.err)
			case <-time.After(500 * time.Millisecond):
			}
			changed := time.Now()
			if err := desired.New(leader.app.store, zerolog.Nop()).PurgeOrphans(ctx, "agent-1"); err != nil {
				t.Fatal(err)
			}
			var a answer
			select {
			case a = <-answered:
			case <-time.After(10 * time.Second):
				t.Fatal("the poll on the follower did not answer within 10s of the change on the leader")
			}
			if a.err != nil {
				t.Fatal(a.err)
			}
			if took := a.at.Sub(changed); took > 3*time.Second {
				t.Fatalf("the poll answered %s after the change, want within a few seconds", took)
			}
			if !a.resp.GetDesired().GetPurgeOrphans() || a.resp.GetRevision() <= first.GetRevision() {
				t.Fatalf("Poll after the change = %v, want the purge at a later revision", a.resp)
			}

			// The leader wrote both heartbeats and served the forwarded polls at
			// once; the follower served the wait.
			later, err := leader.app.store.GetAgent(ctx, "agent-1")
			if err != nil {
				t.Fatal(err)
			}
			if !later.LastSeenAt().After(row.LastSeenAt()) {
				t.Fatalf("the leader's row of the agent was last seen at %v, not after the first heartbeat at %v", later.LastSeenAt(), row.LastSeenAt())
			}
			waitFor(t, 5*time.Second, "both nodes logging the polls", func() bool {
				return len(grpcCalls(t, leader, "Poll")) >= 2 && len(grpcCalls(t, follower, "Poll")) >= 2
			})
			for _, d := range grpcCalls(t, leader, "Poll") {
				if d > time.Second {
					t.Fatalf("the leader served a forwarded poll in %s, want at once", d)
				}
			}
			waited := false
			for _, d := range grpcCalls(t, follower, "Poll") {
				waited = waited || d >= 500*time.Millisecond
			}
			if !waited {
				t.Fatal("the follower logged no poll that waited")
			}
			// The heartbeat of each poll is a write the follower sent to the leader.
			served := len(grpcCalls(t, leader, "Poll"))
			if v, ok := series(scrapeOps(t, follower.app.ops.Addr()), `podium_forwarded_writes_total{server="grpc"}`); !ok || v != float64(served) {
				t.Fatalf("%s's forwarded gRPC writes: %v, %v; want one for each poll the leader served, %d", follower.id, v, ok, served)
			}
		})
	}
}

// Report and UploadLogs that reach a follower are writes the follower sends to
// the leader, which applies them: the reported task and the uploaded line land
// in the store, and the follower counts both forwards, after the heartbeats of
// the polls that registered the agent.
func TestFollowerForwardsReportAndUploadLogs(t *testing.T) {
	for _, mode := range []string{"raft", "database"} {
		t.Run(mode, func(t *testing.T) {
			leader, follower := pollNodes(t, mode)
			ctx := context.Background()
			client := agentClient(t, follower.cfg.GRPC.Addr)
			resp := registered(t, client, "agent-1")
			const forwardedWrites = `podium_forwarded_writes_total{server="grpc"}`
			heartbeats, ok := series(scrapeOps(t, follower.app.ops.Addr()), forwardedWrites)
			if !ok || heartbeats < 1 {
				t.Fatalf("%s's forwarded gRPC writes after the agent registered: %v, %v; want the heartbeat of each poll, one at least", follower.id, heartbeats, ok)
			}

			report := &agentv1.ReportRequest{
				AgentId: "agent-1", StoreId: resp.GetStoreId(), AppliedRevision: resp.GetRevision(),
				Tasks: []*agentv1.TaskReport{{Name: "task-1", Uid: "uid-1", Generation: 1}},
			}
			if _, err := client.Report(asAgent(ctx, "agent-1"), report); err != nil {
				t.Fatalf("Report through %s: %v", follower.id, err)
			}
			tasks, err := leader.app.store.ListAgentTasks(ctx, "agent-1")
			if err != nil || len(tasks) != 1 || tasks[0].Name() != "task-1" {
				t.Fatalf("the leader holds tasks %v, %v; want the reported one", tasks, err)
			}

			line := &agentv1.LogRecord{TaskName: "task-1", TaskUid: "uid-1", Kind: &agentv1.LogRecord_Chunk{Chunk: &taskv1.OutputChunk{
				Generation: 1, Attempt: 1, Stream: taskv1.OutputStreamKind_OUTPUT_STREAM_KIND_STDOUT, Line: []byte("hello"),
			}}}
			if _, err := client.UploadLogs(asAgent(ctx, "agent-1"), &agentv1.UploadLogsRequest{AgentId: "agent-1", Records: []*agentv1.LogRecord{line}}); err != nil {
				t.Fatalf("UploadLogs through %s: %v", follower.id, err)
			}
			records, err := leader.app.store.ListLogRecords(ctx, storage.LogQuery{AgentID: "agent-1", TaskUID: "uid-1", Limit: 10})
			if err != nil || len(records) != 1 || string(records[0].Line()) != "hello" {
				t.Fatalf("the leader holds log records %v, %v; want the uploaded line", records, err)
			}

			if len(grpcCalls(t, leader, "Report")) != 1 || len(grpcCalls(t, leader, "UploadLogs")) != 1 {
				t.Fatal("the leader did not serve the report and the upload")
			}
			if v, ok := series(scrapeOps(t, follower.app.ops.Addr()), forwardedWrites); !ok || v != heartbeats+2 {
				t.Fatalf("%s's forwarded gRPC writes: %v, %v; want the %v heartbeats and the two writes", follower.id, v, ok, heartbeats)
			}
		})
	}
}

// tlsAgentClient dials the agents' gRPC listener at addr over TLS, trusting ca
// for the name podium.test, and closes the connection when the test ends.
func tlsAgentClient(t *testing.T, addr string, ca *testCA) agentv1.AgentServiceClient {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	creds := credentials.NewTLS(&tls.Config{RootCAs: pool, ServerName: "podium.test", MinVersion: tls.VersionTLS12})
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return agentv1.NewAgentServiceClient(conn)
}

// tlsDatabaseNodes starts two replicas of the database mode that serve one
// certificate of ca, which names the host podium.test and no IP, as a
// Deployment's replicas share the Secret of their Service's certificate, and
// forward with tls.forward's CA file, forwardCA's, and server name,
// podium.test. It returns the leader and the follower, once the leader's store
// meta exists.
func tlsDatabaseNodes(t *testing.T, ca, forwardCA *testCA) (leader, follower *clusterNode) {
	t.Helper()
	certFile, keyFile := ca.issue(t, "podium.test")
	nodes := databaseNodes(t, pgtest.NewDatabase(t), loopbackIPs(t, 2)...)
	for _, n := range nodes {
		n.cfg.TLS.Server = tlsconf.ServerConfig{CertFile: certFile, KeyFile: keyFile}
		n.cfg.TLS.Forward = tlsconf.ForwardConfig{CAFile: forwardCA.file, ServerName: "podium.test"}
		n.start(t)
	}
	serving(t, nodes...)
	leader, followers := databaseLeader(t, nodes)
	waitFor(t, 10*time.Second, "the leader's store meta", func() bool {
		_, err := leader.app.store.GetStoreMeta(context.Background())
		return err == nil
	})
	return leader, followers[0]
}

// In the database mode, replicas with tls.server forward an agent's calls to
// the leader over TLS, checking its certificate with tls.forward's CA and
// server name: polls that reach the follower over TLS send their heartbeats to
// the leader, which moves the agent's last poll, and the report and the log
// upload that follow land, each served by the leader and counted by the
// follower as a forwarded write. A follower whose tls.forward.ca_file is not
// the CA of the leader's certificate reaches no leader: a poll and a report
// are Unavailable "leader unreachable", with a RetryInfo of two seconds, the
// leader serves neither, and the follower logs why: the certificate does not
// verify.
func TestDatabaseAgentCallsForwardOverTLSByServerName(t *testing.T) {
	t.Run("the nodes' CA", func(t *testing.T) {
		ca := newTestCA(t)
		leader, follower := tlsDatabaseNodes(t, ca, ca)
		ctx := context.Background()
		client := tlsAgentClient(t, follower.cfg.GRPC.Addr, ca)
		resp := registered(t, client, "agent-1")
		first, err := leader.app.store.GetAgent(ctx, "agent-1")
		if err != nil {
			t.Fatalf("the heartbeat on the leader: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
		registered(t, client, "agent-1")
		later, err := leader.app.store.GetAgent(ctx, "agent-1")
		if err != nil || !later.LastSeenAt().After(first.LastSeenAt()) {
			t.Fatalf("the agent's last poll on the leader: %v, %v; want after the first heartbeat's %v", later.LastSeenAt(), err, first.LastSeenAt())
		}
		if polls := len(grpcCalls(t, leader, "Poll")); polls < 2 {
			t.Fatalf("the leader served %d forwarded polls, want the heartbeat of both", polls)
		}
		const forwardedWrites = `podium_forwarded_writes_total{server="grpc"}`
		heartbeats, ok := series(scrapeOps(t, follower.app.ops.Addr()), forwardedWrites)
		if !ok || heartbeats < 2 {
			t.Fatalf("%s's forwarded gRPC writes after the polls: %v, %v; want the heartbeat of each, two at least", follower.id, heartbeats, ok)
		}

		report := &agentv1.ReportRequest{
			AgentId: "agent-1", StoreId: resp.GetStoreId(), AppliedRevision: resp.GetRevision(),
			Tasks: []*agentv1.TaskReport{{Name: "task-1", Uid: "uid-1", Generation: 1}},
		}
		if _, err := client.Report(asAgent(ctx, "agent-1"), report); err != nil {
			t.Fatalf("Report through %s over TLS: %v", follower.id, err)
		}
		line := &agentv1.LogRecord{TaskName: "task-1", TaskUid: "uid-1", Kind: &agentv1.LogRecord_Chunk{Chunk: &taskv1.OutputChunk{
			Generation: 1, Attempt: 1, Stream: taskv1.OutputStreamKind_OUTPUT_STREAM_KIND_STDOUT, Line: []byte("hello"),
		}}}
		if _, err := client.UploadLogs(asAgent(ctx, "agent-1"), &agentv1.UploadLogsRequest{AgentId: "agent-1", Records: []*agentv1.LogRecord{line}}); err != nil {
			t.Fatalf("UploadLogs through %s over TLS: %v", follower.id, err)
		}
		tasks, err := leader.app.store.ListAgentTasks(ctx, "agent-1")
		if err != nil || len(tasks) != 1 || tasks[0].Name() != "task-1" {
			t.Fatalf("the leader holds tasks %v, %v; want the reported one", tasks, err)
		}
		records, err := leader.app.store.ListLogRecords(ctx, storage.LogQuery{AgentID: "agent-1", TaskUID: "uid-1", Limit: 10})
		if err != nil || len(records) != 1 || string(records[0].Line()) != "hello" {
			t.Fatalf("the leader holds log records %v, %v; want the uploaded line", records, err)
		}
		if len(grpcCalls(t, leader, "Report")) != 1 || len(grpcCalls(t, leader, "UploadLogs")) != 1 {
			t.Fatal("the leader did not serve the report and the upload")
		}
		if v, ok := series(scrapeOps(t, follower.app.ops.Addr()), forwardedWrites); !ok || v != heartbeats+2 {
			t.Fatalf("%s's forwarded gRPC writes: %v, %v; want the %v heartbeats and the two writes", follower.id, v, ok, heartbeats)
		}
	})

	t.Run("another CA", func(t *testing.T) {
		ca := newTestCA(t)
		leader, follower := tlsDatabaseNodes(t, ca, newTestCA(t))
		client := tlsAgentClient(t, follower.cfg.GRPC.Addr, ca)
		ctx, cancel := context.WithTimeout(asAgent(context.Background(), "agent-1"), 20*time.Second)
		defer cancel()
		_, pollErr := client.Poll(ctx, agentPoll("agent-1", "", 0))
		_, reportErr := client.Report(ctx, &agentv1.ReportRequest{AgentId: "agent-1", StoreId: strings.Repeat("e", 32), AppliedRevision: 1})
		for what, err := range map[string]error{"Poll": pollErr, "Report": reportErr} {
			unavailableWithRetry(t, what+" through "+follower.id+", which does not trust the leader's CA", err)
			if msg := grpcstatus.Convert(err).Message(); msg != "leader unreachable" {
				t.Fatalf("%s through %s: %q, want leader unreachable", what, follower.id, msg)
			}
			if served := grpcCalls(t, leader, what); len(served) != 0 {
				t.Fatalf("the leader served %d %s calls, want none", len(served), what)
			}
			why := false
			for _, line := range follower.logged(t, map[string]any{"message": "grpc request", "method": "/solti.agent.v1.AgentService/" + what}) {
				reason, _ := line.fields["error"].(string)
				why = why || strings.Contains(reason, "certificate")
			}
			if !why {
				t.Fatalf("%s logged no %s whose error says the leader's certificate does not verify", follower.id, what)
			}
		}
	})
}
