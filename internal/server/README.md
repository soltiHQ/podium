# internal/server

Unified lifecycle management for all runtime components of the control plane.

## Package map

```text
server/
├── runner.go       Runner interface (Name / Start / Stop)
├── server.go       Server orchestrator: starts, monitors, shuts down runners
├── config.go       ShutdownDelay and ShutdownTimeout configuration
├── error.go        RunnerError, RunnerExitedError, sentinel errors
│
└── runner/
    ├── base/        leader-gated tick runner and term task, the base of the tick runners
    ├── grpcserver/  gRPC listener → grpc.Server.Serve
    ├── httpserver/  TCP listener  → http.Server.Serve
    ├── ops/         ops listener: /livez /readyz /leaderz /version /metrics, over httpserver
    ├── history/     periodic retention of the run archive and the task logs
    └── lifecycle/   periodic agent liveness checks (active → … → deleted)
```

## Runner interface

```go
type Runner interface {
    Name()  string
    Start(ctx) error   // blocks until done: the listener runners until Stop, the others until Stop or ctx cancelled
    Stop(ctx)  error   // graceful shutdown within ctx deadline
}
```

## Orchestration flow

```text
  New(cfg, logger, runners...)
        │
        ▼
  Run(ctx)
        │
   ┌────┴────────────────────────┐
   │  for each runner            │
   │    go runner.Start(runCtx)  │
   └────┬────────────────────────┘
        │
   ◄────┤  wait for:
        │    • ctx.Done()           → external signal (SIGINT/SIGTERM)
        │    • runner exited        → unexpected exit or fatal error
        │
        ▼
  Shutdown(background ctx + shutdown_timeout)
        │
   ┌────┴────────────────────────┐
   │  for each runner            │  ← all at once, no order
   │    go runner.Stop(ctx)      │
   └────┬────────────────────────┘
        │
        ▼
  wg.Wait() → errors.Join(errs...)
```

The signal that reaches `Run` is the end of a longer sequence that `app.App.Run`
drives: it turns readiness off and waits `server.shutdown_delay` before it lets
`Run` see the cancellation (see "Shutdown" in `internal/config/README.md`).

A runner that returns nil once the signal has cancelled its context, as the tick
runners do, did not exit on its own: `Run` returns the signal's
`context.Canceled`, not a `RunnerExitedError`, also when that return reaches it
together with the signal (`TestRunReportsTheSignalWhenRunnersEndWithIt`).

## Runner implementations

| Runner | Tick-based | Purpose |
| -- | -- | -- |
| `httpserver` | no | Serve HTTP (UI + REST API, ops) |
| `grpcserver` | no | Serve gRPC (the agent service, `solti.agent.v1.AgentService`, and health) |
| `lifecycle` | yes | Transition stale agents through statuses |
| `history` | yes | Prune the run archive and the task logs |

### Server runners (httpserver, grpcserver)

Both follow the same pattern:

1. `New` validates config and handler/server
1. `Start` binds a TCP listener, serves, and blocks until `Stop`; it ignores its
   context
1. `Stop` shuts down gracefully, falls back to hard close on timeout. For
   `httpserver` that means the listener closes, the requests in flight finish,
   and the ones still running at the deadline are cut (their context is
   cancelled and the connection closed); `Config.OnShutdown` runs as `Stop`
   starts, and is how a stream is told to end. For `grpcserver` it is
   `GracefulStop`, then `Stop`.
1. `Bound()` closes once `Start` has tried to bind, or once a `Stop` that came
   first has run; `Addr()` is the bound address, `""` before it is bound, when
   the bind failed, or after such a `Stop`. A mutex orders `Stop` with the bind:
   a `Stop` that comes while `Start` binds waits for it, then shuts the server
   down.
1. A `Stop` that comes before `Start` marks the runner stopped and closes
   `ready`: `Start` then returns nil at once and never binds, and `Addr()` stays
   `""`. That is the order when a runner exits, or the shutdown signal comes,
   before the goroutine of another runner has reached `Start`: `Run` stops every
   runner at once, and the late one neither binds nor holds `Run` until
   `server.shutdown_timeout` (`TestStopBeforeStartNeverBinds`,
   `TestRunReturnsAtOnceWhenARunnerIsStoppedBeforeItStarts`).

