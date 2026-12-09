# internal/handler

HTTP and gRPC request handlers for the control plane.

## Package map

```text
handler/
├── handler.go             package documentation
├── api.go                 API — constructor, route registration, permissions and roles lists, JSON body decoding
├── api_users.go           API — users, their passwords and sessions
├── api_agents.go          API — agents, labels, credential reset, the task list and the orphan purge
├── api_agent_task.go      API — task detail, cancel and the task log stream
├── api_history.go         API — run history
├── api_specs.go           API — specs and deploy
├── api_spec_placement.go  API — the placement preview and its plan token
├── api_dashboard.go       API — the dashboard and issue dismissal
├── api_cluster.go         API — the cluster status and membership routes of a raft node
├── agentapi.go            AgentAPI — solti.agent.v1.AgentService: Poll, Report, UploadLogs
├── ui.go                  UI — full-page HTML renders (login, dashboard, detail pages)
├── ui_history.go          UI — the history page
└── static.go              Static — embedded file serving (CSS, JS, images)
```

## Handlers

| Handler | Transport | Constructor | Dependencies |
| -- | -- | -- | -- |
| `API` | HTTP | `NewAPI` | user, access, session, credential, agent, spec, history, desired-state and task log services + change feed, event hub, stream limiter, log stream access check; the cluster service in raft mode (`WithCluster`) |
| `AgentAPI` | gRPC | `NewAgentAPI` | agent, desired-state, report and task log services, change feed, workload catalog, leadership, forwarder (raft and database modes), agent limiter, client IP resolver (raft and database modes), whether agent auth is required; the event hub (`UseHub`) and the metrics (`Observe`) |
| `UI` | HTTP | `NewUI` | access + spec services, event hub, client IP resolver, cookie Secure policy |
| `Static` | HTTP | `NewStatic` | embedded `ui.Static` filesystem |

All constructors panic on nil dependencies — fail-fast at startup. The client IP
resolver is the exception: nil means no trusted proxies; so are the agent API's
forwarder, nil in memory, which always leads, and workload catalog, nil wanting
no schema.

## Route registration

```text
mux (http.ServeMux)
│
├── API.Routes(mux, auth, _, common...)
│     auth enforced at mux level, permissions per-method inside handler;
│     the task detail, cancel, log stream and orphan purge routes take theirs at registration
│
├── UI.Routes(mux, auth, optionalAuth, perm, common...)
│     perm(enum.Permission) added per-route at mux level; optionalAuth guards /logout
│
└── Static.Routes(mux)  ← no middleware

grpc.Server
│
└── AgentAPI  ← registered by app on the gRPC listener (agentv1.RegisterAgentServiceServer), next to grpc.health.v1
```

## Middleware model

```text
  API:   common → auth → handler → middleware.RequirePermission(enum.*)
                                    └── per-method, wraps individual http.HandlerFunc

  UI:    common → auth → [perm(enum.*)] → handler
                          └── per-route, added at mux registration
```

API checks permissions **inside** handler methods (per-action granularity). UI
checks permissions **at registration** (per-route granularity).

## API endpoints

`TestRoutePermissionMatrix` (`route_permissions_test.go`) holds this table as
code and checks it against the registered routes: every new `/api/v1` route
needs a row there.

Endpoints that read a JSON body (user create, update and password, agent labels,
spec create and update, cluster member add) require
`Content-Type: application/json`, parameters allowed; any other type gets 415
`Content-Type must be application/json.`. A cross-site HTML form cannot send
that type. In front of every route, `app` refuses cross-origin browser mutations
with 403 (see `internal/config`, "Browser sessions").

### Users `/api/v1/users`

| Method | Path | Permission |
| -- | -- | -- |
| GET | `/api/v1/users` | `UsersGet` |
| POST | `/api/v1/users` | `UsersAdd`; also `UsersEdit` to set roles or permissions |
| GET | `/api/v1/users/{id}` | `UsersGet` |
| PUT | `/api/v1/users/{id}` | `UsersEdit` |
| DELETE | `/api/v1/users/{id}` | `UsersDelete` |
| GET | `/api/v1/users/{id}/sessions` | `UsersGet` |
| POST | `/api/v1/users/{id}/disable` | `UsersEdit` |
| POST | `/api/v1/users/{id}/enable` | `UsersEdit` |
| POST | `/api/v1/users/{id}/password` | `UsersEdit`; 12 to 72 characters, else 400 |

`PUT /api/v1/users/{id}` is a patch applied inside the transaction. A non-empty
`subject`, `name` or `email` and a present `role_ids` or `permissions` list
(`[]` clears it) replace the stored value; everything else stays as the
transaction reads it. Fields the request does not set keep a change committed
meanwhile, and `disabled` always does (see disable and enable). A present
`role_ids` or `permissions` list overwrites the stored set, so of two edits of
one user the later one's lists win, unless it names with `If-Match` the version
it is based on (below).

`GET /api/v1/users/{id}` answers `ETag: "<tag>"`, and the UI edit form carries
the same tag. The tag is the lowercase hex of the first 16 bytes of SHA-256 over
every stored field of the user: ID, subject, email, name, disabled, role IDs,
permissions, creation time and update time, with strings and lists length
prefixed. It is computed, never stored. It does not rest on the update time
alone, which two changes may share when they read the same clock and which a
writer may set, so it changes whenever any stored field does, whichever write
made the change: update, disable or enable. A write that stores what is already
stored leaves it as it was. A change to the permissions of a role is not a
change of the user and leaves it too.

`PUT` takes the tag as `If-Match`, read the way Deploy reads it (see Specs): RFC
9110 lists over every `If-Match` header, strong tags with or without their
quotes; a weak tag never matches, and a blank header names no tag. The update
transaction compares the list with the user it reads, after the target ceiling
(a caller who may not manage the user gets 403 whatever the tag) and before the
patch is applied. When none of the tags names the stored user, nothing is
written and the answer is 412
`User changed since it was read; reload and retry.`; a user deleted meanwhile is
still 404. Without `If-Match`, or with `*` anywhere in it, the patch is applied
to the stored user as it is, as before: API clients that never read before they
write keep working, and of two such edits the later one's role and permission
lists win. A client that sends those lists should send the tag. Only the update
takes `If-Match`; disable, enable, delete and the password route do not. The UI
edit form always sends the tag of the user it shows, so a form that went stale
is refused instead of reverting a concurrent role or permission change (see
`ui/README.md`).

### Sessions `/api/v1/session`

