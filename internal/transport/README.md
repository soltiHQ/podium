# internal/transport

Transport layer - protocol-specific wiring between the network and the domain
handlers. HTTP and gRPC are kept symmetric where the protocols allow, and share
two transport-agnostic packages so handlers stay protocol-neutral:

- `internal/transportctx` (sibling, outside this tree to avoid import cycles) –
  identity, request id, and the mutable error slot.
- `errkind` - the single error → category classifier consumed by both
  transports.

## Package map

```text
transport/
├── grpc/
│   ├── interceptor/   unary + stream interceptors
│   └── status/        Kind → gRPC code + requestID detail
│
├── http/
│   ├── middleware/    pipeline 
│   ├── responder/     Responder interface + JSON / HTML implementations
│   ├── response/      one-call helpers (OK, NotFound, …) + FromError
│   └── route/         middleware chaining + REST dispatch (Resource, Router)
│
├── httpctx/           HTTP-only request context (Responder, RenderMode, Leader)
├── clientip/          client IP + HTTPS detection behind trusted proxies
├── tlsconf/           PEM config → *tls.Config (the listeners' server side, a follower's forwards)
└── errkind/           domain error → Kind (shared by both transports)
```

## Request lifecycle

### HTTP

Main listener (`app.buildMainHandler`), outermost first:

```text
  Browser / API client
        │
        ▼
  metrics        ── counts every request the listener answers, and times all but event streams (podium_http_*, see internal/server)
  Recovery       ── turns a panic into 503
   CORS          ── answers preflights, adds the CORS headers
    Negotiate    ── picks the Responder (JSON vs HTML), stores it in ctx
     CrossOrigin ── refuses cross-origin browser mutations: 403 through that Responder.
                    It runs before any route, so a refusal gets no request id and no
                    access-log line; CrossOrigin logs it at WARN instead. It also runs
                    before Leader, so a follower refuses such a request itself: it never
                    reaches the leader.
      Leader     ── raft and the database backend only: forwards writes to the leader, over TLS checked with tls.forward
                    when tls.server is set, straight to it, never through HTTP(S)_PROXY, marked X-Podium-Forwarded
                    by its transport,
                    after the reverse proxy dropped the hop-by-hop headers, and never forwards a marked write
                    again; drops the leader's CORS headers from its answer, as CORS above has set the follower's;
                    stores where the leader serves this listener in ctx (httpctx.Leader), for X-Leader
       ReadOnly  ── marks GET and HEAD requests storage.MarkReadOnly: a backend with a read replica, the
                    database mode's, may serve their listings, scans and counts from it; outside
                    metrics.Route, which takes the route from the request it hands the mux
        mux      ── wrapped by metrics.Route, which hands the matched pattern to the metrics
        │  per route:
  RequestID      ── installs request id + error slot (API routes and the event stream only)
   Logger        ── reads the slot back after the handler returns (same routes); logs 5xx at ERROR, but a 503 with X-Leader at WARN
    Auth / OptionalAuth / RequirePermission  ── 503 when credentials cannot be checked, logged at ERROR; a refresh that needs the
                                                 leader (auth.rotate_refresh on a follower) is 503, with X-Leader when the leader is known, logged at WARN
     handler/api.go | ui.go
        ├─ success → response.OK(w, r, mode, &View{Data: dto, Component: tmpl})
        │              └─ Responder from ctx → JSON (json.Marshal + sec headers)
        │                                    or HTML (templ.Render + CSP)
        └─ error   → response.FromError(w, r, mode, err)   ← classifies via errkind
                       ├─ cluster.ErrNotLeader / ErrLeadershipLost: 503, + X-Leader when the leader is known, see "Leader hint" below
                       └─ sets the error slot → Logger appends it to the log line
```

`RenderMode` (full page vs HTMX fragment) is a pure function of the request
header, derived on demand via `httpctx.ModeFromRequest(r)`: only the negotiated
`Responder` is stored in context.

`Negotiate` and `CrossOrigin` run ahead of `Leader`, and nothing depended on the
old order: `Negotiate` only stores a `Responder`, which the leader picks again
for a request a follower forwards, `Leader` answers its own 502 and 503 in plain
text without it, and `CORS` stays outside both, as before. The reverse proxy
adds the leader's headers to the ones the follower set, so `Leader` drops the
leader's CORS headers, every `Access-Control-*` header and the `Origin` token of
`Vary`, and keeps the rest: an answer that names the origin twice is one a
browser refuses (`TestForwardedWriteCarriesTheCORSHeadersOnce`).