### Metrics

`GET /metrics` on the ops listener (`ops.addr`, see "Ops listener" in
`internal/config/README.md`) serves the Prometheus exposition of
`internal/metrics`: one private registry, never the global default, with the Go
and process collectors. It is unauthenticated like the other ops routes, so it
shares their network boundary, and a node whose `ops.addr` is `""` records the
metrics and serves none. Every name starts with `podium_`. No label carries an
agent, user, spec, task or session ID, or a token
(`TestMetricsLabelsAreBounded`): the `route` of the HTTP metrics is the matched
mux pattern, or `other`, the `method` is a standard method or `other`, and the
other labels take the fixed values below.

| Metric | Type | Labels | Meaning |
| -- | -- | -- | -- |
| `podium_build_info` | gauge | `version`, `commit`, `goversion` | Always 1; `commit` is `unknown` when the binary carries none. |
| `podium_http_requests_total` | counter | `server`, `route`, `method`, `code` | Requests of the `ui` listener, counted outside every other middleware. |
| `podium_http_request_duration_seconds` | histogram | `server`, `route`, `method` | `prometheus.DefBuckets`. A response with `Content-Type: text/event-stream` is counted above and not timed. |
| `podium_grpc_requests_total` | counter | `method`, `code` | Calls of the gRPC listener, by full method and status code. |
| `podium_grpc_request_duration_seconds` | histogram | `method` | `prometheus.DefBuckets`. Unary calls only: a stream is counted above and not timed. |
| `podium_agent_requests_total` | counter | `rpc` (`poll`, `report`, `upload_logs`), `outcome` | How each call of the agent service ended, on the node that decided it, see below. |
| `podium_agent_log_bytes_total` | counter | none | Bytes of task log records this node took in from agents and stored, a record's line and 64 each, records sent again included. |
| `podium_logins_total` | counter | `outcome` (`ok`, `failed`, `limited`) | UI login attempts that reached the login service (`access.Service.Login`); `failed` is a wrong subject or password, a user without permissions, and any other error, an empty subject or password included, `limited` an attempt the login limiter refused. |
| `podium_agents` | gauge | `status` (`active`, `inactive`, `disconnected`) | Agents in this node's store, read at scrape. |
| `podium_rollouts` | gauge | `status` (`pending`, `synced`, `failed`) | Rollouts in this node's store, read at scrape. |
| `podium_store_commit_duration_seconds` | histogram | `backend` (`raft`) | A raft write from proposal to answer, which only the leader makes. Buckets from 0.5 ms to 1 s. The memory and database backends have none. |
| `podium_store_failed` | gauge | none | 1 while the store has failed, as `/readyz` reports `storage failed`: on the database backend, while the last ping of the primary failed; 0 otherwise, and always on memory and raft. |
| `podium_forwarded_writes_total` | counter | `server` (`ui`, `grpc`) | Writes a follower sent to the leader, by the listener they came in on, the heartbeat of each agent poll included, whatever the leader answered, one it could not reach included, which the agent service's outcomes count as `unavailable` too. Raft followers and the database backend's; memory forwards nothing. |
| `podium_database_leader` | gauge | none | Database backend only, as every `podium_database_*` series: 1 while this replica holds the lease, read at scrape. |
| `podium_database_lease_renewals_total` | counter | none | Renewals of the lease that landed. |
| `podium_database_lease_losses_total` | counter | none | Terms of this replica that ended before its stop: no renewal landed within two thirds of the lease, or a renewal or a write found the lease moved. A clean stop, which releases the lease, is none. |
| `podium_database_events_dropped_total` | counter | none | Events that never reached the database, each applied on this replica alone: the queue was full, the write failed, or the transport had stopped. |
| `podium_database_pool_max_open_connections` | gauge | `pool` (`primary`, `replica`, `lease`) | The cap of each pool, from its `database/sql` statistics, read at scrape; `replica` exists only with `cluster.database.replica_url`. |
| `podium_database_pool_open_connections` | gauge | `pool` | Each pool's connections, in use and idle. |
| `podium_database_pool_in_use_connections` | gauge | `pool` | Each pool's connections in use. |
| `podium_database_pool_idle_connections` | gauge | `pool` | Each pool's idle connections. |
| `podium_database_pool_wait_count_total` | counter | `pool` | Connections a pool's callers waited for, the pool at its cap. |
| `podium_database_pool_wait_duration_seconds_total` | counter | `pool` | Seconds a pool's callers waited for a connection. |

