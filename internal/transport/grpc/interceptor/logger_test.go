package interceptor

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// logSink collects what a logger writes; the server's goroutines write while the
// test reads it.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

// levels returns the level of every line logged with message.
func (s *logSink) levels(t *testing.T, message string) []string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var levels []string
	for _, line := range strings.Split(strings.TrimSpace(s.buf.String()), "\n") {
		var entry struct{ Level, Message string }
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Message == message {
			levels = append(levels, entry.Level)
		}
	}
	return levels
}

// UnaryLogger logs a call at INFO, and one that fails at ERROR, except an
// Unavailable that tells the caller to come back, which it logs at WARN: the
// "not the leader" answer with the x-leader hint, a routing condition and not a
// failure of the node, as the HTTP access log has it for a 503 with X-Leader,
// and an Unavailable with RetryInfo: UnaryLeader's own answers, "leader
// unreachable" and "not the leader" without a hint, and a handler's, as the
// agent API answers a call a node cannot serve yet. A follower passes on the
// answer of a node it forwarded to, that node's hint and details included, and
// logs it at WARN too, and so does a handler whose call met a leadership error
// after UnaryLeader passed it on, and that answers it with HintLeader, which
// gives the hint of the leader the node knows by then. An Unavailable with
// neither stays an ERROR, such as a handler's when no leader is known.
func TestUnaryLoggerLogsRoutingAnswersAtWarn(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := l.Addr().(*net.TCPAddr).Port // nothing listens there once l is closed
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		node  func(t *testing.T, logged grpc.UnaryServerInterceptor) *node // the node called, logging with logged
		code  codes.Code
		hint  string
		level string
	}{
		{"a write on a follower", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			return serve(t, nil, logged, UnaryLeader(&leaderStub{leader: "10.0.0.1:7000"}, LeaderOptions{Port: 50051}))
		}, codes.Unavailable, "10.0.0.1:50051", "warn"},
		{"a routing answer it forwards on", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			// A node that takes yet another for the leader, and refuses a forwarded call.
			other := serve(t, nil, UnaryLeader(&leaderStub{leader: "10.0.0.3:7000"}, LeaderOptions{Port: 50051, Forwarder: reportForwarder(t)}))
			return serve(t, nil, logged, UnaryLeader(&leaderStub{leader: "127.0.0.1:7000"}, LeaderOptions{Port: other.port, Forwarder: reportForwarder(t)}))
		}, codes.Unavailable, "10.0.0.3:50051", "warn"},
		{"a forward the leader never answers", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			return serve(t, nil, logged, UnaryLeader(&leaderStub{leader: "127.0.0.1:7000"}, LeaderOptions{Port: unreachable, Forwarder: reportForwarder(t)}))
		}, codes.Unavailable, "127.0.0.1:" + strconv.Itoa(unreachable), "warn"},
		{"a write on a follower that knows no leader", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			return serve(t, nil, logged, UnaryLeader(&leaderStub{}, LeaderOptions{Port: 50051}))
		}, codes.Unavailable, "", "warn"},
		{"an Unavailable with RetryInfo of the handler", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			return serve(t, retryInfo(t, codes.Unavailable), logged, UnaryLeader(&leaderStub{leading: true}, LeaderOptions{Port: 50051}))
		}, codes.Unavailable, "", "warn"},
		{"an Unavailable with RetryInfo of the leader, forwarded", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			leader := serve(t, retryInfo(t, codes.Unavailable), UnaryLeader(&leaderStub{leading: true}, LeaderOptions{Port: 50051}))
			return serve(t, nil, logged, UnaryLeader(&leaderStub{leader: "127.0.0.1:7000"}, LeaderOptions{Port: leader.port, Forwarder: reportForwarder(t)}))
		}, codes.Unavailable, "", "warn"},
		{"an Unavailable of the handler", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			return serve(t, status.Error(codes.Unavailable, "unavailable"), logged, UnaryLeader(&leaderStub{leading: true}, LeaderOptions{Port: 50051}))
		}, codes.Unavailable, "", "error"},
		{"a leadership error of the handler", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			leadership := &leaderStub{leading: true, leader: "10.0.0.1:7000"}
			lost := func(ctx context.Context) {
				leadership.stepDown("10.0.0.2:7000")
				HintLeader(ctx)
			}
			return serveDuring(t, lost, status.Error(codes.Unavailable, "unavailable"), logged, UnaryLeader(leadership, LeaderOptions{Port: 50051}))
		}, codes.Unavailable, "10.0.0.2:50051", "warn"},
		{"a leadership error of the handler, no leader known", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			leadership := &leaderStub{leading: true, leader: "10.0.0.1:7000"}
			lost := func(ctx context.Context) {
				leadership.stepDown("")
				HintLeader(ctx)
			}
			return serveDuring(t, lost, status.Error(codes.Unavailable, "unavailable"), logged, UnaryLeader(leadership, LeaderOptions{Port: 50051}))
		}, codes.Unavailable, "", "error"},
		{"another error", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			return serve(t, status.Error(codes.Unauthenticated, "agent authentication failed"), logged, UnaryLeader(&leaderStub{leading: true}, LeaderOptions{Port: 50051}))
		}, codes.Unauthenticated, "", "error"},
		{"a success", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			return serve(t, nil, logged, UnaryLeader(&leaderStub{leading: true}, LeaderOptions{Port: 50051}))
		}, codes.OK, "", "info"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &logSink{}
			n := tc.node(t, UnaryLogger(zerolog.New(logs)))
			var header metadata.MD
			_, err := n.client(t).Report(context.Background(), reportRequest(), grpc.Header(&header))
			if status.Code(err) != tc.code {
				t.Fatalf("Report: %v, want %v", err, tc.code)
			}
			if got := header.Get(LeaderKey); (tc.hint == "" && len(got) != 0) || (tc.hint != "" && (len(got) != 1 || got[0] != tc.hint)) {
				t.Fatalf("x-leader %q, want %q", got, tc.hint)
			}
			if got := logs.levels(t, "grpc request"); len(got) != 1 || got[0] != tc.level {
				t.Fatalf("logged the call at %v, want once at %s", got, tc.level)
			}
		})
	}
}

