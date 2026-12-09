package interceptor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	"github.com/soltiHQ/control-plane/internal/cluster"
)

// leaderStub is a leadership whose leader a test can move.
type leaderStub struct {
	mu      sync.Mutex
	leading bool
	leader  string // the raft address of the leader, "" while none is known
}

func (l *leaderStub) AmLeader() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.leading
}

func (l *leaderStub) CurrentLeader() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.leader
}

func (*leaderStub) WhenLeader(ctx context.Context, _ func(context.Context) error) error {
	<-ctx.Done()
	return nil
}

func (l *leaderStub) moveTo(leader string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.leader = leader
}

// stepDown makes a leading stub a follower of leader, "" for none known.
func (l *leaderStub) stepDown(leader string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.leading, l.leader = false, leader
}

// served is a call a node served: the metadata and the deadline it got, and
// whether it was marked forwarded (IsForwarded).
type served struct {
	md          metadata.MD
	deadline    time.Time
	hasDeadline bool
	forwarded   bool
}

// agentService is an AgentService that records the reports it serves and answers
// them with answer, or with success when answer is nil, after during, when set.
type agentService struct {
	agentv1.UnimplementedAgentServiceServer
	calls  chan served
	answer error
	during func(ctx context.Context)
}

func (d *agentService) Report(ctx context.Context, _ *agentv1.ReportRequest) (*agentv1.ReportResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	deadline, ok := ctx.Deadline()
	d.calls <- served{md: md.Copy(), deadline: deadline, hasDeadline: ok, forwarded: IsForwarded(ctx)}
	if d.during != nil {
		d.during(ctx)
	}
	if d.answer != nil {
		return nil, d.answer
	}
	return &agentv1.ReportResponse{}, nil
}

// Poll records the poll it serves as Report does, and answers it with answer,
// or with the schemas it wants of the agent.
func (d *agentService) Poll(ctx context.Context, req *agentv1.PollRequest) (*agentv1.PollResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	deadline, ok := ctx.Deadline()
	d.calls <- served{md: md.Copy(), deadline: deadline, hasDeadline: ok, forwarded: IsForwarded(ctx)}
	if d.answer != nil {
		return nil, d.answer
	}
	return &agentv1.PollResponse{WantSchemas: []string{"wanted-by-" + req.GetId()}}, nil
}

// countingListener counts the connections it accepted and those of them closed
// since.
type countingListener struct {
	net.Listener
	accepted, closed atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.accepted.Add(1)
	return &countedConn{Conn: conn, closed: &l.closed}, nil
}

type countedConn struct {
	net.Conn
	once   sync.Once
	closed *atomic.Int32
}

func (c *countedConn) Close() error {
	c.once.Do(func() { c.closed.Add(1) })
	return c.Conn.Close()
}

// node is a gRPC agent service server on a loopback port.
type node struct {
	port     int
	service  *agentService
	listener *countingListener
}

// serve serves an agent service that answers with answer behind the interceptors,
// after UnaryRequestID as in the server, and returns its node.
func serve(t *testing.T, answer error, interceptors ...grpc.UnaryServerInterceptor) *node {
	t.Helper()
	return serveDuring(t, nil, answer, interceptors...)
}

// serveDuring is serve with an agent service that runs during before it answers.
func serveDuring(t *testing.T, during func(context.Context), answer error, interceptors ...grpc.UnaryServerInterceptor) *node {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	n := &node{
		port:     lis.Addr().(*net.TCPAddr).Port,
		service:  &agentService{calls: make(chan served, 16), answer: answer, during: during},
		listener: &countingListener{Listener: lis},
	}
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(append([]grpc.UnaryServerInterceptor{UnaryRequestID()}, interceptors...)...))
	agentv1.RegisterAgentServiceServer(srv, n.service)
	go func() { _ = srv.Serve(n.listener) }()
	t.Cleanup(srv.Stop)
	return n
}

// client dials n.
func (n *node) client(t *testing.T) agentv1.AgentServiceClient {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///127.0.0.1:"+strconv.Itoa(n.port), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return agentv1.NewAgentServiceClient(conn)
}

