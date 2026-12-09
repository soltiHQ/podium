package handler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	"github.com/soltiHQ/control-plane/domain"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/auth"
	"github.com/soltiHQ/control-plane/internal/auth/ratelimit"
	"github.com/soltiHQ/control-plane/internal/changefeed"
	"github.com/soltiHQ/control-plane/internal/cluster"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/metrics"
	"github.com/soltiHQ/control-plane/internal/service"
	"github.com/soltiHQ/control-plane/internal/service/agent"
	"github.com/soltiHQ/control-plane/internal/service/desired"
	"github.com/soltiHQ/control-plane/internal/service/logs"
	"github.com/soltiHQ/control-plane/internal/service/report"
	"github.com/soltiHQ/control-plane/internal/service/workload"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/transport/clientip"
	"github.com/soltiHQ/control-plane/internal/transport/grpc/interceptor"
	"github.com/soltiHQ/control-plane/internal/transport/grpc/status"
	"github.com/soltiHQ/control-plane/internal/transportctx"
)

// PollWait is how long a poll waits for the agent's desired state to change
// before it answers without one.
const PollWait = 25 * time.Second

// The caps of a request of an agent besides the 64 MiB of a message, which a
// full report may take: an encoded poll, its schemas included, and an encoded
// upload.
const (
	MaxPollBytes       = 256 << 10
	MaxUploadLogsBytes = 1 << 20
)

// The budgets of an agent ID, one per call, see newBudget: constants of podium,
// with no configuration keys.
const (
	pollBurst, pollRefill     = 10, time.Second
	reportBurst, reportRefill = 20, 500 * time.Millisecond
	uploadBurst, uploadRefill = 40, 250 * time.Millisecond
	budgetIdle                = 10 * time.Minute
	limitNotice               = time.Minute
)

// unavailableRetry is the RetryInfo delay of an Unavailable answer: of a node
// that cannot serve a call yet.
const unavailableRetry = 2 * time.Second

// budget is how often each agent ID may make one call: a bucket per agent ID,
// dropped once the agent has not called for budgetIdle, and what a call over
// it is told.
//
// The buckets live in memory on the node that serves the call: Report and
// UploadLogs on the leader, where a follower forwards them, and Poll on every
// node, and on the leader for the heartbeat a follower forwards as well. A
// restart clears them, and a new leader counts from its own.
type budget struct {
	rpc     string
	buckets *ratelimit.Buckets
	refill  time.Duration
	answer  string
}

// newBudget returns the budget of the call rpc: burst calls at once, then one
// per refill.
func newBudget(rpc, verb string, burst int, refill time.Duration) *budget {
	return &budget{
		rpc:     rpc,
		buckets: ratelimit.NewBuckets(ratelimit.BucketConfig{Burst: burst, Refill: refill, Idle: budgetIdle, Notice: limitNotice}),
		refill:  refill,
		answer:  fmt.Sprintf("agent %s too often: at most %d at once, then one per %s", verb, burst, refill),
	}
}

// AgentAPI serves solti.agent.v1.AgentService, the calls agents make. Every
// replica serves Poll; Report and UploadLogs are writes, which the leader
// interceptor sends to the leader.
type AgentAPI struct {
	agentv1.UnimplementedAgentServiceServer

	logger      zerolog.Logger
	agents      *agent.Service
	desired     *desired.Service
	reports     *report.Service
	logs        *logs.Service
	feed        *changefeed.Feed
	catalog     *workload.Service
	leadership  cluster.Leadership
	forwarder   *interceptor.Forwarder
	limiter     *ratelimit.Limiter
	resolver    *clientip.Resolver
	requireAuth bool

	polls, reportBudget, uploads *budget

	hub      *event.Hub
	metrics  *metrics.Metrics
	clock    func() time.Time
	pollWait time.Duration

	// drained ends with Drain: the polls answer at once from then on.
	drained context.Context
	drain   context.CancelFunc
}