| Method | Path | Permission |
| -- | -- | -- |
| POST | `/api/v1/session/{id}/revoke` | `UsersEdit` |

### User-management ceilings

The user, credential and session services enforce these inside the transaction
of the mutation:

- **Grant ceiling.** Create and update may give a user, directly or through
  roles, only permissions the caller holds → 403. A permission name outside
  `enum.All` in the request → 400; one already stored grants nothing and never
  blocks the caller.
- **Target ceiling.** Update, disable, enable, delete, password and session
  revoke on another user need every permission of that user → 403. On yourself
  the self rules apply instead: no change of your own roles or permissions, no
  self delete or disable → 400.
- **Last admin.** A delete, disable or role/permission change that would leave
  no enabled user holding every permission → 409.

### Agents `/api/v1/agents`

| Method | Path | Permission |
| -- | -- | -- |
| GET | `/api/v1/agents` | `AgentsGet` |
| GET | `/api/v1/agents/{id}` | `AgentsGet` |
| DELETE | `/api/v1/agents/{id}` | `AgentsDelete` |
| PUT | `/api/v1/agents/{id}/labels` | `AgentsEdit` |
| POST | `/api/v1/agents/{id}/credential` | `AgentsReset` |
| GET | `/api/v1/agents/{id}/tasks` | `AgentsGet` |
| GET | `/api/v1/agents/{id}/tasks/{taskID}` | `AgentsGet` |
| POST | `/api/v1/agents/{id}/tasks/{taskID}/cancel` | `AgentsEdit` |
| GET | `/api/v1/agents/{id}/tasks/{taskID}/logs/stream` | `AgentsGet` |
| POST | `/api/v1/agents/{id}/orphans/purge` | `AgentsEdit` |
| GET | `/api/v1/history` | `AgentsGet` |

`POST /api/v1/agents/{id}/credential` (no body) issues the agent a new
credential in place of the one it holds, in one transaction. From its commit
podium refuses the old token on every call of the agent (`Unauthenticated`)
(`TestResetCredentialRevokesTheOldToken`). The new credential keeps the
enrollment time.

- With an enrollment secret set it is a derived credential (see
  `internal/config`, "Enrollment secret"), and it names the current secret,
  whatever secret the old one derived from. Its generation is the later of the
  old generation plus one (a stored credential has none and counts as 0) and the
  time of the reset in Unix seconds, at least 1 and below the last generation
  (`TestResetCredentialIssuesTheLaterOfTheNextGenerationAndTheTime` and
  `TestResetTakesTheTimeFloor` in `internal/service/agent`). The time is there
  because the old generation can be below one that was issued and revoked: a
  stored credential counts as 0 though its agent held derived ones before (a
  secret removed, a reset while none was set, the same secret set again), and a
  restored backup brings a credential back below the generations reset since
  (`TestResetAfterAStoredInterludeRevivesNoGeneration` and
  `TestResetAfterARestoredBackupExceedsEveryGenerationIssued`). The generation
  is above every earlier one as long as each reset of the agent falls in a later
  second than the one before it, on the clock of the leader, the node that
  serves the reset; a reset in the same second as the last takes the generation
  after it. The answer is `{"agent_id", "token", "generation"}`, and
  `podium agent-token --generation <generation> <agent-id>`, run with the
  secret, prints the token again.
- Without a secret it is a stored credential, as trust on first use stores
  tokens, with a new random token of 32 bytes as 64 lowercase hex digits
  (`TestResetWithoutSecretIssuesRandomToken`). The answer has no `generation`,
  and nothing derives that token again.
- 404 when the ID has no credential, with or without an agent row. 409 while
  `agent_auth.require` is false, where podium checks no token, so there is
  nothing to reset and nothing changes (`TestResetRefusals`). 409 too for a
  derived credential at the last generation (4294967295): the next would wrap
  around to 0, the token its agent ID enrolls with.

No response, event or log other than this answer holds the token. The answer
carries `Cache-Control: no-store`; the event `agent_credential_reset` holds the
agent ID, its name and the actor, no token; no log line holds one, and no read
returns it. A reset without a secret also keeps its random token in the state,
as every stored token is kept, replicated in raft mode and in backups; a derived
credential holds no token. A token that was not kept is replaced by another
reset.

The agent has to be given the new token: until it is, podium refuses its polls,
reports and log uploads.

`DELETE /api/v1/agents/{id}` removes the agent's row, if it has one, every
rollout of the agent ID and every task it reported, orphans included, in one
transaction, so that it never loses one and keeps the other
(`TestDeleteIsAtomic` and `TestDeleteDropsReportedTasks` in
`internal/service/agent`). An agent that lifecycle deleted has no row and keeps
its rollouts (see `internal/server/README.md`): its delete drops them
(`TestDeleteDropsTheRolloutsOfAnAgentWithoutARow`). Its credential and its
execution history stay. It answers 204 with `HX-Redirect: /agents`, and 404 only
when the ID has neither a row nor a rollout. Once the delete is committed it
records `agent_removed` with the actor and the agent ID, and closes the agent's
open `agent_inactive` and `agent_disconnected` issues, as a reconnect does,
recording `issue_closed` by the actor when it closed one. `agent_removed` is no
issue kind, so the dashboard lists an operator's delete in its activity only;
lifecycle's deletion records `agent_deleted`, which stays an issue. An agent
that still runs registers again at its next poll with its credential, as a new
agent with no labels and no rollouts: its desired state then holds no task, so
the agent removes the tasks this store labelled, and the tasks of another store
stay, as orphans. To keep it out, and keep its tasks running on a decommissioned
agent, reset its credential first: its old token is then refused, so its polls
fail authentication and it receives no desired state, and only the new token
brings it back.

Both are leader writes. A follower forwards the reset like any write
(`TestResetThroughFollowerForwards`, in `internal/app`); no test sends the
delete through a follower, which forwards it by construction: the `Leader`
middleware forwards every `DELETE`, as every `POST`, `PUT` and `PATCH`. A write
that reached a follower or lost leadership answers 503, with `X-Leader` when the
node knows the leader (`TestWriteHandlersAnswerLeadershipErrorsWithTheLeader`,
both routes).

`AgentsDelete` and `AgentsReset` are in `enum.All`, so the Admin role holds
them, and no other built-in role does (`TestOnlyAdminMayResetOrDeleteAnAgent`).
As with `ClusterGet` and `ClusterManage`, a user who holds every permission
directly, not through the Admin role, does not gain them: bootstrap gives them
to the Admin role only, and such a user needs both to keep counting as an
administrator. `AgentsEdit` gives neither action.