// reportForwarder forwards Report, as the composition root does.
func reportForwarder(t *testing.T) *Forwarder {
	t.Helper()
	f := NewForwarder(false, nil, map[string]ForwardFunc{
		agentv1.AgentService_Report_FullMethodName: func(ctx context.Context, conn grpc.ClientConnInterface, req any, opts ...grpc.CallOption) (any, error) {
			return agentv1.NewAgentServiceClient(conn).Report(ctx, req.(*agentv1.ReportRequest), opts...)
		},
	})
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// followerOf serves a follower of leadership that forwards with forwarder to
// port, and fails the test when it serves a write itself. refused, when given,
// hears each write it refuses.
func followerOf(t *testing.T, leadership *leaderStub, port int, forwarder *Forwarder, refused ...func(string)) *node {
	t.Helper()
	// The stub's view of the leader moves only when a test moves it: no wait for a handover.
	opts := LeaderOptions{Port: port, Forwarder: forwarder, HandoverWait: -1}
	if len(refused) > 0 {
		opts.Refused = refused[0]
	}
	n := serve(t, nil, UnaryLeader(leadership, opts))
	t.Cleanup(func() {
		if len(n.service.calls) > 0 && !leadership.AmLeader() {
			t.Error("the follower served a write itself")
		}
	})
	return n
}

// next is the next call n served, or a failure after a second.
func (n *node) next(t *testing.T) served {
	t.Helper()
	select {
	case s := <-n.service.calls:
		return s
	case <-time.After(time.Second):
		t.Fatal("the node served no call")
		return served{}
	}
}

func reportRequest() *agentv1.ReportRequest {
	return &agentv1.ReportRequest{AgentId: "agent-1"}
}

// A follower forwards a write to the leader with authorization unchanged, its
// request ID, x-forwarded-for with the caller's peer appended to what the call
// carried, and the mark of a forwarded call, and nothing else of the call's
// metadata. The leader's answer, an error included, is the follower's.
func TestUnaryLeaderForwardsAWriteWithItsMetadata(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer error // the leader's
	}{
		{"the leader's success", nil},
		{"the leader's error", status.Error(codes.Unauthenticated, "agent authentication failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leader := serve(t, tc.answer)
			follower := followerOf(t, &leaderStub{leader: "127.0.0.1:7000"}, leader.port, reportForwarder(t),
				func(string) { t.Error("the follower refused a write it forwards, whatever the leader answered") })
			ctx := metadata.AppendToOutgoingContext(context.Background(),
				"authorization", "Bearer agent-token",
				"x-forwarded-for", "198.51.100.7",
				"x-request-id", "request-1",
				"x-other", "not forwarded",
			)
			resp, err := follower.client(t).Report(ctx, reportRequest())
			if tc.answer == nil && (err != nil || resp == nil) {
				t.Fatalf("Report through the follower: %v %v, want the leader's success", resp, err)
			}
			if tc.answer != nil && (status.Code(err) != codes.Unauthenticated || status.Convert(err).Message() != "agent authentication failed") {
				t.Fatalf("Report through the follower: %v, want the leader's %v", err, tc.answer)
			}
			md := leader.next(t).md
			for key, want := range map[string]string{
				"authorization":   "Bearer agent-token",
				"x-forwarded-for": "198.51.100.7, 127.0.0.1",
				"x-request-id":    "request-1",
				ForwardedKey:      "1",
			} {
				if got := md.Get(key); len(got) != 1 || got[0] != want {
					t.Errorf("the leader got %s %q, want %q", key, got, want)
				}
			}
			if got := md.Get("x-other"); len(got) != 0 {
				t.Errorf("the leader got x-other %q, which the follower must not forward", got)
			}
		})
	}
}

// A forwarded call has the caller's deadline, and none when the caller set none:
// the follower adds no deadline of its own.
func TestForwardedCallKeepsTheCallersDeadline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration // the caller's, 0 for none
	}{
		{"a caller with a deadline", 7 * time.Second},
		{"a caller without one", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leader := serve(t, nil)
			client := followerOf(t, &leaderStub{leader: "127.0.0.1:7000"}, leader.port, reportForwarder(t)).client(t)
			ctx := context.Background()
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}
			if _, err := client.Report(ctx, reportRequest()); err != nil {
				t.Fatal(err)
			}
			got := leader.next(t)
			want, has := ctx.Deadline()
			if got.hasDeadline != has {
				t.Fatalf("the leader's call has a deadline: %v, want %v", got.hasDeadline, has)
			}
			// gRPC sends the time left, so the leader's deadline is the caller's
			// give or take the time the call travelled.
			if has && (got.deadline.Before(want.Add(-time.Second)) || got.deadline.After(want.Add(time.Second))) {
				t.Fatalf("the leader's deadline is %s, want the caller's %s", got.deadline, want)
			}
		})
	}
}