// NewAgentAPI returns the agent API of a replica.
//
// requireAuth turns on per-agent bearer-token authentication on every call: the
// first call of an unknown agent ID enrolls its token (trust on first use, or
// only the token derived from the agent service's enrollment secret when it has
// one), later ones must present it. limiter bounds the token checks of each
// (client IP, agent ID) pair, see verifyAgentToken. resolver gives the client IP
// from the peer and its x-forwarded-for metadata, see grpcClientIP; nil trusts
// no peer. On a follower, forwarder sends the heartbeat of a poll to the leader;
// nil, as in memory, which always leads, sends none. catalog takes in the
// workload schemas agents offer; nil wants none.
func NewAgentAPI(logger zerolog.Logger, agents *agent.Service, desired *desired.Service, reports *report.Service,
	logs *logs.Service, feed *changefeed.Feed, catalog *workload.Service, leadership cluster.Leadership,
	forwarder *interceptor.Forwarder, limiter *ratelimit.Limiter, resolver *clientip.Resolver, requireAuth bool,
) *AgentAPI {
	if agents == nil || desired == nil || reports == nil || logs == nil {
		panic(service.ErrNilService)
	}
	if feed == nil || leadership == nil || limiter == nil {
		panic("handler.NewAgentAPI: nil change feed, leadership or rate limiter")
	}
	drained, drain := context.WithCancel(context.Background())
	return &AgentAPI{
		logger:       logger.With().Str("handler", "agent-api").Logger(),
		agents:       agents,
		desired:      desired,
		reports:      reports,
		logs:         logs,
		feed:         feed,
		catalog:      catalog,
		leadership:   leadership,
		forwarder:    forwarder,
		limiter:      limiter,
		resolver:     resolver,
		requireAuth:  requireAuth,
		polls:        newBudget(metrics.RPCPoll, "polls", pollBurst, pollRefill),
		reportBudget: newBudget(metrics.RPCReport, "reports", reportBurst, reportRefill),
		uploads:      newBudget(metrics.RPCUploadLogs, "uploads logs", uploadBurst, uploadRefill),
		clock:        time.Now,
		pollWait:     PollWait,
		drained:      drained,
		drain:        drain,
	}
}

// UseHub makes the API record the events of the agents it registers into hub:
// a connection, and the issues it closes. Call it before the API serves;
// without a hub it records none.
func (a *AgentAPI) UseHub(hub *event.Hub) { a.hub = hub }

// Observe makes the API count into m how each call ends, on the node that
// decides it, and the log bytes it takes in. Call it before the API serves;
// nil counts nothing.
func (a *AgentAPI) Observe(m *metrics.Metrics) { a.metrics = m }

// Drain answers the polls that wait, and those that come later, as a wait that
// ended does: at once, without a desired state. Call it as the listener shuts
// down, so that its graceful stop does not wait for them; the agents poll
// again, where the listener still serves.
func (a *AgentAPI) Drain() { a.drain() }

// done counts a call rpc that ended with outcome.
func (a *AgentAPI) done(rpc, outcome string) { a.metrics.AgentRequest(rpc, outcome) }

// Poll implements agentv1.AgentServiceServer: the agent's heartbeat and the
// long-poll of its desired state.
//
// The poll is validated, an ID and a name within the limits of
// model.NewAgentFrom and MaxPollBytes, and the store it applied empty or a
// store ID (validStoreID), on every node, a follower's before it forwards
// anything; it is refused while the agent's poll budget is empty. The leader
// checks the token, enrolling a new agent ID, charges the
// budget, writes the heartbeat (agent.Service.Heartbeat), records the agent's
// events and takes in its schemas. A follower sends the poll to the leader for
// that (interceptor.Forwarder.Call) and gives the agent the leader's error as it
// is; a poll a follower forwarded is answered there and then, with the schemas
// the leader wants, and goes no further on a node that does not lead.
//
// The replica then reads the agent's desired state, and answers with it once
// the store is not the one the agent applied, or the revision is above the one
// it applied: a replica that lags never sends a state older than the agent has.
// Until then the poll waits for a change of the agent's revision (changefeed),
// and reads again at least every changefeed.Recheck, until its deadline, and
// then answers without a desired state. The deadline is PollWait after the
// poll's entry on the API's clock, or the caller's deadline when that comes
// first: the heartbeat, and a follower's forward of it, take from the wait. A
// replica that cannot serve yet, without its store meta or with a read that
// kept changing, answers Unavailable with a RetryInfo of two seconds.
func (a *AgentAPI) Poll(ctx context.Context, r *agentv1.PollRequest) (*agentv1.PollResponse, error) {
	deadline := a.pollDeadline(ctx)
	if proto.Size(r) > MaxPollBytes {
		a.done(metrics.RPCPoll, metrics.AgentInvalid)
		return nil, status.Errorf(ctx, codes.InvalidArgument, "poll over %d bytes", MaxPollBytes)
	}
	ag, err := agentFromPoll(r)
	if err != nil {
		a.done(metrics.RPCPoll, metrics.AgentInvalid)
		return nil, status.Errorf(ctx, codes.InvalidArgument, "invalid agent data: %s", brokenRule(err))
	}
	if !validStoreID(r.GetStoreId()) {
		a.done(metrics.RPCPoll, metrics.AgentInvalid)
		return nil, status.Errorf(ctx, codes.InvalidArgument, "%s", storeIDRefusal)
	}
	if err := a.overBudget(ctx, a.polls, r.GetId()); err != nil {
		return nil, err
	}
	leader := a.leadership.AmLeader()
	var want []string
	switch {
	case leader:
		if want, err = a.heartbeat(ctx, r, ag); err != nil {
			return nil, err
		}
		if interceptor.IsForwarded(ctx) {
			return &agentv1.PollResponse{WantSchemas: want}, nil
		}
	case interceptor.IsForwarded(ctx):
		a.done(metrics.RPCPoll, metrics.AgentUnavailable)
		interceptor.HintLeader(ctx)
		return nil, status.Unavailable(ctx, unavailableRetry, "not the leader")
	default:
		if want, err = a.forwardPoll(ctx, r, deadline); err != nil {
			return nil, err
		}
	}
	return a.await(ctx, r, want, !leader, deadline)
}