No HTTP log line carries a cookie or a session ID. `Logger`, `Recovery`,
`CrossOrigin` and the auth middleware log the path of
`POST /api/v1/session/{id}/revoke` with `{id}` in place of the session ID
(`logPath`): the `session_id` cookie carries the same value, and with the
refresh token it renews the session (`TestLoggedPathsHideTheSessionID`).

### gRPC

```text
  gRPC client
        ▼
  metrics → UnaryRecovery → UnaryRequestID → UnaryLogger → UnaryLeader
        │   (the metrics interceptor counts and times every unary call, podium_grpc_*;
        │   UnaryAuth / UnaryRequirePermission exist but are not chained yet)
        │   UnaryLeader, raft and the database backend only: a follower forwards a Report or an UploadLogs to the leader (Forwarder,
        │   never through HTTPS_PROXY) and answers with the leader's answer; any other write is Unavailable with RetryInfo 2 s,
        │   + x-leader when the leader is known; a Poll, no write, passes on to the handler, which sends its heartbeat to the
        │   leader (Forwarder.Call); a call it passes on carries the means to hint the leader, for a handler's leadership error
        │   (HintLeader)
        │   UnaryLogger logs a failed call at ERROR, but a "not the leader" answer with x-leader, and an Unavailable with
        │   RetryInfo, at WARN, and a throttle (ResourceExhausted with RetryInfo, status.Throttled) at DEBUG;
        │   a grpc.health.v1 call at DEBUG whatever its answer
        ▼
  handler/agentapi.go (AgentAPI)
        │
        ├─ success → proto response
        └─ error   → status.FromError(ctx, err)            ← classifies via errkind
                       ├─ Kind → gRPC code + stable message
                       ├─ attaches requestID as errdetails.RequestInfo
                       └─ sets the error slot → UnaryLogger appends it
```

A call of `grpc.health.v1.Health`, `Check` or `Watch`, is logged at DEBUG,
whatever its answer, by `UnaryLogger` and `StreamLogger` alike: supervisors and
load balancers probe every few seconds, as they probe the ops listener, which
logs nothing per request, and a probe that names an unknown service, answered
`NotFound`, would otherwise write an ERROR each time
(`TestHealthCallsAreLoggedAtDebug`).

## Client IP

`clientip.Resolver` decides who the client of a request is (`trusted_proxies`,
see `internal/config`):

- `IP(r)` - the TCP peer; when the peer is a trusted proxy, the right-most
  `X-Forwarded-For` entry that is not itself trusted, or the left-most entry
  when all are; the peer when the header is missing or empty, or when the walk
  meets an entry that does not parse.
- `Forwarded(peer, values)` - the same walk over any forwarding values, such as
  the gRPC `x-forwarded-for` metadata.
- `HTTPS(r)` - direct TLS, or `X-Forwarded-Proto: https` from a trusted proxy.
  With `auth.cookie_secure: auto` it decides whether the auth and device cookies
  are `Secure`; `app` builds that decision once and hands it to every cookie
  writer.

In raft mode and on the database backend the trusted proxies are
`trusted_proxies` and the hosts of the members (`clientip.Hosts`): those of the
current raft configuration, or of the replicas the database registry lists, by
their `advertise_addr`, since a follower forwards writes to the leader: the
leader believes the forwarding headers of another node and of the proxies
`trusted_proxies` lists, and of nobody else. See "Forwarding and trusted hosts"
in `internal/raft/README.md` for the rule, names included.

RFC 7239 `Forwarded` is not supported. The login limiter and
`middleware.StreamLimit` take the client IP from the resolver. The agent API
does too in raft mode and on the database backend, from the peer and its
`x-forwarded-for` metadata, which a follower sets when it forwards an agent's
call; in memory it uses the peer address, whatever metadata the call carries.

## Rate limits

- The main listener has no limit on failed authentication: its tokens and
  session IDs cannot be guessed, and passwords go through the login limiter
  (`internal/auth`).
- The agent API has no per-IP limit. Each call reserves an attempt per (client
  IP, agent ID) before the token check, so checks in flight and failures count
  together, and one agent with a stale token never blocks the other agents
  behind its egress IP: `ResourceExhausted`.
- The agent API also limits how fast each agent ID calls, with a budget per
  call: 10 polls, one back per second; 20 reports, one per 500 ms; 40 log
  uploads, one per 250 ms. A budget is looked at before the token check (a call
  that finds it empty is refused without touching the store) and charged after
  it. The leader also limits the log bytes it takes in
  (`history.logs.ingest_rate`). Each answers `ResourceExhausted` with
  `RetryInfo` (`status.Throttled`). See "Budgets" in
  `internal/handler/README.md`. Such an answer is a throttle: `UnaryLogger`
  records it at DEBUG, one line per call, where it records any other failed call
  at ERROR, as `Logger` records an HTTP 429 that carries `Retry-After`
  (`response.TooManyRequests`), where it records any other 4xx at WARN. That is
  the level of the line, not the number of lines: `log.level` defaults to
  `info`, which drops the line; at `debug` it is written. A follower that
  forwards the leader's answer logs it at DEBUG as well, the detail being the
  leader's.