// waitConns polls until the listener of n has accepted and closed the given
// numbers of connections, and fails the test when it has not within 5s.
func waitConns(t *testing.T, n *node, accepted, closed int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for n.listener.accepted.Load() != accepted || n.listener.closed.Load() != closed {
		if time.Now().After(deadline) {
			t.Fatalf("the leader accepted %d connections and saw %d close, want %d and %d", n.listener.accepted.Load(), n.listener.closed.Load(), accepted, closed)
		}
		<-tick.C
	}
}

// A follower forwards over one connection for as long as the leader keeps its
// address, opens another when the leader moves and closes the former leader's,
// and closes its last one on Close: a forward after that fails as one that
// cannot reach the leader.
func TestForwarderKeepsOneConnectionPerLeader(t *testing.T) {
	leader := serve(t, nil) // the leader, known as 127.0.0.1 first, and then as localhost
	leadership := &leaderStub{leader: "127.0.0.1:7000"}
	forwarder := reportForwarder(t)
	refused := 0
	client := followerOf(t, leadership, leader.port, forwarder, func(method string) {
		if method != agentv1.AgentService_Report_FullMethodName {
			t.Errorf("Refused heard method %q, want the Report's", method)
		}
		refused++
	}).client(t)
	ctx := context.Background()
	report := func() error {
		_, err := client.Report(ctx, reportRequest())
		return err
	}
	for range 3 {
		if err := report(); err != nil {
			t.Fatal(err)
		}
		leader.next(t)
	}
	waitConns(t, leader, 1, 0)

	leadership.moveTo("localhost:7000")
	if err := report(); err != nil {
		t.Fatal(err)
	}
	leader.next(t)
	waitConns(t, leader, 2, 1)

	if err := forwarder.Close(); err != nil {
		t.Fatal(err)
	}
	waitConns(t, leader, 2, 2)
	if refused != 0 {
		t.Fatalf("Refused called %d times for the forwards the leader answered", refused)
	}
	if err := report(); status.Code(err) != codes.Unavailable || status.Convert(err).Message() != "leader unreachable" {
		t.Fatalf("Report after Close: %v, want Unavailable leader unreachable", err)
	}
	waitConns(t, leader, 2, 2)
	if refused != 1 {
		t.Fatalf("Refused called %d times for the forward that could not reach the leader, want once", refused)
	}
}