// pollDeadline is when a poll that enters now answers at the latest, on the
// API's clock: PollWait from now, or the caller's deadline, ctx's, when that
// comes first.
func (a *AgentAPI) pollDeadline(ctx context.Context) time.Time {
	wait := a.pollWait
	if d, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(d))
	}
	return a.clock().Add(wait)
}

// heartbeat runs the leader's part of the poll r of the agent ag: the token
// check, the charge of the budget, the heartbeat, the events and the schema
// exchange. It returns the fingerprints the leader wants.
func (a *AgentAPI) heartbeat(ctx context.Context, r *agentv1.PollRequest, ag *model.Agent) ([]string, error) {
	id := r.GetId()
	if err := a.authenticate(ctx, metrics.RPCPoll, id); err != nil {
		return nil, err
	}
	if err := a.charge(ctx, a.polls, id); err != nil {
		return nil, err
	}
	existing, getErr := a.agents.Get(ctx, id)
	res, err := a.agents.Heartbeat(ctx, agent.HeartbeatInput{Agent: ag, AppliedStoreID: r.GetStoreId(), AppliedRevision: r.GetAppliedRevision()})
	if err != nil {
		a.done(metrics.RPCPoll, metrics.AgentUnavailable)
		return nil, a.failed(ctx, err, id, "heartbeat failed")
	}
	recordPollEvents(a.hub, id, r.GetName(), existing, getErr, res)
	// The agent is written: the poll is counted, whatever its wait does.
	a.done(metrics.RPCPoll, pollDone(getErr))
	return exchangeSchemas(ctx, a.catalog, id, ag, r.GetSchemas()), nil
}

// forwardPoll sends the poll r to the leader, which writes its heartbeat, and
// returns the fingerprints the leader wants. It sends it before deadline, the
// poll's, on the API's clock: a leader that has not answered by then is one
// that never answered. The leader counts the poll, and its charge of the
// agent's budget decides; this node counts a poll it cannot send, and takes the
// poll it sent from its own budget of the agent. A poll sent to a leader this
// node knows is a forwarded write of the gRPC listener, whatever the leader
// answers, as the interceptor counts Report and UploadLogs.
func (a *AgentAPI) forwardPoll(ctx context.Context, r *agentv1.PollRequest, deadline time.Time) ([]string, error) {
	if a.forwarder == nil {
		a.done(metrics.RPCPoll, metrics.AgentUnavailable)
		return nil, status.Unavailable(ctx, unavailableRetry, "no leader to send the heartbeat to")
	}
	if a.leadership.CurrentLeader() != "" {
		a.metrics.Forwarded(metrics.ServerGRPC)
	}
	sent, cancel := context.WithTimeout(ctx, deadline.Sub(a.clock()))
	defer cancel()
	var reply agentv1.PollResponse
	err := a.forwarder.Call(sent, agentv1.AgentService_Poll_FullMethodName, r, &reply)
	switch {
	case errors.Is(err, interceptor.ErrNoLeader):
		return nil, a.leaderUnreachable(ctx)
	case err != nil && sent.Err() != nil && ctx.Err() == nil:
		transportctx.SetError(ctx, "the leader did not answer the heartbeat within the poll's wait")
		return nil, a.leaderUnreachable(ctx)
	case err != nil:
		return nil, err
	}
	a.polls.buckets.Take(a.clock(), r.GetId())
	return reply.GetWantSchemas(), nil
}