The task log stream and the event stream (see "Other") run their route's access
check again every keepalive interval, 5s for task logs (`changefeed.Recheck`)
and 15s for events, whether they wrote or not: the session is live, the user
enabled and, for task logs, still holds `AgentsGet`. `app` builds both checks
from the session service with `middleware.Recheck`. A failed check, or one that
cannot be made (a storage error), ends the stream: within one check period of a
revocation, plus at most one blocked write (two keepalive intervals).
`EventSource` then reconnects through authentication and gets 401 or 403, or 503
if the store is unavailable. Before every write a stream sets its write deadline
two keepalive intervals ahead, so `http.write_timeout` ends no healthy stream.
The deadline drops a client whose write blocks, that is, whose buffers are full.
On a quiet stream the small keepalives can fit into the buffers for a long time,
so a reader that stopped reading is not guaranteed to be dropped then. Both
streams end as the UI listener starts to shut down (`handler.API.Drain` for task
logs).

#### Tasks, runs and logs

The agent views read the store alone: what agents reported (`Report`,
`UploadLogs`) and what podium deployed to them.

- `GET /api/v1/agents/{id}` adds the agent's sync state: `revision`, the
  revision of its desired state, `applied_revision`, the one it last reported it
  applied, and `in_sync`, true when it applied the current revision of this
  store; never before the store has its identity. `orphans` lists the tasks on
  the agent that another store labelled. `GET /api/v1/agents` gives the sync
  state and leaves `orphans` out.
- `GET /api/v1/agents/{id}/tasks` lists the tasks the agent reported of this
  store, by name: `limit` per page (default 100, at most 500), after the name
  `cursor`, with the `next_cursor` of the following page and the `total` of all
  that match. `slot` and `status` (the execution phase) filter by exact value. A
  task that podium manages, one of a rollout of the agent that holds a manifest,
  carries the `rollout`, with `pending_since` while it is pending, and the slot
  of its manifest. The page shows apart the rollouts of the agent whose task it
  has not reported, with their status and error, and the orphans, with the purge
  for `AgentsEdit`; it says when a rollout stays pending for more than 2 min
  while the agent is active. A failed rollout without a manifest, as the upgrade
  to agent pull leaves one with undeployed edits or a manifest it cannot build,
  is shown the same way, with its error, by its task's name
  (`TestAgentTasksListShowsFailedRolloutsWithoutAManifest`).
- `GET /api/v1/agents/{id}/tasks/{taskID}` answers `{task, runs}`: the task as
  the agent reported it and the newest 50 runs of it the archive holds, of the
  agent, the task's name and its UID.
- `POST /api/v1/agents/{id}/tasks/{taskID}/cancel` raises the cancel epoch of
  the agent's rollout of the task (`desired.Service.CancelTask`), which the
  agent applies from its next poll: 204 with `HX-Trigger`, 404 for a task podium
  does not manage and an unknown agent, 503 before the store has its identity.
- `POST /api/v1/agents/{id}/orphans/purge` asks the agent, in its desired state
  at the next revision, to delete its orphans (`desired.Service.PurgeOrphans`):
  204, 404 for an unknown agent, 503 before the store has its identity.
- `GET /api/v1/agents/{id}/tasks/{taskID}/logs/stream` sends, as Server-Sent
  Events, the stored records of one incarnation of the task, `task_uid` or the
  one the agent last reported, after the record named by `Last-Event-ID` (as
  `EventSource` reconnects) or else `after_id` (`0` for the first), then the
  records appended while it is open. A stream opened with neither starts at the
  incarnation's newest records whose bytes stay within 256 KiB, the newest one
  whatever its size (`logs.Service.TailStart`, read newest first from the
  primary), which is about what the browser's viewer keeps
  (`TestLogsStreamOpensAtTheNewestRecords`). Each frame is `id: <record ID>` and
  `data: <protojson agentv1.LogRecord>`. It watches the agent's logs
  (`changefeed.LogsKey`) before each read and reads again at least every
  `changefeed.Recheck`. 404 for an unknown agent, or without `task_uid` a task
  the agent did not report; 400 for an ID that is no record ID.

### Specs `/api/v1/specs`

| Method | Path | Permission |
| -- | -- | -- |
| GET | `/api/v1/specs` | `SpecsGet` |
| POST | `/api/v1/specs` | `SpecsAdd` |
| GET | `/api/v1/specs/{id}` | `SpecsGet` |
| PUT | `/api/v1/specs/{id}` | `SpecsEdit` |
| DELETE | `/api/v1/specs/{id}` | `SpecsDelete` |
| POST | `/api/v1/specs/{id}/deploy` | `SpecsDeploy` |
| GET | `/api/v1/specs/{id}/sync` | `SpecsGet` |
| GET | `/api/v1/specs/{id}/placement` | `SpecsGet` + `AgentsGet` |

The placement answers its plan token twice: as `plan_token` and as
`ETag: "<token>"`. The token is the lowercase hex of the first 16 bytes of
SHA-256 over the spec ID, version and generation and, sorted by agent ID, each
target's ID, whether it is a registered agent and is eligible, the runner Deploy
would use and the action on its rollout: `install` (no rollout yet) or `update`
(the rollout exists; Deploy brings it to the current generation). Agents that
hold only a rollout Deploy deletes, as they are no longer targeted, are not part
of it: an agent that leaves the targets already changes it. It is computed,
never stored, and leaves out `checked_at`, heartbeat observations and the state
of rollouts (status, observed generation), so neither a poll nor a report
changes it. A spec save changes it, through the version, even when generation
stays, and so does another deploy that created rollouts.

Deploy takes the token as `If-Match`, read as RFC 9110 lists over every
`If-Match` header: strong entity tags, each with or without its quotes. When the
plan recomputed in the deploy transaction has a token that no listed strong tag
names, Deploy writes nothing and answers 412
`Placement changed since it was previewed. Review it again.`. A weak tag never
matches, and a blank `If-Match`, or one of empty list elements only, names no
plan and gets the same answer. Only without `If-Match`, or with `*` anywhere in
it, Deploy checks no token, as before, so API clients that never preview keep
working.

A runner that is `schema_incompatible` carries `detail`: its schema fingerprint
differs from the spec's. The UI shows it as text.

A spec carries its workload beside the envelope, on create and update and in
every response:

```json
{
  "workload": {
    "api_version": "gitlab.solti.io/v1",
    "kind": "GroupPolicy",
    "schema_fingerprint": "<lowercase hex sha256>",
    "body": {}
  }
}
```