// retryInfo is an error with code and the RetryInfo that a throttle carries, as
// status.Throttled builds it.
func retryInfo(t *testing.T, code codes.Code) error {
	t.Helper()
	st, err := status.New(code, "slow down").WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	return st.Err()
}

// A ResourceExhausted that carries RetryInfo is a throttle: a client sent more
// than its share and was told when to come back, which any client can cause at
// will, so UnaryLogger logs it at DEBUG, one line per call, not as the ERROR of a
// failed call. Any other ResourceExhausted stays an ERROR, and only
// ResourceExhausted is a throttle: RetryInfo on a code other than it and
// Unavailable leaves an ERROR. A follower passes on the leader's answer with its
// details, and logs a forwarded throttle at DEBUG too.
func TestUnaryLoggerLogsAThrottleAtDebug(t *testing.T) {
	for _, tc := range []struct {
		name  string
		node  func(t *testing.T, logged grpc.UnaryServerInterceptor) *node // the node called, logging with logged
		code  codes.Code
		level string
	}{
		{"a throttle of the handler", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			return serve(t, retryInfo(t, codes.ResourceExhausted), logged, UnaryLeader(&leaderStub{leading: true}, LeaderOptions{Port: 50051}))
		}, codes.ResourceExhausted, "debug"},
		{"a throttle of the leader, forwarded", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			leader := serve(t, retryInfo(t, codes.ResourceExhausted), UnaryLeader(&leaderStub{leading: true}, LeaderOptions{Port: 50051}))
			return serve(t, nil, logged, UnaryLeader(&leaderStub{leader: "127.0.0.1:7000"}, LeaderOptions{Port: leader.port, Forwarder: reportForwarder(t)}))
		}, codes.ResourceExhausted, "debug"},
		{"a ResourceExhausted without RetryInfo", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			return serve(t, status.Error(codes.ResourceExhausted, "rate limited"), logged, UnaryLeader(&leaderStub{leading: true}, LeaderOptions{Port: 50051}))
		}, codes.ResourceExhausted, "error"},
		{"RetryInfo on another code", func(t *testing.T, logged grpc.UnaryServerInterceptor) *node {
			return serve(t, retryInfo(t, codes.Aborted), logged, UnaryLeader(&leaderStub{leading: true}, LeaderOptions{Port: 50051}))
		}, codes.Aborted, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &logSink{}
			n := tc.node(t, UnaryLogger(zerolog.New(logs)))
			if _, err := n.client(t).Report(context.Background(), reportRequest()); status.Code(err) != tc.code {
				t.Fatalf("Report: %v, want %v", err, tc.code)
			}
			if got := logs.levels(t, "grpc request"); len(got) != 1 || got[0] != tc.level {
				t.Fatalf("logged the call at %v, want once at %s", got, tc.level)
			}
		})
	}
}

// A grpc.health.v1 call is logged at DEBUG, whatever its answer: supervisors and
// load balancers probe every few seconds, as they probe the ops listener, which
// logs nothing per request, and a probe that names an unknown service must not
// write an ERROR each time. A Watch is logged when its stream ends, at DEBUG
// too.
func TestHealthCallsAreLoggedAtDebug(t *testing.T) {
	logs := &logSink{}
	logger := zerolog.New(logs)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(
		grpc.ChainUnaryInterceptor(UnaryRequestID(), UnaryLogger(logger)),
		grpc.ChainStreamInterceptor(StreamRequestID(), StreamLogger(logger)),
	)
	healthpb.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///"+lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := healthpb.NewHealthClient(conn)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if resp, err := client.Check(ctx, &healthpb.HealthCheckRequest{}); err != nil || resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("Check: %v, %v; want SERVING", resp, err)
	}
	if _, err := client.Check(ctx, &healthpb.HealthCheckRequest{Service: "unknown.Service"}); status.Code(err) != codes.NotFound {
		t.Fatalf("Check of an unknown service: %v, want NotFound", err)
	}
	if got := logs.levels(t, "grpc request"); len(got) != 2 || got[0] != "debug" || got[1] != "debug" {
		t.Fatalf("logged the checks at %v, want twice at debug", got)
	}

	watchCtx, endWatch := context.WithCancel(ctx)
	stream, err := client.Watch(watchCtx, &healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("first Watch message: %v", err)
	}
	endWatch()
	deadline := time.Now().Add(5 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for len(logs.levels(t, "grpc stream")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the end of the Watch stream was not logged within 5s")
		}
		<-tick.C
	}
	if got := logs.levels(t, "grpc stream"); len(got) != 1 || got[0] != "debug" {
		t.Fatalf("logged the Watch at %v, want once at debug", got)
	}
}