// leaderUnreachable is the answer to a poll whose heartbeat no leader answered,
// which it counts: Unavailable "leader unreachable" with a RetryInfo of two
// seconds. The access log keeps why, from the error slot.
func (a *AgentAPI) leaderUnreachable(ctx context.Context) error {
	a.done(metrics.RPCPoll, metrics.AgentUnavailable)
	why := transportctx.TryError(ctx)
	err := status.Unavailable(ctx, unavailableRetry, "leader unreachable")
	if why != "" {
		transportctx.SetError(ctx, why)
	}
	return err
}

// await answers the poll r once this replica holds a desired state of the
// agent that is not the one the agent applied, or once deadline, the poll's on
// the API's clock, passed or the API drained, with want, the fingerprints the
// leader wants. It watches the agent's revision before each read, so that a
// change committed after the read wakes it. A follower, which may not hold yet
// the row the leader just wrote, waits for the row as for a change; on the
// leader a row that is gone, as an operator deleted it, has the agent poll
// again.
func (a *AgentAPI) await(ctx context.Context, r *agentv1.PollRequest, want []string, follower bool, deadline time.Time) (*agentv1.PollResponse, error) {
	id := r.GetId()
	waits, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(a.drained, cancel)()
	var held *desired.State
	for {
		w := a.feed.Watch(changefeed.RevKey(id))
		st, err := a.desired.Read(ctx, id)
		switch {
		case err == nil && (st.StoreID != r.GetStoreId() || st.Revision > r.GetAppliedRevision()):
			w.Stop()
			return &agentv1.PollResponse{
				StoreId: st.StoreID, Revision: st.Revision, WantSchemas: want,
				Desired: &agentv1.DesiredState{Tasks: st.Tasks, PurgeOrphans: st.PurgeOrphans},
			}, nil
		case err == nil:
			held = st
		case errors.Is(err, storage.ErrNotFound) && follower:
		case errors.Is(err, storage.ErrNotFound):
			w.Stop()
			return nil, status.Unavailable(ctx, unavailableRetry, "the agent's row is gone: poll again")
		default:
			w.Stop()
			return nil, a.failed(ctx, err, id, "desired state read failed")
		}
		left := deadline.Sub(a.clock())
		if left <= 0 || a.drained.Err() != nil {
			w.Stop()
			if held == nil {
				return nil, status.Unavailable(ctx, unavailableRetry, "this replica does not hold the agent yet")
			}
			return &agentv1.PollResponse{StoreId: held.StoreID, Revision: held.Revision, WantSchemas: want}, nil
		}
		w.Wait(waits, min(left, changefeed.Recheck))
		if err := ctx.Err(); err != nil {
			return nil, status.FromError(ctx, err).Err()
		}
	}
}

// Report implements agentv1.AgentServiceServer: what the agent observed of its
// tasks, on the leader, which a follower forwards it to. A report whose store
// is neither empty nor a store ID (validStoreID) is InvalidArgument; the call
// then passes admit, with the agent's report budget, and report.Service.Apply
// takes it in. A report of an agent without a row is Unavailable (failed).
func (a *AgentAPI) Report(ctx context.Context, r *agentv1.ReportRequest) (*agentv1.ReportResponse, error) {
	id := r.GetAgentId()
	if !validStoreID(r.GetStoreId()) {
		a.done(metrics.RPCReport, metrics.AgentInvalid)
		return nil, status.Errorf(ctx, codes.InvalidArgument, "%s", storeIDRefusal)
	}
	if err := a.admit(ctx, a.reportBudget, id); err != nil {
		return nil, err
	}
	if err := a.reports.Apply(ctx, id, r); err != nil {
		a.done(metrics.RPCReport, metrics.AgentUnavailable)
		return nil, a.failed(ctx, err, id, "report failed")
	}
	a.done(metrics.RPCReport, metrics.AgentOK)
	return &agentv1.ReportResponse{}, nil
}