The former built-in task kind fields are gone. An invalid body is a 400 whose
message lists `path: message; …`, the first 20 problems. A fingerprint podium
does not hold is a 400, and so is one whose schema podium refuses, with a
message that names the fingerprint and the reason, and a body too costly to
validate: "the workload schema is too expensive to validate this body".

Numbers in a body are IEEE 754 doubles where a spec is encoded (the raft log and
snapshots, the database rows), so an integer must fit in ±2^53 to be kept
exactly. One beyond that which a double cannot hold exactly is a 400 whose
message names its path, in every storage mode, the memory mode included; one a
double can hold is kept as that double. Send 64-bit IDs as strings.

A save that changes nothing writes nothing, no longer bumps the version, and
records no `spec_updated` event and sends no refresh; it answers 204 as any save
does.

### Workload type catalog `/api/v1/workload-types`

| Method | Path | Permission |
| -- | -- | -- |
| GET | `/api/v1/workload-types` | `SpecsGet` |
| GET | `/api/v1/workload-types/{group}/{version}/{kind}` | `SpecsGet` |

The list answers a JSON array of
`{api_version, kind, fingerprints: [{fingerprint, agents, received}]}`, where
`agents` are the IDs of the agents that declare the fingerprint and `received`
says whether podium holds its schema. The type answers
`{api_version, kind, fingerprints: [{fingerprint, agents, received, schema}]}`;
`schema` is the raw JSON an agent sent, untrusted text.

### Dashboard `/api/v1/dashboard`

| Method | Path | Permission |
| -- | -- | -- |
| GET | `/api/v1/dashboard` | (any authed); each issue and activity entry needs its read permission |
| DELETE | `/api/v1/dashboard/issues` | the edit permission of the issue's subject |

Every event kind maps to a subject (`event.SubjectOf`):

| Subject | Event kinds | Read | Dismiss |
| -- | -- | -- | -- |
| agent | `agent_connected`, `agent_inactive`, `agent_disconnected`, `agent_deleted`, `agent_removed`, `agent_credential_reset` | `AgentsGet` | `AgentsEdit` |
| spec | `spec_created`, `spec_updated`, `spec_deployed`, `sync_failed` | `SpecsGet` | `SpecsEdit` |
| user | `user_*`, `session_created`, `rate_limited` | `UsersGet` | `UsersEdit` |
| unknown | `issue_closed` (it can name any subject) and unknown kinds | all three | all three |

### Cluster `/api/v1/cluster`

| Method | Path | Permission |
| -- | -- | -- |
| GET | `/api/v1/cluster` | `ClusterGet` |
| POST | `/api/v1/cluster/members` | `ClusterManage` |
| DELETE | `/api/v1/cluster/members/{id}` | `ClusterManage` |

Only a raft node registers these routes: `app` gives the API its cluster service
(`internal/service/cluster`, which holds the rules) with `WithCluster`. The
memory backend registers none, so its cluster paths answer as any path that the
UI's catch-all page route takes: 404 to an authenticated GET, 405 to an
authenticated POST or DELETE, and 401 without credentials, as before raft mode
had them (`TestClusterRoutesAbsentInMemory`). `cluster:get` and `cluster:manage`
exist in both modes, and appear in both among the permissions a user may be
given, but they guard only these raft-mode routes. Of the built-in roles only
Admin holds them, as it holds `enum.All` (`TestClusterRoutesNeedPermission`).
Bootstrap resets a stored Admin role that differs to its definition
(`TestBuiltinRolesReconciled` in `internal/bootstrap`), which it runs at a
memory start and at each raft leadership term (see
`internal/bootstrap/README.md`).

`GET /api/v1/cluster` is a read, so the node that gets it answers it itself, a
follower included: its cluster as it sees it. `node_id`, `role` (`leader`,
`follower`, `candidate` or `shutdown`), `leader_id` and `leader_address`, the
raft address of the leader it knows, both left out while it knows none,
`members`, each with its `id`, its raft `address` as the configuration writes
it, and its `suffrage` (`voter`, `nonvoter` or `staging`), `last_index`, the
index of the last entry of its log, and `config_fingerprint`, the fingerprint of
the settings that every replica must share, as this node holds them: the hex
SHA-256 over the digests of their five groups, `cluster.Fingerprint`
(`TestClusterStatusAnswer`). Nodes whose fingerprints differ do not share those
settings, so comparing the answers of every node shows drift that the nodes'
`config-check` runners also log (see "Configuration drift" in
`internal/raft/README.md`). The fingerprint is no secret, but whoever reads it
and knows the other settings can confirm a guess of a weak `auth.jwt_secret` or
`agent_auth.enroll_secret` offline, by computing the fingerprint of the guess:
it is served behind `cluster:get` only, and the secrets must be strong.

`POST /api/v1/cluster/members` takes `{"id": "n4", "address": "10.0.0.4:7000"}`,
a node's `node_id` and raft advertise address, and adds it as a voter.
`DELETE /api/v1/cluster/members/{id}`, with `?force=true` where the guard asks
for it, removes a member. Both are writes, which a follower forwards to the
leader, and both answer 204 once the change committed. The leader checks a
change against its latest configuration, read with its index, and applies it
against that index, so a change of the configuration in between refuses it
instead of slipping past the checks. Every refusal changes nothing
(`TestClusterRouteAnswers`):

| Status | When |
| -- | -- |
| 400 | a body without `id` or `address`; an `id` with `/`, `=`, a comma or spaces around it, which the member's route or `discovery.peers` could not name; an `address` that is not `host:port` with a port from 1 to 65535 or names no host; a `force` that is no boolean |
| 404 | no member has the `id` to remove |
| 409 | a member has the `id` already; a member answers at the `address` already, as written or under another name of the ip:port it answers at, which the message names with the member, `Member n2 of the cluster answers at 10.0.0.2:7000 already.`: the leader resolves the host of the `address` and of every member, skips a member whose host does not resolve, and refuses a shared ip:port, as one node must not be two voters; a removal that leaves fewer than 3 voters, without `force=true`, which the message names; the last voter, `The last voter cannot be removed.`, force or not; a configuration that changed after the leader read it, `configuration changed, retry` |
| 415 | a body that is not declared as JSON |
| 422 | no raft node of the cluster answers at the `address`, which the message names: before it adds a voter, the leader dials the address as the raft transport would and checks the certificate there as raft does, so that a typo never adds a voter nobody reaches, which raises the quorum |
| 500 | the leader cannot read its configuration: a read of its stores that fails, or gives index 0 or no server, logged at ERROR as `cannot read the raft configuration` (see "Membership" in `internal/raft/README.md`) |
| 503 | the write met a follower or lost leadership: with `X-Leader` when the node knows the leader, as every write (see "Leader hint" in `internal/transport/README.md`); a 404 or 409 of the rules above that the node could not confirm its leadership for, also with `X-Leader` when known, below; the leader's own removal, below |