- `middleware.StreamLimit` caps the long-lived streams (events, logs) one client
  IP may hold open, `streams.max_per_ip`, 10 by default: past it, 429.

## Error model (shared)

A domain error maps to the same client-facing outcome on both transports because
classification lives in **one** place: `errkind.Classify(err) → Kind`. Each
transport only maps `Kind` to its wire form.

```text
                                    ┌─────────────────────────────┐
   domain sentinels ──────────────► │  errkind.Classify → Kind    │ ◄─── an error that carries its Kind
   (auth.*, storage.*, cluster.*,   │  (single source of truth)   │      (ErrorKind() tag)
    context.*)                      │                             │
                                    └──────────────┬──────────────┘
                                                   │
                            ┌──────────────────────┴───────────────────────┐
                            ▼                                              ▼
               http/response.FromError → status + helper        grpc/status.FromError → codes.*
```

An error that carries its own `Kind` (`ErrorKind()`), such as the refusals of
the agent service's credential reset, `FailedPrecondition`, is classified by its
tag: `errkind.Classify` trusts it.

## Leader hint: `X-Leader`

`X-Leader` tells an HTTP client where the cluster leader is, and it has one
meaning: the **HTTP address of the leader, `host:port` with no scheme**. It is
the host of the leader's raft advertise address, or on the database backend of
its `cluster.database.advertise_addr`, as written, with the port of the listener
the request came in on, which every replica is assumed to serve (the same-port
assumption). It is a hint to retry at, not an order.

It goes out on:

- the 503 of a write that reached a follower (`cluster.ErrNotLeader`) or lost
  leadership while it was committing (`cluster.ErrLeadershipLost`), answered by
  `response.FromError`; the refresh of a session on a follower with
  `auth.rotate_refresh` is one;
- the 503 of the removal of the leader through the membership API, which hands
  the leadership over first and answers with `response.NotLeader`, given the
  leader's address the handler read once, so that the removal is repeated at the
  new leader (see "Cluster" in `internal/handler/README.md`);
- the 502 the `Leader` middleware answers when it cannot reach the leader it
  forwards a write to. A forward that fails to connect sent nothing, as at a
  handover: the follower first waits up to `cluster.HandoverWait`, 3 s, for its
  view of the leader to move, and serves the write itself once it leads, or
  sends it to the next leader once (`TestLeaderSendsAWriteAgainAfterAHandover`);
  a forward that was ever handed a connection is never sent again
  (`TestUnsentNeedsNoConnection`). A connect gives up after
  `cluster.ForwardDialTimeout`, 2 s; so does a TLS handshake, which then answers
  the 502 at once, without the wait, as the leader may be up. A write that
  reaches a follower while it knows no leader waits for one the same way, and
  gets the 503 without `X-Leader` below when none comes
  (`TestLeaderWaitsForALeaderWhenItKnowsNone`). The middleware puts why it
  refused a write in the error slot, and logs it through `LeaderOptions.Log` on
  the UI listener, which no access log wraps
  (`TestLeaderLogsTheWritesItRefuses`);
- the 503 the `Leader` middleware of a follower answers for a write another node
  forwarded already: a forward carries `X-Podium-Forwarded`, and a follower
  never forwards a write that carries it again, so a write crosses one node at
  most, even when two followers take each other for the leader, through a stale
  view or ports that differ between nodes (`TestLeaderForwardsAWriteOnce`). A
  client that sends the header itself only keeps its own write from being
  forwarded; the leader serves a marked write as any other. gRPC marks a
  forwarded call the same way, see below.

A 503 that carries it is a routing condition, not a failure of the node, so the
access log (`Logger`) records it at WARN, where any other 5xx is an ERROR.

It is never sent when that address cannot be derived: this node is the leader,
no leader is known, or the port of the listener is not known
(`LeaderOptions.ForwardPort` is 0, which answers a write on a follower with a
503 without it). The leader's raft address is not sent in its place.

Every answer sets it through `response.SetLeader`, from the one derivation of
the address (`cluster.LeaderAddr`, which the `Leader` middleware also forwards a
write to). The middleware hands it to the handlers as a function in the request
context (`httpctx.Leader`), asked when the answer is written, since the leader
can change while a request runs. A handler that chooses its answer by the
address asks once, and answers with what it read: two asks can give two leaders,
or one and none.

### gRPC: `x-leader`