// UploadLogs implements agentv1.AgentServiceServer: a batch of the output of
// the agent's tasks, on the leader. The upload is refused over
// MaxUploadLogsBytes, passes admit, with the agent's upload budget, and keeps
// the records of the tasks podium knows of the agent (report.Service.KnownTasks):
// those of its rollouts and those it reported. An upload of an agent without a
// row is Unavailable (failed) before it takes from the leader's ingest rate
// (logs.Service.Admit), which refuses the bytes it cannot take in yet with
// ResourceExhausted and the RetryInfo of when they fit; logs.Service.Append
// stores the rest, and drops the records it holds already, so an upload sent
// again stores nothing twice. The bytes are taken before the append, so the
// rate bounds what is stored, and given back when it fails
// (logs.Service.Refund): a failed upload that the agent sends again pays once,
// and so does one whose commit failed and may have landed, its bytes paid by
// the upload sent again.
func (a *AgentAPI) UploadLogs(ctx context.Context, r *agentv1.UploadLogsRequest) (*agentv1.UploadLogsResponse, error) {
	if proto.Size(r) > MaxUploadLogsBytes {
		a.done(metrics.RPCUploadLogs, metrics.AgentInvalid)
		return nil, status.Errorf(ctx, codes.InvalidArgument, "upload over %d bytes", MaxUploadLogsBytes)
	}
	id := r.GetAgentId()
	if err := a.admit(ctx, a.uploads, id); err != nil {
		return nil, err
	}
	known, err := a.reports.KnownTasks(ctx, id)
	if err != nil {
		a.done(metrics.RPCUploadLogs, metrics.AgentUnavailable)
		return nil, a.failed(ctx, err, id, "log upload: read of the agent's tasks failed")
	}
	recs, size := logRecords(id, r.GetRecords(), known)
	if len(recs) > 0 {
		if retry, ok := a.logs.Admit(int(size)); !ok {
			a.done(metrics.RPCUploadLogs, metrics.AgentRateLimited)
			return nil, status.Throttled(ctx, retry, "the leader takes in no more logs for now")
		}
		if err := a.logs.Append(ctx, id, recs); err != nil {
			a.logs.Refund(int(size))
			a.done(metrics.RPCUploadLogs, metrics.AgentUnavailable)
			return nil, a.failed(ctx, err, id, "log append failed")
		}
		a.metrics.AgentLogBytes(size)
	}
	a.done(metrics.RPCUploadLogs, metrics.AgentOK)
	return &agentv1.UploadLogsResponse{}, nil
}

// logRecords returns the records of recs, output of the agent agentID, of the
// tasks named in known, as the logs keep them, and their size
// (model.LogRecord.Size). A record of another task, and one the logs refuse,
// are left out.
func logRecords(agentID string, recs []*agentv1.LogRecord, known map[string]bool) ([]*model.LogRecord, int64) {
	out := make([]*model.LogRecord, 0, len(recs))
	var size int64
	for _, rec := range recs {
		if !known[rec.GetTaskName()] {
			continue
		}
		p := model.LogRecordParams{AgentID: agentID, TaskName: rec.GetTaskName(), TaskUID: rec.GetTaskUid()}
		switch kind := rec.GetKind().(type) {
		case *agentv1.LogRecord_Chunk:
			c := kind.Chunk
			p.Kind, p.Generation, p.Attempt = model.LogChunk, c.GetGeneration(), c.GetAttempt()
			p.Stream, p.Seq, p.TsMs, p.Line, p.Truncated = uint32(c.GetStream()), c.GetSeq(), c.GetTs(), c.GetLine(), c.GetTruncated()
		case *agentv1.LogRecord_RunStarted:
			s := kind.RunStarted
			p.Kind, p.Generation, p.Attempt, p.TsMs = model.LogRunStarted, s.GetGeneration(), s.GetAttempt(), s.GetStartedAt()
		case *agentv1.LogRecord_RunFinished:
			f := kind.RunFinished
			p.Kind, p.Generation, p.Attempt, p.ExitCode, p.TsMs = model.LogRunFinished, f.GetGeneration(), f.GetAttempt(), f.ExitCode, f.GetFinishedAt()
		case *agentv1.LogRecord_Lagged:
			p.Kind, p.Skipped, p.SkippedBytes = model.LogLagged, kind.Lagged.GetSkipped(), kind.Lagged.GetSkippedBytes()
		default:
			continue
		}
		r, err := model.NewLogRecord(p)
		if err != nil {
			continue
		}
		out = append(out, r)
		size += r.Size()
	}
	return out, size
}