// A follower answers a write it does not get an answer to from the leader with
// Unavailable, a RetryInfo of two seconds, and the x-leader hint whenever it
// can derive the leader's gRPC address: the host of the leader's raft address
// with the port of its own gRPC listener. A write it forwards and the leader
// never answers is "leader unreachable"; any other is "not the leader", a call
// another node forwarded included, which goes no further. Reads, and writes on
// the leader, are served where they arrive.
func TestUnaryLeaderAnswersWithTheLeadersGRPCAddress(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := l.Addr().(*net.TCPAddr).Port // nothing listens there once l is closed
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	leader := serve(t, nil) // reached by no case: it fails the test if it serves one
	t.Cleanup(func() {
		if len(leader.service.calls) > 0 {
			t.Error("a call reached the leader")
		}
	})
	for _, tc := range []struct {
		name       string
		leadership *leaderStub
		port       int
		forward    bool        // the follower has a forwarder
		isWrite    bool        // Report is a write
		incoming   metadata.MD // the metadata of the call
		code       codes.Code
		message    string
		hint       string // x-leader, "" for none
	}{
		{"an unreachable leader", &leaderStub{leader: "127.0.0.1:7000"}, unreachable, true, true, nil, codes.Unavailable, "leader unreachable", "127.0.0.1:" + strconv.Itoa(unreachable)},
		{"a call another node forwarded", &leaderStub{leader: "127.0.0.1:7000"}, leader.port, true, true, metadata.Pairs(ForwardedKey, "1"), codes.Unavailable, "not the leader", "127.0.0.1:" + strconv.Itoa(leader.port)},
		{"a call marked with an empty value", &leaderStub{leader: "127.0.0.1:7000"}, leader.port, true, true, metadata.Pairs(ForwardedKey, ""), codes.Unavailable, "not the leader", "127.0.0.1:" + strconv.Itoa(leader.port)},
		{"no leader known", &leaderStub{}, leader.port, true, true, nil, codes.Unavailable, "not the leader", ""},
		{"no port known", &leaderStub{leader: "127.0.0.1:7000"}, 0, true, true, nil, codes.Unavailable, "not the leader", ""},
		{"a write it does not forward", &leaderStub{leader: "10.0.0.1:7000"}, 50051, false, true, nil, codes.Unavailable, "not the leader", "10.0.0.1:50051"},
		{"an IPv6 leader", &leaderStub{leader: "[fd00::1]:7000"}, 50051, false, true, nil, codes.Unavailable, "not the leader", "[fd00::1]:50051"},
		{"a leader known by its host name", &leaderStub{leader: "podium-0.podium:7000"}, 50051, false, true, nil, codes.Unavailable, "not the leader", "podium-0.podium:50051"},
		{"a read", &leaderStub{leader: "127.0.0.1:7000"}, leader.port, true, false, nil, codes.OK, "", ""},
		{"a write on the leader", &leaderStub{leading: true}, leader.port, true, true, nil, codes.OK, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var forwarder *Forwarder
			if tc.forward {
				forwarder = reportForwarder(t)
			}
			refused := 0
			opts := LeaderOptions{Port: tc.port, Forwarder: forwarder, IsWrite: func(string) bool { return tc.isWrite }, Refused: func(string) { refused++ }, HandoverWait: -1}
			n := serve(t, nil, UnaryLeader(tc.leadership, opts))
			ctx := context.Background()
			if tc.incoming != nil {
				ctx = metadata.NewOutgoingContext(ctx, tc.incoming)
			}
			var header metadata.MD
			_, err := n.client(t).Report(ctx, reportRequest(), grpc.Header(&header))
			if status.Code(err) != tc.code || (err != nil && status.Convert(err).Message() != tc.message) {
				t.Fatalf("Report: %v, want %v %q", err, tc.code, tc.message)
			}
			if delay, ok := retryDelay(err); err != nil && (!ok || delay != 2*time.Second) {
				t.Fatalf("Report: RetryInfo %v (%v), want 2s", delay, ok)
			}
			if got := header.Get(LeaderKey); (tc.hint == "" && len(got) != 0) || (tc.hint != "" && (len(got) != 1 || got[0] != tc.hint)) {
				t.Fatalf("x-leader %q, want %q", got, tc.hint)
			}
			if local := len(n.service.calls) == 1; local != (tc.code == codes.OK) {
				t.Fatalf("the node served the call itself: %v, want %v", local, tc.code == codes.OK)
			}
			// Each answer the node gives for itself is one refusal; a call it serves is none.
			if want := map[bool]int{true: 0, false: 1}[tc.code == codes.OK]; refused != want {
				t.Fatalf("Refused called %d times, want %d", refused, want)
			}
		})
	}
}

// retryDelay returns the RetryInfo delay of err, and whether it carries one.
func retryDelay(err error) (time.Duration, bool) {
	for _, detail := range status.Convert(err).Details() {
		if info, ok := detail.(*errdetails.RetryInfo); ok {
			return info.GetRetryDelay().AsDuration(), true
		}
	}
	return 0, false
}

// headerStream is a server stream that keeps the header metadata set on it.
type headerStream struct {
	grpc.ServerStream
	header metadata.MD
}

func (s *headerStream) SetHeader(md metadata.MD) error {
	s.header = metadata.Join(s.header, md)
	return nil
}

func (*headerStream) Context() context.Context { return context.Background() }

// StreamLeader refuses a write stream on a follower with the x-leader hint of
// UnaryLeader, the leader's gRPC address, and with none when it cannot derive
// it.
func TestStreamLeaderAnswersWithTheLeadersGRPCAddress(t *testing.T) {
	for _, tc := range []struct {
		name       string
		leadership *leaderStub
		hint       string
	}{
		{"a known leader", &leaderStub{leader: "10.0.0.1:7000"}, "10.0.0.1:50051"},
		{"no leader known", &leaderStub{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ss := &headerStream{}
			interceptor := StreamLeader(tc.leadership, LeaderOptions{Port: 50051, IsWrite: func(string) bool { return true }})
			err := interceptor(nil, ss, &grpc.StreamServerInfo{FullMethod: "/solti.test.v1.Test/Watch"}, func(any, grpc.ServerStream) error {
				t.Fatal("a follower served a write stream")
				return nil
			})
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("write stream on a follower: %v, want Unavailable", err)
			}
			if got := ss.header.Get(LeaderKey); (tc.hint == "" && len(got) != 0) || (tc.hint != "" && (len(got) != 1 || got[0] != tc.hint)) {
				t.Fatalf("x-leader %q, want %q", got, tc.hint)
			}
		})
	}
}