The gRPC `x-leader` header metadata has the same meaning for the gRPC listener:
the **gRPC address of the leader, `host:port`**, the host of the leader's raft
advertise address, or on the database backend of its
`cluster.database.advertise_addr`, as written, with this node's gRPC port
(`grpc.addr`), from the same derivation, so the same-port assumption holds for
gRPC too. It goes out with the `Unavailable` of a write the follower does not
forward: a write stream, a unary write the `Forwarder` has no call for, a call
another node forwarded already (`x-podium-forwarded`, so a call crosses one node
at most; as with `X-Podium-Forwarded`, a client that sends it itself only keeps
its own call from being forwarded), and a forward the leader never answered
(`leader unreachable`), once the follower waited up to 3 s for its view of the
leader to move and it did not: a view that moves has the follower serve the
write itself or send it to the next leader, a `Report` and an `UploadLogs` being
safe to repeat (`TestUnaryLeaderSendsAReportAgainAfterAHandover`). A follower
that knows no leader holds a write it forwards for a leader the same way, and a
caller that gives up meanwhile gets its own deadline, which counts as no
refusal. The first connect to a leader, handshakes included, gives up after 2 s
(`TestForwarderGivesUpOnALeaderThatNeverAnswers`); later attempts on the same
connection follow grpc-go's backoff. A write that a follower forwards gets the
leader's own answer instead, and its hint when that answer is the `Unavailable`
of a node that does not lead, which refused the call as a forwarded one. The
heartbeat of a poll, which the agent API sends with `Forwarder.Call`, waits for
no handover: without a leader it is `Unavailable` with a `RetryInfo` of 2 s, and
the agent polls again. As for HTTP, it is not sent when no leader is known or
the gRPC port is unknown, and the raft address is never sent in its place. The
follower's own `Unavailable` answers, `not the leader` and `leader unreachable`,
carry a `RetryInfo` of 2 s with or without the hint
(`TestUnaryLeaderAnswersWithTheLeadersGRPCAddress`): the SDK waits it out and
calls again, where an `Unavailable` without one has it back off.

A `not the leader` answer with the hint is a routing condition, so `UnaryLogger`
logs it at WARN. An `Unavailable` that carries a `RetryInfo` tells the client
when to come back, so `UnaryLogger` logs it at WARN too: the follower's own
answers, `leader unreachable` included, which HTTP logs as an ERROR 502, and the
agent API's answers of a node that cannot serve a call yet. An `Unavailable`
with neither stays an ERROR (`TestUnaryLoggerLogsRoutingAnswersAtWarn`). A call
that `UnaryLeader` passed on carries in its context how to ask where the leader
is: a handler whose call meets a leadership error all the same, as the agent API
does on a leader that lost its leadership, answers it with
`interceptor.HintLeader`, which sets the hint of the leader the node knows then,
and the mark of a routing answer, so `UnaryLogger` logs it at WARN as well; with
no leader known it sets neither. `StreamLogger` logs every stream at INFO when
it ends, a failed one included, as before, but a health `Watch` (see "gRPC"
above).

## TLS

`tlsconf` turns PEM file config into `*tls.Config`; the shared `config.TLS`
block drives it. Both halves are opt-in:

- `tls.server` → the CP's serving identity for the UI and API listener and the
  agents' gRPC listener. Neither asks for a client certificate: browsers log in,
  and agents authenticate with their bearer token. The ops listener serves plain
  HTTP. Empty, the listeners serve plaintext, and a follower forwards in
  plaintext.
- `tls.forward` → how a follower checks the leader it forwards a write to:
  `ca_file` in place of the system roots, `server_name` in place of the leader's
  host. A follower presents no client certificate. Empty is no plaintext: a
  follower that forwards over TLS, as it does with `tls.server`, checks the
  leader against the system roots, for the leader's host.

Applied uniformly: one server certificate for those listeners, one client config
for the `Leader` middleware, whose follower forwards writes to the leader over
TLS when `tls.server` is set (`LeaderOptions.TLSClientConfig`), and for the gRPC
`Forwarder`, which forwards a follower's agent writes and polls' heartbeats
under the same rule: TLS when `tls.server` is set, checked against
`tls.forward.ca_file`, or the system roots, for `tls.forward.server_name`, or
the leader's host (of its raft, or database, advertise address). podium dials
nothing else, an agent least of all. Both forwards dial the leader directly: the
`Leader` middleware's transport has no proxy, and the `Forwarder` dials with
`grpc.WithNoProxy`, so neither takes `HTTP_PROXY` or `HTTPS_PROXY` from the
environment. The raft transport between nodes has TLS of its own,
`cluster.raft.tls` (see `internal/raft`).