The outcomes of `podium_agent_requests_total`:

| Outcome | A call that |
| -- | -- |
| `ok` | was served for an agent that podium knew. |
| `enrolled` | was a poll that added a new agent: its first. Polls only. |
| `unauthenticated` | carried a missing or wrong token. |
| `refused` | was a first contact whose token the enrollment secret does not derive. |
| `invalid` | failed validation, the size caps, the capability caps and the token length included. |
| `rate_limited` | the budget of its agent, the limit on token failures, or the leader's log ingest rate refused (`ResourceExhausted`, with a `RetryInfo`). |
| `unavailable` | this node could not serve: a follower that has no leader to forward to, or cannot reach it, a leader that lost its leadership, a store that failed or is not ready, such as one without its store identity yet, or a report or a log upload of an agent without a row, until its next poll registers it. |

An outcome is counted once, on the node that decides it: the leader counts the
polls it serves, those a follower forwarded included, and every report and log
upload; a follower counts only what it decides itself, `invalid`,
`rate_limited`, and `unavailable` when no leader is known or reachable,
including the writes it cannot forward. The series of
`podium_agent_requests_total`, `podium_logins_total` and
`podium_forwarded_writes_total` exist from the start at 0, `enrolled` for polls
only, and so does `podium_store_failed`; the `podium_database_*` series exist on
the database backend alone (`TestDatabaseMetrics`), where no label or value
carries a URL, a host or a parameter of one.

`podium_agents` and `podium_rollouts` are read when the scrape runs, each with
one read of the store that counts the rows where they live (`storage.Counter`),
and copies none: over 5000 agents and 5000 rollouts the two counts took 0.16 ms
and allocated 384 bytes, where scanning the rows took 3.3 ms and 4.5 MB
(`BenchmarkInventoryOnly5000Agents` and `BenchmarkScanInstead5000Agents`, on one
Apple-silicon laptop under Docker), and a whole scrape 0.5 ms
(`BenchmarkScrape5000Agents`). A raft follower reads its own replica, so its
inventory is as stale as its reads (see "Reads on a follower" in
`internal/raft/README.md`). A store that fails to count leaves its gauges out of
that scrape and does not fail it.

The raft node's own metrics are listed in "Metrics" of
`internal/raft/README.md`.

### Tick runners (lifecycle, history)

Both follow the same pattern:

1. `New` validates store dependency
1. `Start` runs a `time.Ticker` loop, calling `tick()` each interval
1. `Stop` closes a signal channel; safe for multiple calls
1. `tick()` lists entities, filters actionable ones, applies transitions

A tick runner is built on `runner/base`, which ticks only while this replica
leads. `base.Runner.OnLeader(fn)` registers a function to run each time the
replica takes leadership, before the first tick of that term. The history runner
uses it to tell the history service that another replica may have written
history in the meantime, and the lifecycle runner to start the grace of the term
(below).

`base.NewTermTask` builds a runner of `runner/base` that never ticks: it runs a
task once at the start of each leadership term. A task that fails while the term
lasts logs one WARN and runs again after a pause, from 1s doubling up to 1m; a
term that ends first, by a leadership loss or a shutdown, leaves the task to the
next term, with one INFO. The app runs three: `logs`, which counts the task logs
that the logs service bounds, `agent-credentials` while agent auth is required,
and in raft mode and in the database mode `bootstrap`, which creates the store
identity and seeds, see `internal/bootstrap/README.md`.

### Lifecycle runner