The 404 and the 409s of the rules, an unknown member, an `id` or `address` in
use, the force guard and the last voter, come from the leader's own
configuration, which a deposed leader reads stale. So before it answers one, the
cluster service asks a quorum whether the node still leads the term it read the
configuration in (`cluster.Admin.VerifyLeader`), and answers 503, with
`X-Leader` when it knows the leader, as for a follower, when it does not, having
changed nothing (`TestRefusalsFromTheConfigurationConfirmTheLeadership` in
`internal/service/cluster`). A change the rules let through needs no check: a
deposed leader cannot commit it.

The leader asked to remove itself first hands its leadership over to another
voter, with hashicorp/raft's leadership transfer, so that writes resume without
an election timeout, and removes nothing yet. Once it knows the new leader, it
answers 503 with `X-Leader` and the message
`This node handed its leadership over and is still a member: repeat the request, at the leader that X-Leader names, to remove it.`,
the leader the node read once, so the header and the message agree. The request
repeated there, or at the same node, which now forwards it, removes a follower.
So the removal of the leader takes two calls, both of which a follower forwards
(`TestMembershipChangesThroughAFollower` in `internal/app`). When no new leader
is known after 5 s, or none can be named, the 503 has no `X-Leader` and says
`Leadership moved; no leader is known yet, retry.`. A transfer that fails, as
one to a dead voter that hashicorp/raft picked, removes nothing and answers 503
without `X-Leader`: remove dead members first. See "Membership" in
`internal/raft/README.md`, which also says how to replace a dead member, and
what becomes of a removed node, whose process must be stopped.

Every change that commits logs one INFO line, `cluster membership changed`, with
`actor_user_id`, `operation` (`add` or `remove`), `member_id`, `member_address`
and `force`; a hand-over logs one INFO line of its own,
`cluster leadership handed over before the removal of this node`, with the
`transfer` operation, the same fields and `leader_id` and `leader_address`. A
change that lost leadership while it committed, or whose node shut down before
its outcome was known, which may still take effect, logs one WARN line with the
same fields instead, `cluster membership change outcome unknown`. No line names
a token.

### Other

| Method | Path | Permission |
| -- | -- | -- |
| GET | `/api/v1/permissions` | `UsersEdit`; lists only the permissions the caller holds |
| GET | `/api/v1/roles` | `UsersEdit`; lists only the roles whose permissions the caller holds |
| GET | `/api/v1/events/stream` | (any authed); registered by `app`, sends refresh triggers only |

### Workload types and schemas

podium owns the envelope of a spec: identity, slot, targets, restart, interval,
timeout, backoff, rollout, history and logs. The body belongs to the agent. Each
runner declares the workload types it accepts, a group/version and a kind with a
JSON Schema per type, and podium validates a spec's body against those schemas.
podium has no built-in kinds: whatever an agent runs is an ordinary
agent-declared type, which the SDK rework brings.

**The schema exchange.** Each declared type carries `schema_fingerprint` (agent
proto `WorkloadType`, field 3): empty, or exactly 64 lowercase hex characters,
with at most 256 distinct fingerprints across all the runners of a poll.
Anything else is refused as any invalid capability is, see "Agent service"
below. podium answers the fingerprints it lacks with `PollResponse.want_schemas`
(field 4). The agent's next poll sends them in `PollRequest.schemas` (field 9,
`WorkloadSchema{fingerprint, schema}`), only for fingerprints declared in that
same request (`TestPollExchangesWorkloadSchemas`). podium recomputes each
fingerprint and rejects a mismatch. Other polls carry fingerprints only. A
schema is stored once per fingerprint and kept after no agent declares it. A
whole encoded poll stays within 256 KiB (`MaxPollBytes`), so an agent sends as
many requested schemas as fit, three 64 KiB schemas at most, and the rest in
later polls; a poll over 256 KiB is refused whole, its heartbeat included
(`InvalidArgument`).

A group-less `api_version` (such as `v1`) is a valid type, and two types may
share one fingerprint when their canonical schemas are identical.

**Fingerprint.** The lowercase hex sha256 of the RFC 8785 (JCS) canonical JSON
of the schema.

podium does not validate schemas or bodies: it stores a schema an agent sends
under its fingerprint, renders the spec page from it and places a spec on the
agents whose runner declares the same fingerprint. A schema is at most 64 KiB.

**Placement.** The agent routes a task to the first runner, in declared order,
whose type and labels match: the SDK router takes the first runner that declares
the spec's exact type and matches its runner labels, whatever its schema.
Placement evaluates that runner, and only that one. A target whose first
matching runner is not compatible is not eligible, even when a later runner
would take the body, since the agent never routes the task there; a later runner
whose type and labels match is not evaluated and has no reason.

Each runner gets one of these reasons, or none when it is not evaluated:

| Runner reason | Meaning |
| -- | -- |
| `compatible` | The runner declares the spec's schema fingerprint. |
| `workload_unsupported` | The runner does not declare the spec's exact type. |
| `runner_labels_mismatch` | The runner's labels do not match the spec's runner labels. |
| `schema_incompatible` | The runner declares another schema fingerprint. |
| `schema_unpublished` | The runner declares the type without a fingerprint. |

Each target gets one of these:

| Target reason | Meaning |
| -- | -- |
| `compatible_runner` | The evaluated runner is compatible; `selected_runner` names it. |
| `missing_agent` | The explicit target is not a registered agent. |
| `inventory_unknown` | The agent has reported no runners. |
| `workload_unsupported` | No runner declares the spec's exact type. |
| `runner_labels_mismatch` | A runner declares the type, but none matches the runner labels. |
| `schema_incompatible`, `schema_unpublished` | The reason of the evaluated runner. |

A target whose fingerprint differs from the spec's is not compatible. Deploy
refuses incompatible targets, and `inventory_unknown` ones, with 409
`Deployment blocked: a target cannot take this workload (<codes>). Review the placement preview.`