// proxyChild marks the child process of TestForwarderIgnoresTheProxyOfTheEnvironment.
const proxyChild = "PODIUM_TEST_FORWARDER_PROXY_CHILD"

// A follower's Forwarder dials the leader itself, never through the proxy that
// HTTPS_PROXY names: through it, the leader would see the proxy as the peer of
// every forwarded call, which it trusts for no forwarding metadata. grpc-go
// reads the variable once per process, so the forward runs in a child process
// whose environment names a proxy, a listener of the test, which then holds no
// connection. The leader is at an address of TEST-NET-1 (RFC 5737), which a
// proxy would be asked for and nothing answers at: a loopback address skips
// any proxy.
func TestForwarderIgnoresTheProxyOfTheEnvironment(t *testing.T) {
	if os.Getenv(proxyChild) != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_, err := reportForwarder(t).forward(metadata.NewIncomingContext(ctx, metadata.MD{}), "192.0.2.1:50051", agentv1.AgentService_Report_FullMethodName, reportRequest())
		fmt.Println("forwarded:", status.Code(err))
		return
	}
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	url := "http://" + proxy.Addr().String()
	child := exec.Command(os.Args[0], "-test.run=^TestForwarderIgnoresTheProxyOfTheEnvironment$")
	child.Env = append(os.Environ(), proxyChild+"=1", "HTTPS_PROXY="+url, "https_proxy="+url, "NO_PROXY=", "no_proxy=")
	out, err := child.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "forwarded:") {
		t.Fatalf("the forward in a child process: %v\n%s", err, out)
	}
	// A connection the child opened to the proxy waits in its backlog, which an
	// accept takes at once; a deadline already past would not try one.
	if err := proxy.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if conn, err := proxy.Accept(); err == nil {
		_ = conn.Close()
		t.Fatal("the Forwarder dialed the leader through the proxy of the environment")
	}
}

// Forwarded hears each write a follower sends to the leader, once, whatever the
// leader answers, one that cannot reach it included; never a read, or a write
// the follower refuses without sending it.
func TestUnaryLeaderCountsTheWritesItForwards(t *testing.T) {
	leader := serve(t, status.Error(codes.InvalidArgument, "refused by the leader"))
	leadership := &leaderStub{leader: "127.0.0.1:7000"}
	forwarder := reportForwarder(t)
	var forwarded, refused atomic.Int32
	opts := LeaderOptions{
		Port: leader.port, Forwarder: forwarder, HandoverWait: -1,
		Forwarded: func() { forwarded.Add(1) }, Refused: func(string) { refused.Add(1) },
	}
	client := serve(t, nil, UnaryLeader(leadership, opts)).client(t)
	ctx := context.Background()
	if _, err := client.Report(ctx, reportRequest()); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("Report: %v, want the leader's InvalidArgument", err)
	}
	leader.next(t)
	if forwarded.Load() != 1 || refused.Load() != 0 {
		t.Fatalf("a write the leader answered: %d forwards and %d refusals heard, want 1 and 0", forwarded.Load(), refused.Load())
	}
	// A call another node forwarded goes no further.
	if _, err := client.Report(metadata.NewOutgoingContext(ctx, metadata.Pairs(ForwardedKey, "1")), reportRequest()); status.Code(err) != codes.Unavailable {
		t.Fatalf("a forwarded Report: %v, want Unavailable", err)
	}
	if forwarded.Load() != 1 || refused.Load() != 1 {
		t.Fatalf("a write forwarded already: %d forwards and %d refusals heard, want 1 and 1", forwarded.Load(), refused.Load())
	}
	if err := forwarder.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Report(ctx, reportRequest()); status.Code(err) != codes.Unavailable {
		t.Fatalf("Report with the forwarder closed: %v, want Unavailable", err)
	}
	if forwarded.Load() != 2 || refused.Load() != 2 {
		t.Fatalf("a write that could not reach the leader: %d forwards and %d refusals heard, want 2 and 2", forwarded.Load(), refused.Load())
	}
}

// stepUp makes the stub lead.
func (l *leaderStub) stepUp() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.leading, l.leader = true, ""
}