Each tick takes the agents whose next-heartbeat deadline has passed (or was
never set) and moves them along `active → inactive → disconnected → deleted` by
how long they have been silent. Each poll is an agent's heartbeat, and `hb` is
`lifecycle.default_heartbeat` (30s). A poll waits up to 25s and the agent polls
again at once, so loading refuses a `default_heartbeat` × `inactive_multiplier`
below 30s, a poll's wait and 5s more: every agent waiting on a poll would turn
inactive before its next one.

| State | Silence greater than | With hb = 30s |
| -- | -- | -- |
| `inactive` | `inactive_multiplier` (2) × hb | 60s |
| `disconnected` | `disconnect_multiplier` (5) × hb | 150s |
| deleted | max(`delete_after` (24h), `delete_multiplier` (10) × hb) | 24h |

- **Grace at each leadership term.** Silence counts from the later of the
  agent's last poll and the start of this replica's current leadership term, set
  before the term's first tick, so neither an outage nor the time in which
  another replica led, or none did, is held against the agents: each agent that
  has not polled yet walks through every state in order and gets the full
  thresholds to poll again first. A replica that takes leadership long after it
  started gives the grace all the same. The grace restarts with every term, so a
  control plane restarted, or a cluster whose leader changes, more often than
  the deletion threshold deletes no silent agent. On the memory backend the one
  term starts when the runner does.
- **Status only gets worse.** Lifecycle never lowers a status: an agent that was
  already `disconnected` stays so during the grace, and only a poll makes an
  agent `active` again. No event is recorded when the status does not change;
  each change records `agent_inactive`, `agent_disconnected` or `agent_deleted`.
- **Deletion drops the row and the reported tasks.** Deleting an agent drops its
  row, and with it the labels operators set on it, and the tasks it reported,
  orphans included, in the same transaction
  (`TestDeletionKeepsRolloutsAndCredential`); its rollouts and its credential
  stay. When it polls again, its credential still authenticates it, and it is
  created anew, at the store's next revision and without labels: its rollouts
  are its desired state again, its next full report lists its tasks again, and
  the next Deploy of a spec that targets it by labels deletes its rollout,
  unless the labels are restored first.
- **An operator's delete drops the rollouts too.** `DELETE /api/v1/agents/{id}`
  (`agents:delete`, see `internal/handler/README.md`) removes the agent's row,
  if it has one, every rollout of the agent ID and every task it reported,
  orphans included, in one transaction, where lifecycle deletion leaves the
  rollouts so that a returning agent resumes them. So it also drops what
  lifecycle deletion leaves: the rollouts of an agent that lifecycle deleted,
  which has no row. It answers 404 only when the ID has neither a row nor a
  rollout. It keeps the credential and the execution history, as lifecycle
  deletion does, and records `agent_removed` with the actor, which is no issue,
  unlike lifecycle's `agent_deleted`; it also closes the agent's open
  `agent_inactive` and `agent_disconnected` issues, as a reconnect does. An
  agent that still runs registers again at its next poll with its credential,
  and comes back with no labels and no rollouts, so it removes the tasks podium
  deployed to it; the tasks of another podium store stay, as orphans. To keep it
  out, and keep its tasks running on a decommissioned agent, reset its
  credential first (`POST /api/v1/agents/{id}/credential`): its old token is
  then refused, so it receives no desired state, and only the new one brings it
  back.
- **`delete_after` is a floor.** No agent is deleted sooner, whatever
  `delete_multiplier` says. With the defaults (heartbeat 30s, multiplier 10,
  `delete_after` 24h) the multiplier threshold is 5m and never beats the floor.
  It wins only with a `default_heartbeat` × `delete_multiplier` above 24h.

### History runner

Each tick, every `history.collector.tick_interval` (5s) while the replica leads,
prunes the archive of finished runs to `history.archive.*` and the task logs to
`history.logs.*` (see "Observed run history" in `internal/config/README.md`).
Nothing collects runs from the agents: the leader archives the finished runs
each `Report` carries as it stores the report (`internal/service/report`), and
appends the logs each `UploadLogs` carries (`internal/service/logs`). A failed
pass logs one WARN and waits for the next tick.