Placement is checked at Deploy only. A target that is no longer compatible since
the deploy (its schema, its runners or their labels changed) keeps the deployed
manifest in its desired state: the agent decides, and a manifest it refuses
comes back in its report as an apply error, which marks the rollout failed with
the agent's reason (see "Agent service").

## Agent service

Agents call `solti.agent.v1.AgentService` on the gRPC listener (`grpc.addr`,
`:50051`), each call with its bearer token; podium opens no connection to an
agent. `AgentAPI` (`agentapi.go`) serves the three calls:

| RPC | Served on | What it carries |
| -- | -- | -- |
| `Poll` | every replica; its heartbeat on the leader | The agent's heartbeat, which describes it, and the long-poll of its desired state. |
| `Report` | the leader | What the agent observed of its tasks, their finished runs, and the revision it applied. |
| `UploadLogs` | the leader | The captured output of the agent's tasks, in batches. |

A message is at most 64 MiB, which a full report of hundreds of tasks may take,
and the headers of a call at most 16 KiB: gRPC refuses a call past either before
the handler sees it (`TestAgentListenerCapsHeaders` in `internal/app`). An
encoded poll, its schemas included, is at most 256 KiB (`MaxPollBytes`), and an
upload at most 1 MiB (`MaxUploadLogsBytes`): past its cap the call is
`InvalidArgument` (`TestAgentCallsOverTheirLimitsAreInvalid`).

The store a poll or a report says the agent applied, `store_id`, is empty or a
store ID, 32 lowercase hex characters, the form podium issues and an agent
echoes. Any other is `InvalidArgument`, counted as an invalid call, before the
budget or the token is looked at, and stores nothing: a report keeps it in the
agent's row, which every heartbeat writes again
(`TestMalformedStoreIDsAreInvalid`). A follower refuses such a poll before it
sends a heartbeat (`TestFollowerRefusesAMalformedStoreIDBeforeItForwards`), and
forwards such a report, which the leader refuses
(`TestMalformedStoreIDsThroughFollowerAreInvalid` in `internal/app`).

**Poll.** The poll is validated first, then refused while the agent's poll
budget is empty (see "Budgets" below). The leader checks the token, enrolling a
new agent ID (see "Authentication" below), charges the budget, writes the
heartbeat (`agent.Service.Heartbeat`), records the agent's events and takes in
its schemas (`TestPollEnrollsAndReturnsDesired`). A follower sends the poll to
the leader for that (`interceptor.Forwarder.Call`), marked `x-podium-forwarded`,
and gives the agent the leader's error as it is; the leader answers a marked
poll at once, with the schemas it wants (`TestForwardedPollAnswersAtOnce`), and
a marked poll that reaches a node that does not lead goes no further. A follower
that knows no leader, or cannot reach it, answers `Unavailable` with a
`RetryInfo` of 2 s (`TestPollOnAFollowerWithoutALeaderIsUnavailable`), and so
does one whose leader has not answered the heartbeat by the poll's deadline
(`TestPollHeartbeatEndsWithTheWait`).

The replica then reads the agent's desired state (`desired.Service.Read`) and
answers with it once the store is not the one the agent applied (`store_id`), or
its revision is above the one the agent applied (`applied_revision`): a replica
that lags never sends a state older than the agent has
(`TestPollNeverSendsOlderRevision`, `TestPollAfterStoreChangeSendsAtOnce`). The
leader holds every revision it issued, so an applied revision of this store
above the one it holds for the agent is one it issued before it was restored
from a backup: the heartbeat moves the store's revision past it and gives the
agent the next one, in its transaction, and logs a WARN that names a restore, so
that the poll answers at once with the store's desired state
(`TestPollAfterARestoreSendsAtOnce`). A report does the same (see below). Until
then the poll waits for a change of the agent's revision (`changefeed.RevKey`,
`TestPollReturnsOnRevisionChange`), and reads again at least every 5 s
(`changefeed.Recheck`), 25 s in all (`PollWait`,
`TestPollWaitsAndTimesOutAt25s`); then it answers without a desired state. The
25 s count from the poll's entry, on the API's clock, so the heartbeat and a
follower's forward of it take from them (`TestPollWaitCountsFromItsEntry`), and
a caller's deadline that comes first ends the wait at it. A follower that does
not hold the agent's row yet waits for it as for a change; on the leader a row
that is gone, as an operator deleted it, answers `Unavailable`, and the next
poll registers the agent again. As the gRPC listener starts to shut down, every
poll that waits answers at once (`AgentAPI.Drain`,
`TestDrainAnswersWaitingPolls`).

The desired state is the manifests deployed to the agent, each labelled
`solti.io/managed-by=podium.<store ID>`, with each task's cancel epoch and
whether to delete the tasks another store labelled (the orphans), at the agent's
revision. Every change of it, a deploy, a target dropped, a spec deleted, a
cancel or a purge, takes the store's next revision in the transaction that makes
it, and so does an agent's new row: revisions never repeat in a store, an agent
deleted and enrolled again included. The store identity, 32 lowercase hex
characters, is created on the first leadership term (the `bootstrap` runner), or
at start in memory; a poll before it answers `Unavailable` with a `RetryInfo` of
2 s (`TestPollWithoutStoreMetaIsUnavailableWithRetryInfo`), and so does a read
that saw the agent's revision change five times in a row.

**Report.** The leader takes in the report (`report.Service.Apply`) in one
transaction: the revision the agent applied, of the store it names, and when
that is this store, the tasks it reports, its orphans when the report is full,
the status of the rollout of each task it names, and its finished runs, which go
to the archive of history (`TestReportUpdatesTasksRolloutsAndHistory`). A task
reported deleted goes, and a full report deletes the stored tasks and orphans it
does not list, and ends a purge it no longer needs
(`TestFullReportReplacesOrphansAndClearsPurge`). Once the agent applied the
rollout's revision, a rollout is `failed` with the agent's reason when the agent
refused the manifest or the task's `Reconciled` condition is false, and `synced`
once the agent's controller processed the task's generation; it is `pending`
otherwise and before, and a full report sets every rollout with a manifest,
whose task it may not list. A report of another store records only what the
agent applied (`TestReportFromAnotherStoreIsIgnored`). A report of this store
whose applied revision is above the one the store holds for the agent moves the
store's revision past it, as a poll does
(`TestApplyAfterARestoreAdvancesPastTheAppliedRevision` in
`internal/service/report`). A report of the store the agent applied last whose
applied revision is below the one podium holds is older than the agent's last,
as one a follower forwards again after a handover that lands after the agent's
next report: it is left out whole, and logged at INFO
(`TestApplyIgnoresAnOlderReportOfTheStore` in `internal/service/report`). Podium
keeps 1024 tasks of an agent at most, its orphans among them: a task beyond them
is left out, once what the report removes has made room, and a full report's
tasks come before its orphans (`TestApplyCapsTheTasksOfAnAgent`). A task's
error, a refused manifest and a condition's message are cut to 32 KiB, a
condition's type and reason to 1 KiB, a status keeps its first 16 conditions,
and a rollout's reason is cut to 4 KiB, each text on a UTF-8 boundary
(`TestApplyCapsTheStatusOfATask`): limits above what the SDK sends, but for the
counts, which it does not bound. The fields of a status or of a condition that
podium does not know are not stored, so they cannot carry a status past these
bounds in memory and raft modes, and the database mode, which stores protojson,
never kept them; their drop is not logged
(`TestApplyDropsUnknownFieldsOfStatuses`). An entry that cannot be stored, a
task without a name or with a name, a UID or a store ID over 1 KiB, or a run the
archive refuses, is left out. What is left out or cut is logged at WARN. The
rollout's status follows the report as the agent sent it. A report sent again
changes nothing more, so a follower may forward it again after a handover. Each
rollout that turned failed records a `sync_failed` issue.