// admit runs the checks a write of the agent id passes before it is served, in
// the order of a poll on the leader: a valid agent ID, a look at the agent's
// budget b, the token check, and the charge of the budget.
func (a *AgentAPI) admit(ctx context.Context, b *budget, id string) error {
	if err := model.ValidateAgentID(id); err != nil {
		a.done(b.rpc, metrics.AgentInvalid)
		return status.Errorf(ctx, codes.InvalidArgument, "invalid agent id: %s", brokenRule(err))
	}
	if err := a.overBudget(ctx, b, id); err != nil {
		return err
	}
	if err := a.authenticate(ctx, b.rpc, id); err != nil {
		return err
	}
	return a.charge(ctx, b, id)
}

// overBudget refuses a call of the agent id while its budget b is empty,
// without taking from it: before the token check, so a call of a throttled
// agent is refused whatever token it carries, before the store is touched, and
// takes nothing from the budget of an agent that has calls left. The look can
// race a concurrent call: the charge decides.
func (a *AgentAPI) overBudget(ctx context.Context, b *budget, id string) error {
	ok, notice := b.buckets.Peek(a.clock(), id)
	return a.limited(ctx, b, id, ok, notice)
}

// charge takes a call of the agent id from its budget b, after the token check,
// so a call that did not authenticate takes nothing from the budget of the
// agent whose ID it carries, and before any write.
func (a *AgentAPI) charge(ctx context.Context, b *budget, id string) error {
	ok, notice := b.buckets.Take(a.clock(), id)
	return a.limited(ctx, b, id, ok, notice)
}

// limited is the answer to a call that budget b refused, ResourceExhausted with
// the RetryInfo of its refill, and nil for one it took. A refusal that asks to
// be logged, the first of an agent ID and then at most one per limitNotice,
// logs a WARN with the agent ID, never a token.
func (a *AgentAPI) limited(ctx context.Context, b *budget, id string, ok, notice bool) error {
	if ok {
		return nil
	}
	if notice {
		a.logger.Warn().Str("agent_id", id).Msg(b.answer)
	}
	a.done(b.rpc, metrics.AgentRateLimited)
	return status.Throttled(ctx, b.refill, "%s", b.answer)
}

// authenticate checks the bearer token of a call rpc of the agent id while
// agent auth is required (verifyAgentToken), and answers a failed check: a
// token too long is InvalidArgument, a limit on token failures
// ResourceExhausted, a missing or wrong token Unauthenticated, and a store that
// failed the check as failed answers it.
func (a *AgentAPI) authenticate(ctx context.Context, rpc, id string) error {
	if !a.requireAuth {
		return nil
	}
	err := verifyAgentToken(ctx, a.logger, a.agents, a.limiter, grpcClientIP(ctx, a.resolver), id, grpcBearerToken(ctx))
	if err == nil {
		return nil
	}
	a.done(rpc, authOutcome(err))
	switch {
	case errors.Is(err, agent.ErrTokenTooLong):
		return status.Errorf(ctx, codes.InvalidArgument, "agent token is too long")
	case errors.Is(err, auth.ErrRateLimited):
		return status.Errorf(ctx, codes.ResourceExhausted, "rate limited")
	case errors.Is(err, agent.ErrUnauthenticated):
		return status.Errorf(ctx, codes.Unauthenticated, "agent authentication failed")
	}
	return a.failed(ctx, err, id, "token check failed")
}