// serveAt is serve on the loopback host, at port: an agent service that answers
// every Report with success. It skips the test where host is not a loopback
// address of this machine.
func serveAt(t *testing.T, host string, port int) *node {
	t.Helper()
	lis, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		t.Skipf("cannot listen on %s:%d: %v", host, port, err)
	}
	n := &node{
		port:     lis.Addr().(*net.TCPAddr).Port,
		service:  &agentService{calls: make(chan served, 16)},
		listener: &countingListener{Listener: lis},
	}
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(UnaryRequestID()))
	agentv1.RegisterAgentServiceServer(srv, n.service)
	go func() { _ = srv.Serve(n.listener) }()
	t.Cleanup(srv.Stop)
	return n
}

// A Report whose forward the leader never answers, as at a handover, when the
// leader that left refuses the connection, waits for the follower's view of
// the leader to move: it goes to the next leader once, or this node serves it
// once it leads, a Report being safe to repeat. A Report that reaches a follower
// that knows no leader waits for one the same way. The caller gets that answer
// with no x-leader hint of the leader that left, one forward is counted per
// Report sent, and no refusal. A view that does not move within HandoverWait
// leaves "leader unreachable", with the hint of the leader it tried, or "not
// the leader" without one when none is known; a caller that gives up first
// gets its own deadline, which is no refusal.
func TestUnaryLeaderSendsAReportAgainAfterAHandover(t *testing.T) {
	const gone = "127.0.0.1:7000"
	for _, tc := range []struct {
		name      string
		start     string            // the view's leader at the start
		move      func(*leaderStub) // what becomes of the view 200 ms into the call, nil for nothing
		wait      time.Duration
		deadline  time.Duration // the caller's, 0 for none
		code      codes.Code
		message   string
		next      int // the reports the next leader served
		here      int // the reports this node served
		forwarded int32
		refused   int32
		hint      bool // the answer carries the x-leader hint of the leader that left
		minTook   time.Duration
	}{
		{"to the next leader", gone, func(l *leaderStub) { l.moveTo("127.0.0.2:7000") }, 5 * time.Second, 0, codes.OK, "", 1, 0, 1, 0, false, 200 * time.Millisecond},
		{"to this node", gone, (*leaderStub).stepUp, 5 * time.Second, 0, codes.OK, "", 0, 1, 1, 0, false, 200 * time.Millisecond},
		{"a view that stays", gone, nil, 300 * time.Millisecond, 0, codes.Unavailable, "leader unreachable", 0, 0, 1, 1, true, 300 * time.Millisecond},
		{"a caller that gives up", gone, nil, 5 * time.Second, 300 * time.Millisecond, codes.DeadlineExceeded, "", 0, 0, 1, 0, false, 300 * time.Millisecond},
		{"no leader, then the next leader", "", func(l *leaderStub) { l.moveTo("127.0.0.2:7000") }, 5 * time.Second, 0, codes.OK, "", 1, 0, 1, 0, false, 200 * time.Millisecond},
		{"no leader, then this node", "", (*leaderStub).stepUp, 5 * time.Second, 0, codes.OK, "", 0, 1, 0, 0, false, 200 * time.Millisecond},
		{"no leader comes", "", nil, 300 * time.Millisecond, 0, codes.Unavailable, "not the leader", 0, 0, 0, 1, false, 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The next leader serves at 127.0.0.2, on the port nothing serves at 127.0.0.1.
			next := serveAt(t, "127.0.0.2", 0)
			if probe, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(next.port))); err != nil {
				t.Skipf("port %d is taken on 127.0.0.1: %v", next.port, err)
			} else {
				_ = probe.Close()
			}
			leadership := &leaderStub{leader: tc.start}
			var forwarded, refused atomic.Int32
			opts := LeaderOptions{
				Port: next.port, Forwarder: reportForwarder(t), HandoverWait: tc.wait,
				Forwarded: func() { forwarded.Add(1) }, Refused: func(string) { refused.Add(1) },
			}
			var returned atomic.Bool
			watched := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				defer returned.Store(true)
				return UnaryLeader(leadership, opts)(ctx, req, info, handler)
			}
			here := serve(t, nil, watched)
			if tc.move != nil {
				time.AfterFunc(200*time.Millisecond, func() { tc.move(leadership) })
			}
			ctx := context.Background()
			if tc.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.deadline)
				defer cancel()
			}
			var header metadata.MD
			start := time.Now()
			_, err := here.client(t).Report(ctx, reportRequest(), grpc.Header(&header))
			took := time.Since(start)
			if status.Code(err) != tc.code || (tc.message != "" && status.Convert(err).Message() != tc.message) {
				t.Fatalf("Report: %v, want %v %q", err, tc.code, tc.message)
			}
			// The interceptor of a caller that gave up returns once its context ends, after the caller's.
			for deadline := time.Now().Add(2 * time.Second); !returned.Load() && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
			}
			if len(next.service.calls) != tc.next || len(here.service.calls) != tc.here {
				t.Fatalf("the next leader served %d reports and this node %d, want %d and %d", len(next.service.calls), len(here.service.calls), tc.next, tc.here)
			}
			if forwarded.Load() != tc.forwarded || refused.Load() != tc.refused {
				t.Fatalf("heard %d forwards and %d refusals, want %d and %d", forwarded.Load(), refused.Load(), tc.forwarded, tc.refused)
			}
			hint := header.Get(LeaderKey)
			if want := "127.0.0.1:" + strconv.Itoa(next.port); tc.hint != (len(hint) == 1 && hint[0] == want) || (!tc.hint && len(hint) != 0) {
				t.Fatalf("x-leader %q, want the leader that left: %v", hint, tc.hint)
			}
			if took < tc.minTook {
				t.Fatalf("answered after %s, before %s", took, tc.minTook)
			}
		})
	}
}