**UploadLogs.** The leader keeps the records of the tasks it knows of the agent,
those of its rollouts and those it reported, and drops the rest. The bytes go
through the leader's ingest rate, `history.logs.ingest_rate` a second with a
burst of one second's worth: a batch over it is `ResourceExhausted`, with the
`RetryInfo` of when it fits (`TestUploadLogsOverIngestRateIsThrottled`). The
logs service stores the rest, within `history.logs.*`, and drops the records it
holds already, so a batch sent again stores nothing twice
(`TestUploadLogsStoresAndWakesTail`). The bytes are taken before the logs store
them, so the rate bounds what is stored, and given back when the store fails, so
a batch the agent sends again pays once
(`TestUploadWhoseAppendFailsGivesItsBytesBack`); a commit that failed and may
have landed gives them back too, and the batch sent again pays for it.
`podium_agent_log_bytes_total` counts the bytes taken in.

A report or a log upload of an agent without a row, as one deleted while it ran,
answers `Unavailable` with a `RetryInfo` of 2 s until its next poll registers it
again (`TestWritesOfAnUnregisteredAgentAreRetried`); without a token it is
`Unauthenticated` (`TestReportAndUploadNeedAnAuthenticatedAgent`).

### Validation and events

`model.NewAgentFrom` checks the fields of a poll before anything is enrolled or
charged. The capability fields have limits of their own: at most 64 runners,
each name at most 128 bytes; per runner at most 256 labels (key at most 317
bytes, value at most 1024 bytes) and at most 256 workloads (`api_version` at
most 317 bytes, `kind` at most 128 bytes, `schema_fingerprint` empty or 64
lowercase hex characters); across all runners at most 256 distinct schema
fingerprints. Data that breaks one is answered `InvalidArgument` naming the
field (such as `agent capabilities.runners[1].name exceeds 128 bytes`), with
nothing enrolled or stored (`TestNewAgentFromEnforcesCapabilityLimits` in
`domain/model`). Nothing in a refused poll changes until the agent does, so its
every poll is refused, and no byte limit that refuses is below the SDK's own:
there a label key is a qualified name, an optional DNS prefix of at most 253
bytes, a slash and a name of at most 63, and an `api_version` is a CRD group of
at most 253 bytes, a slash and a version of at most 63, so both are 317 bytes at
most; the contract fixes a fingerprint as 64 lowercase hex characters. The four
counts are below what the SDK lets an agent send, since it sets none. `os`,
`arch` and `platform` are not refused for their length: each is cut to 256 bytes
on a rune boundary (`TestNewAgentFromCutsPlatformFields`). The limits are not
applied to rows already stored.

The heartbeat reports what the poll changed in the stored row
(`agent.UpsertResult`), and the API sends the `agent_update` refresh pulse only
when the poll gave the UI pages something new: a **visible change**, that is, a
new agent or a different status, name, labels or capabilities, or a
**reconnect**, that is, a new agent, an agent that was not active, or one that
reports less uptime than its stored row (`model.Agent.ReconnectedSince`). A
heartbeat that moves only the time of the poll and the uptime sends none. The
hub coalesces the pulses it does send (`events.coalesce`). A connection of a new
agent, or of one that was not active, records `agent_connected`, which closes
the agent's open `agent_inactive` and `agent_disconnected` issues.

### Authentication

With agent auth required, the first poll of an unknown agent ID enrolls the
token it presents (trust on first use); every later call of that ID must present
the same token (`TestPollWrongTokenIsUnauthenticated`). With an enrollment
secret (`SOLTI_AGENT_AUTH_ENROLL_SECRET`, held by the agent service as
`agent.WithEnrollSecret`), the first poll enrolls only the token derived for
that ID at generation 0 (`agent.DeriveToken`, printed by `podium agent-token`),
as a derived credential, which stores no token: any other token is an
`ErrEnrollRefused`, an `ErrUnauthenticated` like a wrong one, so
`Unauthenticated`, nothing stored, one failure for the limiter, and a WARN with
the agent ID and the client IP, never the token. A known ID is checked against
its credential: a stored token, of an agent that enrolled without the secret or
that an older version enrolled, as it always was, secret or not (one a former
secret derived keeps working); a derived credential against the token the secret
derives for its generation. With the secret set, a stored token that it derives
at generation 0 becomes a derived credential in the transaction of the check,
and a derived credential of another secret that presents the token of the
current secret for its generation, as an agent re-provisioned under it does,
moves to the current secret (`TestReprovisionedAgentMovesToTheCurrentSecret` in
`internal/service/agent`). Any other call of a derived credential with no secret
set, or of another secret than the current one, is refused as an
`agent.DerivedCredentialError`, an `ErrUnauthenticated` too, with one failure
for the limiter and a WARN with the agent ID, the client IP and the error's
text. The text says the credential derives from another enrollment secret, or
from one while none is set, and names the ways back, never a token: the secret
it derives from set again; with a secret set, the token that
`podium agent-token --generation` prints under it; and a reset of the credential
(`POST /api/v1/agents/{id}/credential`), which issues a stored token while none
is set and a derived one under the current secret otherwise
(`TestDerivedCredentialNeedsItsSecret` in `internal/service/agent`). Without a
secret, only the network keeps other hosts from enrolling new IDs (see
`internal/config`, "Agent authentication" and "Enrollment secret").