// failed is the answer to a call of the agent agentID that the store failed
// with err. A leadership error, as of a leader that lost its leadership while
// it served the call, is Unavailable with the x-leader hint, and a store that
// cannot serve yet, a storage.ErrUnavailable such as a store without its store
// meta, logs not counted in this term or a read that kept changing, Unavailable
// with its text, and a write of an agent without a row (report.ErrUnknownAgent),
// as one deleted while it ran, Unavailable until its next poll registers it:
// all carry a RetryInfo of two seconds. Anything else is its status
// (status.FromError), and is logged as what, at ERROR, with the agent ID,
// unless the caller gave up.
func (a *AgentAPI) failed(ctx context.Context, err error, agentID, what string) error {
	switch {
	case cluster.IsLeadershipError(err):
		interceptor.HintLeader(ctx)
		return status.Unavailable(ctx, unavailableRetry, "not the leader")
	case errors.Is(err, report.ErrUnknownAgent):
		return status.Unavailable(ctx, unavailableRetry, "agent not registered: poll again")
	case errors.Is(err, storage.ErrUnavailable):
		return status.Unavailable(ctx, unavailableRetry, "%s", err.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromError(ctx, err).Err()
	}
	a.logger.Error().Err(err).Str("agent_id", agentID).Msg(what)
	return status.FromError(ctx, err).Err()
}

// authOutcome is the outcome of a call whose token check failed with err: a
// token that is too long is an invalid request, a limit on token failures is a
// rate limit, a refused enrollment and a wrong or missing token are what they
// say, and anything else is a store that could not answer.
func authOutcome(err error) string {
	switch {
	case errors.Is(err, agent.ErrTokenTooLong):
		return metrics.AgentInvalid
	case errors.Is(err, auth.ErrRateLimited):
		return metrics.AgentRateLimited
	case errors.Is(err, agent.ErrEnrollRefused):
		return metrics.AgentRefused
	case errors.Is(err, agent.ErrUnauthenticated):
		return metrics.AgentUnauthenticated
	}
	return metrics.AgentUnavailable
}

// pollDone is the outcome of a poll that wrote the agent: enrolled when no row
// of the agent existed before (getErr is the error of that read), ok otherwise.
func pollDone(getErr error) string {
	if errors.Is(getErr, storage.ErrNotFound) {
		return metrics.AgentEnrolled
	}
	return metrics.AgentOK
}

// agentFromPoll builds the agent a poll describes. Poll calls it before the
// token check, so a poll that breaks a limit of model.NewAgentFrom, the
// capability fields included, enrolls nothing.
func agentFromPoll(r *agentv1.PollRequest) (*model.Agent, error) {
	return model.NewAgentFrom(model.AgentParams{
		ID:            r.GetId(),
		Name:          r.GetName(),
		UptimeSeconds: r.GetUptimeSeconds(),
		OS:            r.GetOs(),
		Arch:          r.GetArch(),
		Platform:      r.GetPlatform(),
		Metadata:      r.GetMetadata(),
		Capabilities:  wire.CapabilitiesFromProto(r.GetCapabilities()),
	})
}

// storeIDRefusal is the answer to a call whose store ID validStoreID refuses.
const storeIDRefusal = "invalid store id: neither empty nor 32 lowercase hex characters"

// validStoreID reports whether id, the store an agent says it applied, is
// empty, before its first desired state, or has the form of a store's ID
// (model.ValidStoreID): an agent echoes the ID a poll gave it. The store keeps
// a report's in the agent's row, which every heartbeat writes again.
func validStoreID(id string) bool { return id == "" || model.ValidStoreID(id) }

// brokenRule is the domain rule err reports, without its sentinel prefix, for
// the answer to an agent whose data breaks it.
func brokenRule(err error) string {
	return strings.TrimPrefix(err.Error(), domain.ErrInvalidArgument.Error()+": ")
}

// exchangeSchemas runs the schema exchange of a poll that wrote its agent: the
// fingerprints catalog still wants once it took in the schemas the agent
// offered (workload.Service.Exchange). A nil catalog wants nothing.
func exchangeSchemas(ctx context.Context, catalog *workload.Service, agentID string, a *model.Agent, offered []*agentv1.WorkloadSchema) []string {
	if catalog == nil {
		return nil
	}
	schemas := make([]workload.OfferedSchema, 0, len(offered))
	for _, o := range offered {
		schemas = append(schemas, workload.OfferedSchema{Fingerprint: o.GetFingerprint(), Schema: o.GetSchema()})
	}
	return catalog.Exchange(ctx, agentID, a.Capabilities(), schemas)
}

// recordPollEvents records the events of a poll that wrote its agent into hub,
// nil for none: a connection of a new agent (getErr is storage.ErrNotFound),
// and of one that was not active, existing being its row before the poll,
// which closes its inactive and disconnected issues.
//
// res is what the heartbeat changed in the row. The agent views get a pulse only
// when the poll gave them something new: a visible change or a reconnect (see
// agent.UpsertResult). A heartbeat that moves only the time of the poll and the
// uptime sends none; a pulse for each would make every open agents, dashboard
// and spec page fetch again, and each spec page compute its placement again.
func recordPollEvents(hub *event.Hub, id, name string, existing *model.Agent, getErr error, res agent.UpsertResult) {
	if hub == nil {
		return
	}
	switch {
	case errors.Is(getErr, storage.ErrNotFound):
		hub.Record(event.AgentConnected, event.Payload{ID: id, Name: name, By: "poll"})
	case existing != nil && existing.Status() != enum.AgentStatusActive:
		hub.Record(event.AgentConnected, event.Payload{ID: id, Name: name, By: "poll"})

		n := hub.DeleteIssues(event.AgentInactive, id)
		n += hub.DeleteIssues(event.AgentDisconnected, id)
		if n > 0 {
			hub.Record(event.IssueClosed, event.Payload{ID: id, Name: name, By: "poll"})
			hub.Notify(event.RefreshDashboard)
		}
	}
	if res.Visible || res.Reconnected {
		hub.Notify(event.RefreshAgents)
	}
}

// verifyAgentToken checks the bearer token of agentID called from clientIP. A
// token over model.AgentTokenMaxBytes returns agent.ErrTokenTooLong before
// anything else. Otherwise it reserves an attempt on the (client IP, agent ID)
// pair, so checks in flight count like failures: it returns
// auth.ErrRateLimited while the failures plus the checks in flight of the pair
// reach the limit. A missing or wrong token (agent.ErrUnauthenticated, which
// includes agent.ErrEnrollRefused, a first-contact token other than the one
// derived from the enrollment secret, and agent.DerivedCredentialError, a
// derived credential of another enrollment secret or with none set) becomes a
// failure. A missing token, a refused enrollment and a DerivedCredentialError
// each log a WARN, never the token, at most rate_attempts per window for the
// pair; every other outcome, a panic included, releases the attempt.
func verifyAgentToken(ctx context.Context, logger zerolog.Logger, svc *agent.Service, limiter *ratelimit.Limiter, clientIP, agentID, token string) error {
	if len(token) > model.AgentTokenMaxBytes {
		return agent.ErrTokenTooLong
	}
	attempt, err := limiter.Reserve(time.Now(), ratelimit.AgentKey(clientIP, agentID))
	if err != nil {
		return err
	}
	defer attempt.Release() // a no-op once the attempt has failed

	if token == "" {
		// The SDK sends no token over plaintext unless told to. With a secret,
		// agent_auth.require=false fails validation: point to the token instead,
		// but only for an ID that is not enrolled yet. A derived token that
		// differs from the one an agent enrolled with locks it out, so an
		// enrolled agent keeps its token and its token transport is what to fix.
		msg := "agent sent no token: serve the agents' gRPC listener over TLS so the SDK sends it, call allow_insecure_token_transport() in the SDK, or set agent_auth.require=false"
		if svc.EnrollSecretSet() {
			msg = "agent sent no token: give an agent ID that is not enrolled yet the token podium agent-token derives for it; an agent enrolled earlier must keep sending its existing token, so fix its token transport: serve the agents' gRPC listener over TLS so the SDK sends it, or call allow_insecure_token_transport() in the SDK"
		}
		logger.Warn().Str("agent_id", agentID).Msg(msg)
	}
	err = svc.VerifyOrEnrollToken(ctx, agentID, token)
	var derived *agent.DerivedCredentialError
	switch {
	case errors.Is(err, agent.ErrEnrollRefused):
		logger.Warn().Str("agent_id", agentID).Str("client_ip", clientIP).
			Msg("enrollment refused: an unknown agent ID presented a token that is not the one derived for it from the enrollment secret; give the agent the token podium agent-token prints for its ID")
	case errors.As(err, &derived):
		// The text names the agent and the token it needs, never a token.
		logger.Warn().Str("agent_id", agentID).Str("client_ip", clientIP).Msg(derived.Error())
	}
	if errors.Is(err, agent.ErrUnauthenticated) {
		attempt.Fail(time.Now())
	}
	return err
}

// grpcClientIP returns the canonical client IP of a gRPC call: its peer, or, from
// a peer resolver trusts, such as a follower that forwarded the call, the
// right-most entry of its x-forwarded-for metadata that resolver does not trust
// (clientip.Resolver.Forwarded). A nil resolver trusts no peer: the peer is the
// client, whatever metadata it sends.
func grpcClientIP(ctx context.Context, resolver *clientip.Resolver) string {
	var addr string
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		addr = p.Addr.String()
	}
	md, _ := metadata.FromIncomingContext(ctx)
	return resolver.Forwarded(addr, md.Get(clientip.ForwardedForKey))
}

// grpcBearerToken extracts the bearer token from incoming gRPC "authorization"
// metadata. Returns "" if absent/malformed.
func grpcBearerToken(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get("authorization")
	if len(vals) == 0 {
		return ""
	}
	return bearerToken(vals[0])
}

// bearerToken extracts the credential from an Authorization header value,
// accepting the scheme case-insensitively. Returns "" if absent/malformed.
func bearerToken(header string) string {
	const prefix = "Bearer "
	if len(header) >= len(prefix) && strings.EqualFold(header[:len(prefix)], prefix) {
		return header[len(prefix):]
	}
	return ""
}