// A leader that takes the connection and never speaks gRPC on it, as a node
// that hangs does, fails a forward within about cluster.ForwardDialTimeout,
// which bounds the whole connect, handshakes included, as "leader
// unreachable": the follower does not wait grpc-go's 20 seconds, or the
// caller's whole deadline.
func TestForwarderGivesUpOnALeaderThatNeverAnswers(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = silent.Close() })
	var held []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			conn, err := silent.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			_ = c.Close()
		}
	})
	leadership := &leaderStub{leader: "127.0.0.1:7000"}
	client := followerOf(t, leadership, silent.Addr().(*net.TCPAddr).Port, reportForwarder(t)).client(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := time.Now()
	_, err = client.Report(ctx, reportRequest())
	took := time.Since(start)
	if status.Code(err) != codes.Unavailable || status.Convert(err).Message() != "leader unreachable" {
		t.Fatalf("Report: %v after %s, want Unavailable leader unreachable", err, took)
	}
	if took > 3*cluster.ForwardDialTimeout {
		t.Fatalf("Report failed after %s, want about %s", took, cluster.ForwardDialTimeout)
	}
}

// callingService is an AgentService whose Poll sends the poll to the leader
// with Forwarder.Call, as a follower's agent API does, and hands what Call
// returned to errs. It answers Unavailable when Call fails.
type callingService struct {
	agentv1.UnimplementedAgentServiceServer
	forwarder *Forwarder
	errs      chan error
}

func (c *callingService) Poll(ctx context.Context, req *agentv1.PollRequest) (*agentv1.PollResponse, error) {
	var reply agentv1.PollResponse
	err := c.forwarder.Call(ctx, agentv1.AgentService_Poll_FullMethodName, req, &reply)
	c.errs <- err
	switch {
	case errors.Is(err, ErrNoLeader):
		return nil, status.Error(codes.Unavailable, "no leader answered")
	case err != nil:
		return nil, err
	}
	return &reply, nil
}

// callingFollower serves a callingService behind UnaryLeader with leadership,
// which forwards to port: Poll passes the interceptor, as a read, and the
// service sends it on itself.
func callingFollower(t *testing.T, leadership *leaderStub, port int) (*callingService, agentv1.AgentServiceClient) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	svc := &callingService{forwarder: reportForwarder(t), errs: make(chan error, 4)}
	opts := LeaderOptions{
		Port: port, Forwarder: svc.forwarder, HandoverWait: -1,
		IsWrite: func(method string) bool { return method == agentv1.AgentService_Report_FullMethodName },
	}
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(UnaryRequestID(), UnaryLeader(leadership, opts)))
	agentv1.RegisterAgentServiceServer(srv, svc)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///"+lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return svc, agentv1.NewAgentServiceClient(conn)
}