A token over 1024 bytes (`model.AgentTokenMaxBytes`) is refused first, with
`InvalidArgument`, and counts as no failure; `VerifyOrEnrollToken` never enrolls
one either, while stored credentials load whatever their length. Then each call
reserves an attempt on the pair (client IP, agent ID) before its token check
(`verifyAgentToken`), so checks in flight count like failures; a missing or
wrong token turns the attempt into a failure, any other outcome releases it. A
missing token is also logged at WARN with the agent ID and the ways out; with an
enrollment secret they name `podium agent-token`, not
`agent_auth.require=false`. Only attempts the limiter admits log, so each WARN,
the one of a derived credential podium cannot use included, comes at most
`auth.rate_attempts` times per `auth.rate_window` for a pair.
`auth.rate_attempts` failures block that pair for `auth.rate_window`, with
`ResourceExhausted`; the other agents of its IP keep working
(`TestPollBlocksOnlyTheFailingAgent`). There is no per-IP limit, so agents
behind one egress IP (NAT, Kubernetes) never block each other. The client IP is
the peer's, and in raft mode and in the database mode, from a member that
forwarded the call, or a peer of `trusted_proxies`, the right-most entry of its
`x-forwarded-for` metadata that the resolver does not trust (`grpcClientIP`); a
follower forwards the agent's calls to the leader with the agent's address in
it.

A call whose token check or write fails on the store is answered with the
error's gRPC code, and logged at ERROR, but for a leadership error
(`cluster.IsLeadershipError`): a leader that lost its leadership while it served
the call, or a deposed leader whose check of the leadership failed. That is a
routing condition, as for the API's writes: it is answered `Unavailable` with a
`RetryInfo` of 2 s, the `x-leader` hint when the leader is known, and the mark
that makes `UnaryLogger` log the call at WARN, once (`interceptor.HintLeader`).
A store that cannot serve yet (`storage.ErrUnavailable`), as one without its
store identity, answers `Unavailable` with a `RetryInfo` of 2 s too. So does
each answer that has the agent call again: a row that is gone, a replica that
does not hold the agent yet, an agent not registered, logs not resumed in this
leadership term. `UnaryLogger` logs every `Unavailable` that carries a
`RetryInfo` at WARN, not ERROR: elections and deletes bring them about.

### Budgets

Each agent ID has a budget per call, in memory: 10 polls, refilled one a second;
20 reports, refilled one per 500 ms; 40 log uploads, refilled one per 250 ms.
The numbers are constants, with no configuration keys. A budget is used twice
for each call that passed the payload checks. The call first looks at it before
the token check, without taking from it: a call that finds it empty is refused
at once, whatever token it carries, so a flood of calls for a throttled agent
opens no transaction and makes no failure for the failure limiter. The call
takes from it after the token check, before anything is written, so a call with
a wrong token, no token or an invalid payload takes nothing from the budget of
the agent whose ID it carries. The look can race a concurrent call, so a call
that found the budget open may be refused when it takes, with nothing written. A
call over its budget is answered `ResourceExhausted` with a `RetryInfo` of the
refill (`status.Throttled`, `TestAgentCallsOverTheirBudgetAreThrottled`), and
writes nothing. With `agent_auth.require=false` the budgets still apply.

Refusing before the token check shows the throttling state of an agent ID to a
caller that has not authenticated: a wrong token for an agent whose budget is
empty gets `ResourceExhausted`, and one for an agent with calls left gets
`Unauthenticated` and takes nothing from the budget. Nobody can drain a budget
that way, since only a call that passed the token check takes from it. The WARN
of the next paragraph can be caused by such a caller too: it names the agent ID,
not who sent the call.

The refusal logs one WARN with the agent ID, the first time for an ID and then
at most once a minute for it; the log never holds a token. The access logger
records each refused call at DEBUG, instead of the ERROR of a failed gRPC call:
`UnaryLogger` takes a `RetryInfo` for a throttle, whichever node wrote it, so a
follower that forwards a write logs the leader's refusal at DEBUG too
(`TestUnaryLoggerLogsAThrottleAtDebug`). That is the level of the lines, not
their number: `log.level` defaults to `info`, which drops those lines. The other
refusals keep their levels: a wrong token, and the `ResourceExhausted` of the
failure limiter.

The budgets live on the node that serves the call: the polls on every node, and
on the leader for the heartbeat a follower forwards as well, the reports and the
log uploads on the leader, where a follower forwards them. A new leader counts
from its own after a failover, and a restart clears them. A budget that was not
used for 10 minutes is dropped, and a look at a budget is no use of it.

## UI pages

| Path | Handler | Auth | Permission |
| -- | -- | -- | -- |
| `/login` | `UI.Login` | — | — |
| `/logout` (POST) | `UI.Logout` | opt. | — |
| `/` | `UI.Main` | yes | — |
| `/users` | `UI.Users` | yes | — |
| `/users/info/{id}` | `UI.UserDetail` | yes | `UsersGet` |
| `/agents` | `UI.Agents` | yes | — |
| `/agents/info/{id}` | `UI.AgentDetail` | yes | `AgentsGet` |
| `/history` | `UI.History` | yes | `AgentsGet` |
| `/specs` | `UI.Specs` | yes | `SpecsGet` |
| `/specs/new` | `UI.SpecNew` | yes | `SpecsAdd` |
| `/specs/edit/{id}` | `UI.SpecEdit` | yes | `SpecsEdit` |
| `/specs/info/{id}` | `UI.SpecDetail` | yes | `SpecsGet` |

`/logout` answers only POST (GET is 405). It authenticates like the other pages
but also admits a caller without valid credentials. It revokes the caller's own
session, never the one the `session_id` cookie names, clears the auth cookies
and redirects to `/login` (303); without valid credentials it only clears the
cookies. When the credentials cannot be checked (a storage failure in the access
check or the refresh) or the revoke fails, it answers 503 and leaves the cookies
untouched, so nobody is told they logged out while their session lives on;
either failure is logged at ERROR.

## Response pattern

The API and UI handlers detect render mode via `httpctx.ModeFromRequest(r)`:

- **JSON** — returns `responder.View.Data` as JSON
- **HTML** — renders `responder.View.Component` (templ)

HTMX updates are coordinated via headers: `htmx.Trigger(w, event)` sets
`HX-Trigger` and `htmx.Redirect(w, url)` sets `HX-Redirect`
(`internal/uikit/htmx`).
