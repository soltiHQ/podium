package app

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/buildinfo"
)

// scrapeOps returns the exposition that GET /metrics of the ops listener at addr
// answers, with no credentials.
func scrapeOps(t *testing.T, addr string) string {
	t.Helper()
	status, body, err := get(addr, "/metrics", nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET /metrics: %d, %v\n%s", status, err, body)
	}
	return body
}

// series returns the value of the sample whose name and labels are exactly series,
// such as `podium_agents{status="active"}`: the labels sorted by name, as the
// exposition writes them.
func series(body, series string) (float64, bool) {
	for _, line := range strings.Split(body, "\n") {
		if rest, ok := strings.CutPrefix(line, series+" "); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
			return v, err == nil
		}
	}
	return 0, false
}

// seriesOf returns the lines of body that start with prefix.
func seriesOf(body, prefix string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, prefix) {
			out = append(out, line)
		}
	}
	return out
}

// storeAgent stores an active agent id in the store of a running app.
func storeAgent(t *testing.T, r *runningApp, id string) {
	t.Helper()
	ag, err := model.NewAgent(id, id)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.app.store.UpsertAgent(context.Background(), ag); err != nil {
		t.Fatal(err)
	}
}

// The ops listener serves the exposition without credentials, which has the
// build, the Go runtime, the inventory and the requests of the listeners that
// answered; the UI listener does not serve it.
func TestMetricsExposition(t *testing.T) {
	r := startApp(t, nil, nil)
	ops, ui := r.app.ops.Addr, r.app.ui.Addr
	waitFor(t, 10*time.Second, "the listeners bind", func() bool { return ops() != "" && ui() != "" && r.app.grpc.Addr() != "" })
	opsAnswers(t, ops(), "/readyz", 200, "ok")
	if _, _, err := get(ui(), "/login", nil); err != nil {
		t.Fatal(err)
	}
	storeAgent(t, r, "agent-1")
	conn, err := grpc.NewClient("passthrough:///"+r.app.grpc.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err = healthpb.NewHealthClient(conn).Check(context.Background(), &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatalf("health check: %v", err)
	}

	body := scrapeOps(t, ops())
	for _, want := range []string{
		`podium_build_info{commit=`,
		`go_goroutines `,
		`podium_agents{status="active"} 1`,
		`podium_agents{status="inactive"} 0`,
		`podium_rollouts{status="pending"} 0`,
		`podium_http_requests_total{code="200",method="GET",route="/login",server="ui"} 1`,
		`podium_grpc_requests_total{code="OK",method="/grpc.health.v1.Health/Check"} 1`,
		"podium_store_failed 0",
		`podium_forwarded_writes_total{server="ui"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the exposition lacks %q", want)
		}
	}
	for _, absent := range []string{"podium_raft_", "podium_database_"} {
		if strings.Contains(body, absent) {
			t.Errorf("a memory node exposes %s", absent)
		}
	}
	// The build info names this binary, and the exposition holds no secret.
	info := buildinfo.Read()
	commit := info.Commit
	if commit == "" {
		commit = "unknown"
	}
	if v, ok := series(body, fmt.Sprintf(`podium_build_info{commit=%q,goversion=%q,version=%q}`, commit, info.GoVersion, info.Version)); !ok || v != 1 {
		t.Errorf("podium_build_info of this build: %v, %v; want 1", v, ok)
	}
	for _, secret := range []string{r.cfg.Auth.JWTSecret} {
		if strings.Contains(body, secret) {
			t.Errorf("the exposition shows %q", secret)
		}
	}
	// The UI listener does not serve the ops routes.
	if status, body, err := get(ui(), "/metrics", nil); err != nil || strings.Contains(body, "podium_build_info") {
		t.Errorf("GET /metrics on the UI listener: %d, %v, an exposition", status, err)
	}
}

// No label takes the value of a path or of an agent: after 1000 unknown paths on
// the UI listener there is one series for them, and with 50 agents stored no
// agent ID appears anywhere.
func TestMetricsLabelsAreBounded(t *testing.T) {
	r := startApp(t, nil, nil)
	waitFor(t, 10*time.Second, "the listeners bind", func() bool { return r.app.ops.Addr() != "" && r.app.ui.Addr() != "" })

	rng := rand.New(rand.NewPCG(7, 8))
	for i := range 1000 {
		path := fmt.Sprintf("/%x/%d", rng.Uint64(), i)
		if _, _, err := get(r.app.ui.Addr(), path, nil); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 50 {
		storeAgent(t, r, fmt.Sprintf("agent-secret-%02d", i))
	}

	body := scrapeOps(t, r.app.ops.Addr())
	if strings.Contains(body, "agent-secret-") {
		t.Fatal("an agent ID reached the exposition")
	}
	var routes []string
	for _, line := range seriesOf(body, "podium_http_requests_total{") {
		if strings.Contains(line, `server="ui"`) && strings.Contains(line, `method="GET"`) {
			routes = append(routes, line)
		}
	}
	if len(routes) != 1 {
		t.Errorf("ui: %d series for 1000 unknown GET paths, want 1: %v", len(routes), routes)
	}
	if v, _ := series(body, `podium_agents{status="active"}`); v != 50 {
		t.Errorf("active agents %v, want 50", v)
	}
}

// With three nodes, the leader exposes its raft state, term and indexes, the
// followers theirs and the time since the leader last spoke, and all of them the
// two other voters; a write commits through raft on the leader, which times it, and
// a follower's inventory is its local replica. No label names a node.
func TestRaftMetricsOnLeaderAndFollower(t *testing.T) {
	nodes := clusterNodes(t, "n1", "n2", "n3")
	for _, n := range nodes {
		n.start(t)
	}
	for _, n := range nodes {
		waitFor(t, 10*time.Second, n.id+" binds its ops listener", func() bool { return n.app.ops.Addr() != "" })
		opsAnswers(t, n.app.ops.Addr(), "/readyz", 200, "ok")
	}
	var leader *clusterNode
	waitFor(t, 10*time.Second, "one leader", func() bool {
		leader = nil
		for _, n := range nodes {
			if n.app.leadership.AmLeader() {
				if leader != nil {
					return false
				}
				leader = n
			}
		}
		return leader != nil
	})
	ag, err := model.NewAgent("agent-1", "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "a write through the leader", func() bool {
		err := leader.app.store.UpsertAgent(context.Background(), ag)
		return err == nil
	})

	for _, n := range nodes {
		wantState, otherState := "follower", "leader"
		if n == leader {
			wantState, otherState = "leader", "follower"
		}
		waitFor(t, 10*time.Second, n.id+" shows the write and a contact with the leader", func() bool {
			body := scrapeOps(t, n.app.ops.Addr())
			agents, _ := series(body, `podium_agents{status="active"}`)
			_, contact := series(body, `podium_raft_last_contact_seconds`)
			return agents == 1 && (n == leader) != contact
		})
		body := scrapeOps(t, n.app.ops.Addr())
		for _, want := range []string{
			`podium_raft_state{state="` + wantState + `"} 1`,
			`podium_raft_state{state="` + otherState + `"} 0`,
			`podium_raft_state{state="candidate"} 0`,
			`podium_raft_peers 2`,
		} {
			if !strings.Contains(body, want+"\n") {
				t.Errorf("%s: the exposition lacks %q", n.id, want)
			}
		}
		for _, name := range []string{"podium_raft_term", "podium_raft_last_index", "podium_raft_applied_index"} {
			if v, ok := series(body, name); !ok || v < 1 {
				t.Errorf("%s: %s = %v, %v; want at least 1", n.id, name, v, ok)
			}
		}
		if v, ok := series(body, `podium_raft_last_contact_seconds`); n != leader && (!ok || v < 0 || v > 5) {
			t.Errorf("%s: last contact %v, %v; want a few seconds at most", n.id, v, ok)
		}
		for _, line := range seriesOf(body, "podium_raft_") {
			if strings.Contains(line, "n1") || strings.Contains(line, "n2") || strings.Contains(line, "n3") || strings.Contains(line, "127.0.0.1") {
				t.Errorf("%s: a raft series names a node: %s", n.id, line)
			}
		}
		commits, _ := series(body, `podium_store_commit_duration_seconds_count{backend="raft"}`)
		if n == leader && commits < 1 {
			t.Errorf("the leader timed %v raft commits, want at least 1", commits)
		}
		if n != leader && commits != 0 {
			t.Errorf("%s: a follower timed %v raft commits, want 0", n.id, commits)
		}
	}
}