// Call sends a call to the leader whose gRPC address UnaryLeader derives, the
// one it forwards writes to, with the metadata of a forwarded write: the
// leader sees the call marked forwarded (IsForwarded), with authorization
// unchanged, the request ID and x-forwarded-for with the caller's peer
// appended. The leader's answer is Call's: its reply, or its error as it sent
// it, details included.
func TestForwarderCallSendsToTheLeader(t *testing.T) {
	retry := status.New(codes.Unavailable, "store identity not created yet")
	retry, err := retry.WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(2 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		answer error // the leader's
	}{
		{"the leader's reply", nil},
		{"the leader's error", retry.Err()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leader := serve(t, tc.answer)
			svc, client := callingFollower(t, &leaderStub{leader: "127.0.0.1:7000"}, leader.port)
			ctx := metadata.AppendToOutgoingContext(context.Background(),
				"authorization", "Bearer agent-token",
				"x-forwarded-for", "198.51.100.7",
				"x-request-id", "request-1",
				"x-other", "not forwarded",
			)
			resp, err := client.Poll(ctx, &agentv1.PollRequest{Id: "agent-1"})
			callErr := <-svc.errs
			switch tc.answer {
			case nil:
				if err != nil || callErr != nil || len(resp.GetWantSchemas()) != 1 || resp.GetWantSchemas()[0] != "wanted-by-agent-1" {
					t.Fatalf("Poll through Call: %v, %v (Call: %v), want the leader's reply", resp, err, callErr)
				}
			default:
				got := status.Convert(callErr)
				if got.Code() != codes.Unavailable || got.Message() != "store identity not created yet" || len(got.Details()) != 1 {
					t.Fatalf("Call returned %v with details %v, want the leader's error as it sent it", callErr, got.Details())
				}
				if info, ok := got.Details()[0].(*errdetails.RetryInfo); !ok || info.GetRetryDelay().AsDuration() != 2*time.Second {
					t.Fatalf("Call returned the detail %v, want the leader's RetryInfo of 2s", got.Details()[0])
				}
			}
			s := leader.next(t)
			if !s.forwarded {
				t.Error("the leader saw the call unmarked")
			}
			for key, want := range map[string]string{
				"authorization":   "Bearer agent-token",
				"x-forwarded-for": "198.51.100.7, 127.0.0.1",
				"x-request-id":    "request-1",
				ForwardedKey:      "1",
			} {
				if got := s.md.Get(key); len(got) != 1 || got[0] != want {
					t.Errorf("the leader got %s %q, want %q", key, got, want)
				}
			}
			if got := s.md.Get("x-other"); len(got) != 0 {
				t.Errorf("the leader got x-other %q, which Call must not send", got)
			}
		})
	}
}

// A call that reaches no leader is ErrNoLeader: this node knows none, the one
// it knows cannot be reached, or this node leads itself, which a caller
// handles before it calls. Call waits for no handover; the caller retries.
func TestForwarderCallWithoutALeaderIsErrNoLeader(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		leadership *leaderStub
		port       int
	}{
		{"no leader known", &leaderStub{}, unreachable},
		{"an unreachable leader", &leaderStub{leader: "127.0.0.1:7000"}, unreachable},
		{"this node leads", &leaderStub{leading: true}, unreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, client := callingFollower(t, tc.leadership, tc.port)
			start := time.Now()
			_, err := client.Poll(context.Background(), &agentv1.PollRequest{Id: "agent-1"})
			if callErr := <-svc.errs; !errors.Is(callErr, ErrNoLeader) {
				t.Fatalf("Call: %v, want ErrNoLeader", callErr)
			}
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("Poll: %v, want the service's Unavailable", err)
			}
			if took := time.Since(start); took > 3*cluster.ForwardDialTimeout {
				t.Fatalf("Call gave up after %s, want about %s at most", took, cluster.ForwardDialTimeout)
			}
		})
	}

	// A context that UnaryLeader did not pass on names no leader either.
	if err := reportForwarder(t).Call(context.Background(), agentv1.AgentService_Poll_FullMethodName, &agentv1.PollRequest{}, &agentv1.PollResponse{}); !errors.Is(err, ErrNoLeader) {
		t.Fatalf("Call outside UnaryLeader: %v, want ErrNoLeader", err)
	}
}

// IsForwarded tells a call that carries the mark of a forward, whatever its
// value, an empty one included.
func TestIsForwarded(t *testing.T) {
	for _, tc := range []struct {
		md   metadata.MD
		want bool
	}{
		{nil, false},
		{metadata.Pairs("x-other", "1"), false},
		{metadata.Pairs(ForwardedKey, "1"), true},
		{metadata.Pairs(ForwardedKey, ""), true},
	} {
		ctx := context.Background()
		if tc.md != nil {
			ctx = metadata.NewIncomingContext(ctx, tc.md)
		}
		if got := IsForwarded(ctx); got != tc.want {
			t.Errorf("IsForwarded with %v = %v, want %v", tc.md, got, tc.want)
		}
	}
}
