# podium

podium is the control plane of solti. Agents built with the
[solti SDK](https://github.com/soltiHQ/sdk) call it: they register, poll for the
tasks deployed to them, and report what they run; podium never connects to an
agent. Operators use its web UI and REST API to write task specs, deploy them to
the agents they target, and follow the tasks, their runs and their logs. A
podium node keeps its state in memory, on its own, runs as a node of a
[hashicorp/raft](https://github.com/hashicorp/raft) cluster, which keeps a log
on disk, or runs as one of several replicas that share a Postgres database.

This is the operator's guide: install, configure, run, observe, back up,
upgrade, secure, develop and release. Each section is short and links to the
package README that holds the full rules.

## How it works

```text
browsers, API clients  --->  :8080   web UI and REST API  \
agents (gRPC)          --->  :50051  AgentService          >--  podium
probes, Prometheus     --->  :8081   ops                   /       |
                                                                   |
                                    state: memory, a raft cluster, or a database
```

podium opens no connection to an agent: every call comes from the agent, so an
agent needs no listening port and may sit behind NAT.

- **The agent service.** Each agent calls `solti.agent.v1.AgentService` on the
  gRPC listener, with its token: `Poll` is its heartbeat, which carries its
  runners with their labels and the workload types they accept (each with a
  schema fingerprint), and the long-poll of its desired state, which answers at
  once when the state changed and otherwise within 25 s; `Report` carries what
  the agent observed of its tasks and their finished runs; `UploadLogs` the
  output of its tasks. The first poll of an agent ID enrolls it. See
  [Agent service](internal/handler/README.md#agent-service).
- **Agent authentication.** With `agent_auth.require`, the default, every later
  call of an enrolled agent must present its token. Closing the enrollment of
  new agent IDs is up to you: see [Provision agents](#provision-agents).
- **Workload types.** podium owns the envelope of a spec: identity, slot,
  targets, restart, interval, timeout, backoff, rollout, history and logs. The
  body belongs to the agent. Each runner declares the workload types it accepts,
  a group/version and a kind such as `gitlab.solti.io/v1` / `GroupPolicy`, with
  a JSON Schema per type, which podium asks for by fingerprint and validates a
  spec's body against. podium has no built-in task kinds: what an agent runs is
  whatever it declares. See
  [Workload types](internal/handler/README.md#workload-types-and-schemas).
- **Specs, rollouts and desired state.** A task spec targets agents by ID and by
  label. Deploying it writes a rollout with the deployed manifest for each agent
  it targets, and deletes the rollout of each agent it no longer targets. An
  agent's desired state is the manifests deployed to it, labelled with the
  store's identity, at a revision that every change of it raises: its next poll
  takes it, and its reports set each rollout `synced`, `pending` or `failed`.
  Editing a spec or an agent's labels reaches no agent until the next deploy.
- **Lifecycle.** An agent that stops polling turns inactive, then disconnected,
  and is deleted after 24 hours of silence at the earliest; at its next poll it
  comes back, without the labels operators had set on it. See
  [Lifecycle runner](internal/server/README.md#lifecycle-runner).
- **History and logs.** The leader archives the runs that agents report as
  finished, bounded by default to 7 days, 10000 records and 32 MiB of record
  payload, and keeps the logs they upload, bounded by default to 1 MiB a run, 64
  MiB in all and 7 days.
- **Users.** People log in to the web UI with a password; roles and permissions
  decide what each of them may read and change. The first start creates the
  administrator `admin`.

`cluster.backend` picks one of three configurations:

| `cluster.backend` | State | Leader | Writes | Reads |
| -- | -- | -- | -- | -- |
| `memory` (default), one node | in memory, lost when the process stops | the node | the node | the node |
| `raft`, 3 or more nodes | in memory on every node, replicated by raft; the raft log and snapshots on disk, in `cluster.raft.data_dir` | elected by raft | forwarded to the leader | each node's own copy, which can lag |
| `database`, 1 or more replicas | in a Postgres database that the replicas share and hold none of | elected through a lease row in the database | forwarded to the leader, which writes | the database: the primary, and the read endpoint for the GET listings of the UI and the API |

podium writes nothing of its own state to a file: raft keeps its log and
snapshots in `cluster.raft.data_dir`. Behaviour is the same on the three,
outages and failovers aside. See [Raft cluster](#raft-cluster) and
[Database cluster](#database-cluster).

What runs where, in `raft` and `database`:

- **On the leader only:** the lifecycle runner, the pruning of the history and
  the logs, the agent credential sweep and the seeding of the store identity,
  the upgrade of an earlier version's state and the seeding of the first
  administrator, at the start of each term; and every write: users, specs,
  deploys, the agents' heartbeats, reports and log uploads. A replica that
  receives a write forwards it to the leader, or answers 503 while it knows no
  leader.
- **On any replica:** the reads of the UI and the REST API, the agents' polls,
  which wait on the replica once the leader wrote their heartbeat, the event and
  log streams of the clients connected to it, and `/livez`, `/readyz`,
  `/leaderz`, `/version` and `/metrics`.

## Install

Releases and images are published by the release workflow when a tag is pushed,
and it has not run yet: nothing is published before the first pushed tag, as the
note in [Release](#release) says. Until then, build a binary with
`task ci/golang/build GOOS=linux GOARCH=<arch>` (see [Develop](#develop)):
without `GOOS` and `GOARCH` it builds linux/amd64, so arm64 needs
`task ci/golang/build GOOS=linux GOARCH=arm64`. Then build an image from
`bin/podium-linux-<arch>` with
`docker build --platform linux/<arch> -t podium:local .`.

### Release binary

Each GitHub release carries `podium-linux-amd64`, `podium-linux-arm64`,
`podium-darwin-arm64` and `sha256sums.txt`. Check the binary against the
checksums, then make it executable: the release binaries are not executable as
downloaded.

```sh
VERSION=vX.Y.Z              # the release to install
ASSET=podium-linux-amd64    # or podium-linux-arm64, podium-darwin-arm64
BASE=https://github.com/soltiHQ/podium/releases/download/$VERSION
curl -fLO "$BASE/$ASSET"
curl -fLO "$BASE/sha256sums.txt"
grep " $ASSET\$" sha256sums.txt | sha256sum -c -    # on macOS: shasum -a 256 -c
chmod +x "$ASSET"
sudo mv "$ASSET" /usr/local/bin/podium
podium version
```

The binary embeds the web UI. Unless configured otherwise it runs on the
`memory` backend, which keeps its state in memory and loses it at exit; a
service that must keep its state runs a raft node, with an absolute
`cluster.raft.data_dir` (see [Data directory](#data-directory)), or replicas on
a database (see [Database cluster](#database-cluster)).

### Container image

`ghcr.io/soltihq/podium:vX.Y.Z` is built for linux/amd64 and linux/arm64, and
each release without a pre-release suffix also moves
`ghcr.io/soltihq/podium:latest` to its image. The image is distroless, without a
shell. It runs `/podium` as uid 65532, sets `SOLTI_OPS_ADDR=:8081`, and exposes
8080, 8081 and 50051. It declares no volume: on the default `memory` backend the
state is lost with the container. A raft node's `cluster.raft.data_dir` is a
directory it mounts, such as the image's `/var/lib/podium`.

```sh
umask 077
printf 'SOLTI_AUTH_JWT_SECRET=%s\n' "$(openssl rand -hex 32)" > podium.env
printf 'SOLTI_AGENT_AUTH_ENROLL_SECRET=%s\n' "$(openssl rand -hex 32)" >> podium.env

docker run -d --name podium --env-file podium.env --stop-timeout 60 \
  -p 8080:8080 -p 50051:50051 -p 127.0.0.1:8081:8081 \
  ghcr.io/soltihq/podium:vX.Y.Z
```

Keep `podium.env`: a changed enrollment secret locks out every agent enrolled
under the old one, and a changed JWT secret ends every access token and device
cookie signed with the old one. `--stop-timeout 60` gives podium 60 seconds from
SIGTERM to SIGKILL: a graceful stop takes up to `server.shutdown_delay` (0s by
default), plus `server.shutdown_timeout` (15s), plus the 30 seconds in which the
event hub, the forwards to the leader and the raft node close (see
[Stop](#stop)): 45 seconds with the defaults and 50 with a delay of 5s, where
Docker's default of 10 seconds, and compose's, would kill it in the middle of
the shutdown. Raise it with the delay or the timeout; in compose it is
`stop_grace_period`. The ops port is published on the host's loopback only, as
its routes need no credentials: `docker run -P`, or a compose `ports:` entry
such as `8081:8081`, publishes it on every interface of the host, and with it
the unauthenticated ops listener. The image's `/var/lib/podium` belongs to uid
65532 with mode 0700, and a new named volume such as `podium-data` mounted there
starts as a copy of it, which a raft node can use as its
`cluster.raft.data_dir`. A bind mount must be a directory that uid 65532 owns,
with mode 0700. Every setting can go in the container's environment; a
configuration file passed with `--config` must be readable by uid 65532.

In the image, `SOLTI_OPS_ADDR` (`:8081`) comes from the image's environment, and
the environment wins over a file: the `ops.addr` of a configuration file has no
effect there. Set the variable to change it: `-e SOLTI_OPS_ADDR=127.0.0.1:8081`,
or `-e SOLTI_OPS_ADDR=` (empty) to turn the ops listener off. Under host
networking (`--network host`, or Kubernetes `hostNetwork`), `:8081` binds every
interface of the host. podium logs one INFO line for each setting of the file
that a variable overrides, with the setting's key and the variable.

### Data directory

On the `memory` backend podium writes nothing of its own state to a file. A raft
node keeps its log, its stable store and its snapshots in
`cluster.raft.data_dir`, which it needs: it makes a missing directory with mode
0700, and refuses to start on one that its group or others may access, or that
is a symlink: volume settings that add group permissions keep podium from
starting. Create the directory before the first start, mode 0700 and owned by
the user that runs podium: podium makes a missing directory only where its user
may create one. The files in it are 0600: the raft log and stable store,
`raft-log.bolt` and `raft-stable.bolt`, next to a `snapshots` directory, 0700. A
generated administrator password stays in `bootstrap-admin-password`, also 0600,
until you delete it. Keep the directory across restarts and give each node its
own. See [Raft data directory](internal/config/README.md#raft-data-directory).

## Configure

podium reads its settings from its defaults, then a YAML file, then the
environment, which wins: each setting of the file that a variable overrides is
logged once at INFO, with its key and the variable, never a value. The file is
`--config PATH`, or `CONFIG_PATH` when that is empty; without either, podium
runs on its defaults and the environment. The variable of a setting is `SOLTI_`
and its YAML path in upper case, joined by `_`: `http.addr` is
`SOLTI_HTTP_ADDR`, `cluster.raft.tls.ca_file` is
`SOLTI_CLUSTER_RAFT_TLS_CA_FILE`. Apart from these and `CONFIG_PATH`, the
configuration reads no variable: a container's `HOSTNAME`, `PORT` or `DATA_DIR`
changes nothing.

Loading is strict. A YAML key that is not a setting stops podium at start,
before any listener or store opens, with the file, the line and the keys known
there. So do a setting written without a value (`addr:`), which would otherwise
keep its default, and a second YAML document, whose settings podium would not
read. So does a mistyped variable under a section's prefix, such as
`SOLTI_HTTP_ADRR`, with the closest setting's variable when one is close. A
`SOLTI_` variable outside every section's prefix, such as the SDK examples'
`SOLTI_PODIUM`, is logged at WARN and ignored.
[Every setting](internal/config/README.md#every-setting) lists each setting with
its variable and its default.

### Required environment

| Variable | Needed | What it is |
| -- | -- | -- |
| `SOLTI_AUTH_JWT_SECRET` | always | `auth.jwt_secret`: podium refuses to start without one of 32 bytes or more. It signs the access tokens and the device cookies. |
| `SOLTI_AGENT_AUTH_ENROLL_SECRET` | to close agent enrollment | 32 bytes or more, read from the environment only. Without it, any host that reaches the agents' gRPC listener can enroll a new agent ID, and podium logs a WARN at start: see [Provision agents](#provision-agents). Set while `agent_auth.require` is `false`, where it would close nothing, it fails loading. |
| `SOLTI_BOOTSTRAP_ADMIN_PASSWORD` | optional, first start; required on the database backend with an empty database | The first administrator's password, read from the environment only, 12 characters to 72 bytes; ignored once users exist. |
| `SOLTI_CLUSTER_DATABASE_URL` | database backend | The primary's URL, with its credentials: a secret. `SOLTI_CLUSTER_DATABASE_REPLICA_URL` is the optional read endpoint. |

Generate the two secrets with `openssl rand -hex 32` and keep them: every node
of a raft cluster or of a database cluster needs the same two values.

### A minimal configuration

```yaml
# podium.yaml
cluster:
  backend: memory                # the default: one node, its state in memory
ops:
  addr: 127.0.0.1:8081           # the default; "" turns the ops listener off
log:
  level: info                    # debug, info, warn or error
  format: json                   # or text
```

```sh
set -a; . ./podium.env; set +a   # SOLTI_AUTH_JWT_SECRET and SOLTI_AGENT_AUTH_ENROLL_SECRET
podium --config podium.yaml
```

### Settings to look at

| Setting | Default | Notes |
| -- | -- | -- |
| `cluster.backend` | `memory` | `raft` for a cluster: see [Raft cluster](#raft-cluster); `database` for replicas on Postgres: see [Database cluster](#database-cluster). |
| `cluster.database.url`, `cluster.database.advertise_addr` | none | The database backend's primary, from `SOLTI_CLUSTER_DATABASE_URL`, and how the other replicas reach this one: see [Database cluster](#database-cluster). |
| `cluster.raft.data_dir` | none | A raft node's log and snapshots: see [Data directory](#data-directory). |
| `tls.server.cert_file`, `tls.server.key_file` | empty | TLS on 8080 and 50051: see [TLS](#tls). |
| `history.logs.max_bytes`, `history.logs.ingest_rate` | 64 MiB, 1 MiB/s | The task logs podium keeps, and how fast the leader takes them in; a raft node's disk depends on both: see [Observed run history](internal/config/README.md#observed-run-history). |
| `trusted_proxies` | empty | The reverse proxies whose `X-Forwarded-For` and `X-Forwarded-Proto` podium believes. |
| `auth.cookie_secure` | `auto` | `always` when the proxy that terminates TLS cannot be listed in `trusted_proxies`. |
| `auth.rotate_refresh` | `false` | In raft and database modes only behind leader-sticky routing: see [Raft cluster](#raft-cluster) and [Database cluster](#database-cluster). |
| `server.shutdown_delay` | `0s` | `5s` behind a load balancer or in Kubernetes: see [Stop](#stop). |
| `server.shutdown_timeout` | `15s` | How long requests in flight get to finish at shutdown. |
| `log.level`, `log.format` | `info`, `json` | See [Logs](#logs). |

### Command line

```text
podium [--config PATH]                                       runs the server
podium agent-token [--generation N] [--] <agent-id>          prints an agent's token, derived from SOLTI_AGENT_AUTH_ENROLL_SECRET
podium migrate [--config PATH]                               migrates the schema of the database backend's database, and exits
podium drop-schema --yes [--config PATH] [--wait DURATION]   drops that schema, and all the state in it, once no replica runs, and exits
podium schema version                                        prints the version of that schema this podium runs on
podium schema export --dir DIR                               writes podium's SQL migrations into DIR, for a tool of your own
podium version                                               prints the version, as podium --version does
```

The command line is parsed before anything starts: an unknown flag or subcommand
prints the usage to stderr and exits 2. A configuration that fails to load exits
1\. See [Command line](internal/config/README.md#command-line).

## Ports

| Port | Setting | Default | Serves |
| -- | -- | -- | -- |
| 8080 | `http.addr` | `:8080` | The web UI and the REST API. |
| 8081 | `ops.addr` | `127.0.0.1:8081`, in the image `:8081` | Probes, `/version` and `/metrics`: plain HTTP, without authentication. In the image `SOLTI_OPS_ADDR=:8081` overrides a file's `ops.addr`: see [Container image](#container-image). |
| 50051 | `grpc.addr` | `:50051` | The agent service, `solti.agent.v1.AgentService`, which agents call, and `grpc.health.v1.Health`. |
| raft | `cluster.raft.bind_addr` | none: required in raft mode, 7000 in the examples | The raft transport between the nodes: mutual TLS 1.3, or plain TCP with `cluster.raft.allow_insecure_transport`. |
| database | `cluster.database.url` | none: required in database mode | An outbound connection to Postgres (5432 usually); no port of podium's own. |

`tls.server` puts TLS on 8080 and 50051; the ops listener always speaks plain
HTTP. Every node of a raft cluster, and every replica of a database cluster,
serves `http.addr` and `grpc.addr` on the same ports as the others, as a
follower forwards a write to the leader's host at its own port of the listener
the write came in on. podium listens for agents and dials none: no port of an
agent needs to be reachable from podium.

## Run

### First start

On the first start, while there is no user, podium creates the administrator
`admin`. Its password is `SOLTI_BOOTSTRAP_ADMIN_PASSWORD` when that is set,
which podium writes to no file and no log. Otherwise podium generates one; log
in on port 8080 with it and change it.

On the database backend podium generates none: a database with no administrator
needs `SOLTI_BOOTSTRAP_ADMIN_PASSWORD`, and a replica started without it stops
with an error that names the variable. On the `memory` backend, which has no
data directory, the generated password is in one log line, at WARN, and nowhere
else. From the container above:

```sh
docker logs podium 2>&1 | grep "admin password generated"
```

The state is lost at exit, the administrator with it: each start of a memory
node seeds the administrator again, and a password changed in the UI lasts until
the process exits. Keep `SOLTI_BOOTSTRAP_ADMIN_PASSWORD` set for one password
across restarts.

A raft node writes the generated password to `bootstrap-admin-password`, mode
0600, in its `cluster.raft.data_dir`, and logs the file's path, never the
password. The file is on the node whose leadership term seeded the
administrator, the one that logged `admin password generated`; delete it once
you changed the password. Remove `SOLTI_BOOTSTRAP_ADMIN_PASSWORD` once users
exist: podium ignores it then, and a raft node warns about it at each of its
leadership terms. See
[First administrator](internal/config/README.md#first-administrator) and
[First-start bootstrap](internal/bootstrap/README.md).

### Stop

The first SIGTERM or SIGINT starts a graceful shutdown:

1. `/readyz` turns to 503 `shutting down`, and the gRPC health service to
   `NOT_SERVING`, at once; every listener still serves.
1. podium waits `server.shutdown_delay`, 0s by default: the time a load balancer
   needs to see the 503. Behind a load balancer or in Kubernetes, set `5s`.
1. The listeners stop accepting. The requests in flight finish within
   `server.shutdown_timeout`, 15s by default, and a request still running then
   is cut; the event and log streams end, and the agents' polls that wait answer
   at once, so the agents poll a replica that still serves.
1. The event hub, the forwards to the leader and the raft node, or the database
   backend's connections, close, within 30 seconds, which is not configurable.

A termination grace period must cover the delay, the timeout and those 30
seconds. A second signal during the shutdown ends the process at once, with
status 1. podium exits 0 after a clean shutdown, and 1 when a listener stops on
its own, one that cannot bind its port for instance. See
[Shutdown](internal/config/README.md#shutdown).

## Provision agents

Point each agent at the gRPC listener, `grpc.addr` (`:50051`), with the SDK's
`solti-control` client, 0.0.10 or later, and its token. With
`SOLTI_AGENT_AUTH_ENROLL_SECRET` set, the first poll of an agent ID enrolls it
only with the token podium derives from the secret for that ID; any other token
is refused with `Unauthenticated`. Derive the token on a host that has the
secret, and give it to the agent, which must run with the same ID, 1 to 128
bytes of `[A-Za-z0-9._-]`:

```sh
export SOLTI_AGENT_AUTH_ENROLL_SECRET=...   # the value podium runs with
podium agent-token agent-1                   # prints the token and a newline
```

With the image:
`docker run --rm --env-file podium.env ghcr.io/soltihq/podium:vX.Y.Z agent-token agent-1`.
The agent passes the token to the SDK, with `with_token(Token::new(token)?)` or
`Token::from_env(...)`, and the SDK sends it only over TLS unless the agent
allows otherwise with `allow_insecure_token_transport()`. Agents never see the
secret: a leaked token lets nobody enroll another ID. See
[Enrollment secret](internal/config/README.md#enrollment-secret).

- **Without an enrollment secret**, enrollment is trust on first use: the first
  poll of an unknown agent ID enrolls the token it presents, and podium logs a
  WARN at start that says so. Close enrollment with the secret, or keep the
  agents' gRPC listener reachable from agent networks only. See
  [Agent authentication](internal/config/README.md#agent-authentication).
- **`agent_auth.require: false`** checks no agent token, and podium logs a WARN
  at start. Configuration loading refuses it while
  `SOLTI_AGENT_AUTH_ENROLL_SECRET` is set, as in the `podium.env` above: unset
  the secret first.
- **A leaked or lost token**: reset the agent's credential with
  `POST /api/v1/agents/{id}/credential`, which needs `agents:reset`, or "Reset
  credential" on the agent's page. The answer holds the new token to give the
  agent, the only place it appears, and the old token stops working at once. See
  [Resetting a credential](internal/config/README.md#resetting-a-credential).
- **A changed or removed enrollment secret** locks out every agent enrolled
  under the old one:
  [Enrollment secret](internal/config/README.md#enrollment-secret) gives the
  ways back, re-provisioning each agent or resetting its credential among them.
- **Deleting an agent** (`DELETE /api/v1/agents/{id}`) keeps its credential, so
  an agent that still runs registers again at its next poll, with nothing
  deployed, and removes the tasks podium deployed to it; tasks of another podium
  store stay, as orphans. To keep it out, and keep its tasks running on a
  decommissioned agent, reset its credential first: its polls then fail
  authentication, and it receives no desired state.
- **Agent budgets.** Each agent ID may poll 10 times in a burst and then once a
  second, report 20 times and then once per 500 ms, and upload logs 40 times and
  then once per 250 ms; beyond that the call is answered `ResourceExhausted`
  with a `RetryInfo`, which the SDK waits out. See
  [Agent budgets](internal/config/README.md#agent-budgets).

## TLS

Both halves are opt-in:

- `tls.server` (`cert_file`, `key_file`) is podium's certificate on 8080 and
  50051\. Neither listener asks for a client certificate: browsers log in, and
  agents authenticate with their token. The SDK sends an agent's token only over
  TLS unless the agent allows otherwise.
- `tls.forward` is how a follower checks the leader it forwards a write to:
  `ca_file`, the CA of the nodes' server certificates, in place of the system
  roots, and `server_name`, a name every node's certificate carries, in place of
  the leader's advertise host.

```yaml
tls:
  server:
    cert_file: /etc/solti/tls/server.crt
    key_file:  /etc/solti/tls/server.key
  forward:                                         # optional: a follower's check of the leader
    ca_file:     /etc/solti/tls/nodes-ca.crt       # the CA of the nodes' server certificates
    server_name: podium.podium.svc                 # a name every node's server certificate carries
```

In a raft cluster, or the database mode, a follower forwards writes, and the
agents' reports, log uploads and polls' heartbeats, to the leader, over TLS once
`tls.server` is set. It checks the leader's certificate against
`tls.forward.ca_file`, or the system roots without one, for
`tls.forward.server_name`, or without one for the leader's advertise host as
written, and presents no client certificate. Replicas whose addresses change,
such as a Deployment's pods, share one certificate for one name, their Service's
say, and set it as `tls.forward.server_name`. A leader whose certificate does
not verify gets no write, and the follower answers 502 over HTTP and
`leader unreachable` over gRPC, and logs why. A forward that fails to connect,
as at a handover, and a write that reaches a follower while it knows no leader,
wait up to 3 s for the next leader and go there.

podium reads its certificate files at start only, so a renewed certificate takes
effect at the next start. Behind a reverse proxy that terminates TLS, list the
proxy in `trusted_proxies`, so that podium sees the client's IP and that it used
HTTPS; set `auth.cookie_secure: always` if the proxy cannot be listed. A proxy
in front of the web UI keeps its read timeout above 15 seconds: a quiet event
stream sends a keepalive only after 15 seconds. A raft cluster also needs
`tls.server` on every node, and `cluster.raft.tls` with a CA of its own: see
[Raft cluster](#raft-cluster). See [TLS](internal/config/README.md#tls) and
[Client IPs and trusted proxies](internal/config/README.md#client-ips-and-trusted-proxies).

## Back up and restore

### Memory

A node on the `memory` backend has nothing to back up: its state is lost when
the process stops, and a new start begins with an empty one, the first
administrator included.

### Raft

Each node keeps the whole state in its own `cluster.raft.data_dir`: the raft log
and the stable store, which are bbolt files, and the snapshots. Copy a node's
`data_dir` only while that node is stopped: a live bbolt file is never copied.
Copies of the nodes taken at different times are not one consistent point to
roll back to. Rolling back an upgrade needs a copy of every node's `data_dir`
taken before the upgrade
([Rolling upgrade](internal/raft/README.md#rolling-upgrade)), and no procedure
to restore a cluster from such copies is documented. A node whose `data_dir` was
lost or wiped rejoins as a new node: remove it from the cluster, start it with
an empty `data_dir` and `cluster.raft.join: true`, and add it again, as
[Adding and removing members](internal/raft/README.md#adding-and-removing-members)
says.

No test in this repository restores a copied data directory: try your backups on
a disposable deployment.

### Database

The state is the database's: back it up with Postgres's own tools, a base backup
or a dump, and test the restore. podium neither runs nor backs it up, and
`podium migrate` is no backup, and `podium drop-schema` drops the whole state
for good. A restore returns the whole state to its time: the sessions, the
rollouts and the credentials too. Take a backup before every upgrade, as the
schema has no downgrade (see [Database cluster](#database-cluster)).

### What a backup holds

- **All of podium's state, unencrypted** (a raft node's `data_dir`, or the
  database's tables), including the users with their password hashes (bcrypt),
  the roles, the sessions (refresh tokens as SHA3-256 hashes, session IDs as
  they are), the agents and their credentials, the task specs as they were
  written, with whatever an operator put in a task's command or config,
  credentials included, the rollouts with their deployed manifests, the tasks
  the agents reported, the run history, which holds no command or environment,
  the task logs, the output the agents uploaded, with whatever a task printed,
  the store's identity, and `bootstrap-admin-password` while it exists.
- **Agent credentials.** An agent enrolled under the enrollment secret has a
  derived credential: a generation and an ID of the secret, and no token. An
  agent that enrolled without the secret, or that a version before derived
  credentials enrolled, has a stored credential: its token, raw.
- **Tokens from before derived credentials.** Upgrading to the version with
  derived credentials leaves the raw tokens already written in the snapshot and
  log entries until the store compacts them, and in the file's freed pages until
  bbolt writes over them. Take a fresh backup once the store has compacted past
  the upgrade, and drop the older ones.
- **Old credentials come back with an old backup.** Restoring a backup taken
  before a credential reset brings back the credential it held, and its token
  works again, until the agent's credential is reset once more.
- **Not the secrets.** `SOLTI_AUTH_JWT_SECRET` and
  `SOLTI_AGENT_AUTH_ENROLL_SECRET` are in your configuration, not in the data
  directory. Back them up too, apart from the data: a derived credential is of
  no use without the secret it derives from.

See [A compromised node](internal/raft/README.md#a-compromised-node), which
lists everything podium keeps on a node, and
[Enrollment secret](internal/config/README.md#enrollment-secret).

### After a restore

A restore brings back the agents' revisions of its time, not the agents: an
agent that applied a later desired state of the same store keeps its tasks and
polls with that later revision, which the restored store no longer holds. Its
next poll or report tells the leader, which moves the store's revision past it,
gives the agent the next one, and logs a WARN that says the store was restored
from a backup. The agent then receives the restored desired state at once and
applies it: the tasks deployed since the backup leave it, and those removed
since come back. Deploy again what changed since the backup, and check the
agents' pages. An agent that applied a revision above 2^53 moves nothing: no
store issues that many.

## Upgrade

podium has no downgrade. A binary refuses a snapshot or a log entry of a codec
version it does not know (`unsupported version`, `unsupported command version`),
and a log entry with an operation or a field it does not know, so once a newer
version has written to a data directory, an older one may refuse to start on it.
The version that brought derived agent credentials writes version 4 of the
snapshot and command codecs, and the version that brought agent pull writes
version 5, reading 3, 4 and 5; every earlier version refuses a version it does
not know from the first write after the upgrade. The way back is the copy taken
before the upgrade, without what was written since.

- **Memory.** Replace the binary or the image tag and start: the state of the
  old process is lost, and there is nothing to migrate or to go back to.
- **Database.** Back the database up, then roll the replicas one at a time. A
  release's migrations only add, so the version before keeps working while the
  rollout runs, and a replica refuses a schema newer than its own, which a
  rollback past a migration meets, naming both versions: there is no downgrade
  but the backup. See [Database cluster](#database-cluster).
- **Raft.** Read [Rolling upgrade](internal/raft/README.md#rolling-upgrade)
  first. Upgrade one node at a time, and the next only once the last one follows
  the leader again (`GET /api/v1/cluster`), unless the new version writes a
  format the earlier one cannot read: then stop every node, upgrade them all and
  start them again, in one full stop and start, during which the cluster takes
  no write. An upgrade from an earlier version also has prerequisites:
  [Upgrading a raft node](internal/config/README.md#upgrading-a-raft-node).
- **Workload types.** The version that brought them has no spec in the earlier
  shape to migrate: a spec carries `workload` in place of the former built-in
  task kind, and deployments were empty. Raft adds log operation 29 (the
  workload schema upsert) and snapshot field 12: a replica of an earlier version
  fails operation 29 and drops field 12, so upgrade every replica before agents
  on the reworked SDK send schemas. A replica of an earlier version also drops
  the spec's fields 18 to 21, its workload: a spec written or edited on one, in
  raft or database mode, or replayed there from the raft log, loses its
  workload, so write no specs until every replica runs this version. The
  database mode adds migration `0002` (table `podium_workload_schemas`), which
  only adds a table.
- **New permissions.** A version that adds permissions gives them to the
  built-in Admin role, which bootstrap reconciles at each memory start and at
  each raft leadership term. A user who holds every permission directly, not
  through the Admin role, does not gain them, and needs them to keep counting as
  an administrator.

### Upgrading to agent pull

The version with agent pull reverses the direction between podium and its
agents: agents call podium, and podium dials no agent. There is no transition
mode: agents of the earlier SDK cannot talk to it, nor it to them.

- **Agents.** Move every agent to the SDK's `solti-control` client, 0.0.10 or
  later, pointed at podium's gRPC listener, `:50051`, with its token: the same
  token it held, as the credentials stay. Its first poll after the upgrade gets
  its desired state.
- **Agents' PKI.** Remove the agents' CA and podium's client certificates, and
  the settings that carried them, `tls.client.*` and
  `tls.server.client_ca_file`: loading refuses them, and their variables, such
  as `SOLTI_TLS_CLIENT_CA_FILE`. A follower checks the leader with
  `tls.forward.ca_file` alone (see [TLS](#tls)).
- **Port 8082.** The HTTP discovery listener is gone, and with it
  `http_discovery.*`, which loading refuses: drop the port from services,
  firewalls and probes. The settings of the sync runner, `sync.*`, the history
  collector's budgets and `streams.subscriber_buffer` are gone too (see
  [Every setting](internal/config/README.md#every-setting)).
- **The store identity** is created on the first leadership term after the
  upgrade, or at the start of a memory node; until then the agents' polls answer
  `Unavailable`, which the SDK retries.
- **Deployed specs.** The upgrade, which runs right after the store identity is
  created, gives each rollout the manifest of its spec, which its agent's first
  poll gets, and marks the rollout pending until the agent reports the manifest
  applied. A rollout whose spec changed what it runs since its last deploy, an
  edit of more than its name or targets, fails instead, and stays out of its
  agent's desired state until the spec is deployed; its error says
  `deployed before the agent pull upgrade with undeployed edits; deploy the spec to resume`.
- **Unfinished deletions and removals.** The tasks that the earlier version had
  not uninstalled yet, for example because their agent was offline, stay on
  their agents, unmanaged by podium, as the SDK touches no task without podium's
  label: the tasks of the specs deleted before the upgrade, which the upgrade
  removes with their rollouts. The task of a target removed from a spec comes
  back under podium's label only when the spec has not changed what it runs
  since its last deploy: deploy the spec again after the upgrade to remove it.
  Otherwise the target's rollout fails at the upgrade and its task stays
  unmanaged: add the target back and deploy, then remove it and deploy again.
  Let pending deletions and removals finish, with the agents online, before the
  upgrade; otherwise remove the leftover tasks on the hosts.
- **Raft** writes version 5 of its codecs, which earlier versions refuse: stop
  every node, upgrade them and start them again, in one full stop and start (see
  [Rolling upgrade](internal/raft/README.md#rolling-upgrade)). **The database
  mode** adds migration `0003`, which only adds tables: a replica of the earlier
  version that already runs keeps running on it, but refuses it at its next
  start, so apply the migration and roll out this version back to back. Going
  back needs the backup taken before the migration.

## Observe

### Ops endpoints

The ops listener, `ops.addr`, serves plain HTTP, never asks for credentials, and
answers GET and HEAD with one line of text, but for `/version` and `/metrics`:

| Route | Answers |
| -- | -- |
| `/livez` | 200 `ok` while the process serves. |
| `/readyz` | 200 `ok` when the node is ready; otherwise 503 with the first reason that applies: `shutting down`, `starting`, `storage failed` (the database backend's primary does not answer its ping) or `no raft leader`. |
| `/leaderz` | 200 on the raft leader, or the database backend's lease holder, once its start-up has finished, also during the shutdown delay, and on a memory node while it is ready; otherwise 503. |
| `/version` | The build information as JSON: `version`, `modified`, `go_version` and `platform`, and `commit` and `build_time` when the binary carries them. |
| `/metrics` | The Prometheus text exposition, below. |

Probe liveness with `/livez`, which stays 200 while the process serves, and
readiness with `/readyz`. A load balancer that must reach the raft leader
health-checks `/leaderz`. The gRPC listener serves `grpc.health.v1.Health`
without authentication: the overall service is `SERVING` while `/readyz` answers
200\. With `ops.addr: ""` the ops listener is off. Keep it on an internal
network: it tells the node's health, its leadership, its build and its metrics.
See [Ops listener](internal/config/README.md#ops-listener).

### Metrics

Every name starts with `podium_`, next to the Go and process collectors' series.
No label carries an agent, user, spec, task or session ID, or a token.

| Metric | Type | Labels | Meaning |
| -- | -- | -- | -- |
| `podium_build_info` | gauge | `version`, `commit`, `goversion` | Always 1. |
| `podium_http_requests_total` | counter | `server` (`ui`), `route`, `method`, `code` | Requests of the UI listener; `route` is the matched route pattern, or `other`. |
| `podium_http_request_duration_seconds` | histogram | `server`, `route`, `method` | Their duration; event streams are not timed. |
| `podium_grpc_requests_total` | counter | `method`, `code` | Calls of the gRPC listener. |
| `podium_grpc_request_duration_seconds` | histogram | `method` | Their duration, unary calls only. |
| `podium_agent_requests_total` | counter | `rpc` (`poll`, `report`, `upload_logs`), `outcome` (`ok`, `enrolled`, `unauthenticated`, `refused`, `invalid`, `rate_limited`, `unavailable`) | How each call of the agent service ended, on the node that decided it. |
| `podium_agent_log_bytes_total` | counter | none | Bytes of task log records taken in from agents and stored, a record's line and 64 each. |
| `podium_logins_total` | counter | `outcome` (`ok`, `failed`, `limited`) | Login attempts in the web UI. |
| `podium_agents` | gauge | `status` (`active`, `inactive`, `disconnected`) | Agents in this node's store, counted at scrape. |
| `podium_rollouts` | gauge | `status` (`pending`, `synced`, `failed`) | Rollouts in this node's store, counted at scrape. |
| `podium_store_commit_duration_seconds` | histogram | `backend` (`raft`) | A raft write from its proposal to its answer, which only the leader makes. |
| `podium_store_failed` | gauge | none | 1 while the store has failed, as `/readyz` reports `storage failed`; only the database backend's can. |
| `podium_forwarded_writes_total` | counter | `server` (`ui`, `grpc`) | Writes a follower sent to the leader. |
| `podium_database_leader` | gauge | none | Database backend only: 1 while this replica holds the lease. |
| `podium_database_lease_renewals_total`, `podium_database_lease_losses_total` | counter | none | Its renewals of the lease that landed, and its terms lost before its stop. |
| `podium_database_events_dropped_total` | counter | none | Events that never reached the database, applied on this replica alone. |
| `podium_database_pool_*` | gauge, counter | `pool` (`primary`, `replica`, `lease`) | The `database/sql` statistics of each pool: `max_open_connections`, `open_connections`, `in_use_connections`, `idle_connections`, `wait_count_total`, `wait_duration_seconds_total`. |
| `podium_raft_state` | gauge | `state` (`follower`, `candidate`, `leader`, `shutdown`) | Raft nodes only: 1 for the node's state. |
| `podium_raft_term` | gauge | none | The node's current term. |
| `podium_raft_last_index` | gauge | none | The index of the last entry in its log. |
| `podium_raft_applied_index` | gauge | none | The last entry it applied; `last_index` minus it is what it has yet to apply. |
| `podium_raft_last_contact_seconds` | gauge | none | Seconds since a follower last heard from the leader; absent on a node that is not a follower. |
| `podium_raft_peers` | gauge | none | The other voting members of the node's configuration. |

See [Metrics](internal/server/README.md#metrics) and, for a raft node,
[Metrics](internal/raft/README.md#metrics).

### Logs

podium logs to stdout. `log.format` is `json`, the default, one object per line,
or `text`, one line per event without colour; `log.level` is `debug`, `info`,
the default, `warn` or `error`. Until the configuration is loaded podium logs
JSON at `info`: the first line of a run, `podium starting`, with the version,
the commit and the platform, and what loading reports. The raft library's lines
follow the same settings. Libraries that log through their own default logger,
such as grpc-go's `grpclog`, write to stderr. See
[Logging](internal/config/README.md#logging) and, for a raft node,
[Logging](internal/raft/README.md#logging).

## Security notes

- **Secrets.** Make `auth.jwt_secret` and the enrollment secret long random
  values. Whoever reads a raft node's `config_fingerprint`, which
  `GET /api/v1/cluster` shows behind `cluster:get`, and knows the other settings
  can confirm a guess of a weak one offline. The enrollment secret derives the
  token of every agent enrolled under it; podium reads it from the environment
  only, so no configuration file holds it.
- **The ops listener** has no authentication: keep it on loopback, the default,
  or on an internal network.
- **Agent enrollment** without an enrollment secret lets any host that reaches
  50051 enroll new agent IDs: see [Provision agents](#provision-agents).
- **The state is not encrypted.** The data directory and its backups hold the
  password hashes, the raw tokens of stored agent credentials, the session IDs,
  the task specs as written and the task logs as uploaded: keep credentials out
  of tasks' commands, configs and output, or treat the data directory and its
  backups as secrets.
- **Agent tokens on the wire.** An agent sends its token on every call, so a
  gRPC listener without TLS would carry it in plaintext; the SDK sends it only
  over TLS unless the agent allows otherwise.
- **Browsers.** The main listener refuses state-changing requests that a browser
  sends from another origin, with 403, and CORS grants no other origin by
  default. The session cookies are HttpOnly, and `Secure` as
  `auth.cookie_secure` says. See
  [Browser sessions](internal/config/README.md#browser-sessions).
- **Logins.** Passwords are stored as bcrypt hashes, cost 12, and a new one
  needs 12 characters to 72 bytes. Five failed logins, each within a minute of
  the last, block the account, and the client IP, for a minute
  (`auth.rate_attempts`, `auth.rate_window`); a browser that logged in as the
  account within 90 days keeps a counter of its own, so wrong passwords from
  elsewhere do not lock it out. A restart clears the limiters. Behind a reverse
  proxy, list it in `trusted_proxies`, or every client shares the proxy's IP.
  See [Rate limiting](internal/config/README.md#rate-limiting) and
  [Security model](internal/auth/README.md#security-model).
- **Database.** The database holds the whole state, unencrypted: the password
  hashes, the session IDs, the stored agent tokens, the task specs and the task
  logs. Put the URLs in a secret (they carry the password), turn TLS on in them
  (`sslmode=verify-full`), let only podium's role and your own tooling reach the
  database, and encrypt its storage and backups. The replicas forward writes to
  one another in plaintext without `tls.server`: see
  [Database cluster](#database-cluster).
- **Raft.** The raft port carries the whole state: give it mutual TLS with a CA
  that signs raft node certificates only, of one cluster, and let only the
  cluster's nodes reach it. Removing a node revokes nothing, as podium checks no
  certificate revocation: after removing a node whose keys may be exposed, issue
  a new raft CA.
  [A compromised node](internal/raft/README.md#a-compromised-node) lists
  everything a node keeps, with each rotation and its cost.

## Raft cluster

To run a cluster, follow
[Runbook: a three-node cluster](internal/raft/README.md#runbook-a-three-node-cluster):
certificates, network, configuration, the first start, restarts and failover,
adding and removing members, a compromised node, browsers and
`auth.rotate_refresh`, and rolling upgrades. In short:

- Each node has its own `cluster.raft.node_id` and `data_dir`, and
  `cluster.discovery.peers` lists every node, itself included. Prefer static
  peers for the first start: with the dns driver a node that resolves fewer
  peers bootstraps a smaller cluster, and nothing reports it.
- The raft transport runs mutual TLS 1.3 (`cluster.raft.tls`), with a CA kept
  for raft alone, never the CA of `tls.server`. See
  [Raft transport security](internal/config/README.md#raft-transport-security).
- Set `tls.server` on every node, with certificates that name each node's raft
  advertise host as written, or one name set as `tls.forward.server_name`, and
  put their CA in every node's `tls.forward.ca_file`: a follower forwards the
  writes it gets, logins, cookies and tokens included, and the agents' reports,
  log uploads and polls' heartbeats to the leader, in plaintext without
  `tls.server`, and each node logs a WARN at start that says so. See
  [TLS](#tls).
- Some settings must be the same on every node: `auth.jwt_secret`,
  `auth.cookie_secure`, `auth.issuer`, `auth.audience`, `agent_auth.require`,
  the enrollment secret, `trusted_proxies` and `cors.*`. Each node compares them
  with its leader's and logs an ERROR when they differ. See
  [Settings every replica must share](internal/config/README.md#settings-every-replica-must-share).
- Every node serves reads from its own store, which can lag the leader's,
  revocations included: see
  [Reads on a follower](internal/raft/README.md#reads-on-a-follower). `/readyz`
  answers 503 `no raft leader` while a node knows no leader.
- With `auth.rotate_refresh: true`, a read from a browser whose access token has
  expired gets 503 on a follower until a request reaches the leader, so routing
  must be leader-sticky, by `/leaderz`; keep rotation off otherwise. See
  [Browsers and `auth.rotate_refresh`](internal/raft/README.md#browsers-and-authrotate_refresh).
- `GET /api/v1/cluster` (`cluster:get`) shows a node's role, its leader, the
  members, its `last_index` and its `config_fingerprint`;
  `POST /api/v1/cluster/members` and `DELETE /api/v1/cluster/members/{id}`
  (`cluster:manage`) change the membership. See
  [Cluster](internal/handler/README.md#cluster-apiv1cluster).

## Database cluster

`cluster.backend: database` runs podium as any number of replicas that share a
Postgres database: the replicas hold no state, elect their leader through a
lease row in the database, and forward their writes to it. It takes one replica,
for state that survives a restart, or several, for availability: a failover
moves the leadership within a lease, 10 s by default, and longer while the old
leader's write transactions in flight end; every replica serves reads meanwhile.
The leadership, the store and the events are in
[internal/cluster/database](internal/cluster/database/README.md) and
[internal/storage/sqlstore](internal/storage/sqlstore/README.md); the settings
in [Database backend](internal/config/README.md#database-backend) and
[Operating the database backend](internal/config/README.md#operating-the-database-backend).

```yaml
cluster:
  backend: database
  database:
    advertise_addr: 10.0.0.5:8080   # this replica's address, for the other replicas; the port is unused
    lease: 10s
    max_open_conns: 10
    migrate: true
```

```sh
export SOLTI_CLUSTER_DATABASE_URL='postgres://podium:<password>@db.example.com:5432/podium?sslmode=verify-full'
export SOLTI_CLUSTER_DATABASE_REPLICA_URL='postgres://podium_ro:<password>@db-replica.example.com:5432/podium?sslmode=verify-full'   # optional
export SOLTI_BOOTSTRAP_ADMIN_PASSWORD='<12 characters to 72 bytes>'                       # an empty database needs it
podium --config podium.yaml
```

| Setting | Variable | Default |  |
| -- | -- | -- | -- |
| `cluster.database.url` | `SOLTI_CLUSTER_DATABASE_URL` | none | The primary: the leader's writes and every read but one kind. A secret. |
| `cluster.database.replica_url` | `SOLTI_CLUSTER_DATABASE_REPLICA_URL` | none | A read endpoint for the listings of the GET requests of the UI and the API. A secret. |
| `cluster.database.advertise_addr` | `SOLTI_CLUSTER_DATABASE_ADVERTISE_ADDR` | none, required | `host:port`: the host a name or an IP, an IPv6 host in brackets (a bracketed IPv4 host is accepted); a host the other replicas can dial; the port is not used, as every replica serves the same ports. |
| `cluster.database.lease` | `SOLTI_CLUSTER_DATABASE_LEASE` | `10s` | How long a lease lasts; a failover takes up to that long, and longer while the old leader's write transactions in flight end (see [Operating the database backend](internal/config/README.md#operating-the-database-backend)). |
| `cluster.database.max_open_conns` | `SOLTI_CLUSTER_DATABASE_MAX_OPEN_CONNS` | `10` | The primary's pool, and the replica's. |
| `cluster.database.migrate` | `SOLTI_CLUSTER_DATABASE_MIGRATE` | `true` | Migrate the schema at start; `false` refuses an older schema and says to run `podium migrate`. |
| `cluster.database.driver` | `SOLTI_CLUSTER_DATABASE_DRIVER` | `postgres` | The only driver. |

- **The URLs are secrets.** They carry the password: pass them as variables from
  a secret. No log line, error, metric or `/version` carries them; podium logs
  the host, the port and the database. TLS goes through the URL
  (`sslmode=verify-full`, `sslrootcert`).
- **Privileges.** The role creates tables in its schema, `public` unless it has
  one of its own, which Postgres 15 and later no longer lets every role do:
  grant `CREATE` on the schema. The read endpoint's role only reads, but it
  needs `USAGE` on podium's schema, `SELECT` on its tables, default privileges
  for the tables later migrations add
  (`ALTER DEFAULT PRIVILEGES FOR ROLE <owner> IN SCHEMA <schema> GRANT SELECT ON TABLES TO <role>`),
  and the same name resolution (`ALTER ROLE <role> SET search_path = <schema>`).
  Without them every GET listing answers 500: podium falls back to the primary
  only when the read endpoint is unreachable, not when it refuses a statement.
  With the schema migrated by another role, podium runs on a role that only
  reads and writes rows: see [Migrations](migrations/README.md).
- **`LISTEN` needs a direct or session-mode connection** to the primary: podium
  shares its events and its changes through it, and a pooler in transaction
  mode, PgBouncer's, delivers none, so that the replicas see each other's events
  only every 5 s, and an agent's poll sees a new desired state only at its read
  every 5 s.
- **Replication.** Prefer synchronous replication for a standby that can take
  over: rows an asynchronous standby had not received when it did are lost.
- **Connections.** Each replica holds up to `max_open_conns` + 3 connections to
  the primary (the lease's, the events listener's and the change listener's
  besides) and `max_open_conns` to the replica endpoint: add them up over the
  replicas, and the extra pod of a rolling update, against the server's
  `max_connections`.
- **Migrations only add.** With `migrate: true` the first replica of a new
  version migrates at start, under a database lock. To migrate as a step of your
  own, run `podium migrate [--config PATH]` first, such as a Kubernetes Job, and
  set `migrate: false`: it validates the same configuration, and exits 0, or 1
  on any failure. The version before keeps working while a rollout runs. A tool
  of your own, as Bytebase, can apply podium's migrations instead, with
  `migrate: false`: each file records its own version, and
  `podium schema export --dir DIR` writes them out. See
  [Migrations](migrations/README.md).
- **Dropping the schema.**
  `podium drop-schema --yes [--config PATH] [--wait DURATION]` drops every table
  of podium's, and all the state in them, in one transaction, once no replica
  runs on the database: none heartbeated within three seconds and the lease is
  not held. It waits up to `--wait` for them, and for a lock another session
  holds on a table, 0 by default, and fails if one still runs: only replicas
  that run protect a database. It drops no other table, no schema of the
  database's and not the database, refuses a schema newer than its own, exits 0
  once the schema is gone or when there was none, and 1 on any failure. See
  [Database backend](internal/config/README.md#database-backend).
- **Readiness.** `/readyz` answers 503 `storage failed` while the primary does
  not answer a ping, and recovers with it, without a restart; it never waits for
  a leader, so a failover leaves every replica serving reads. `/leaderz` answers
  200 on the lease holder only. A write that reaches a replica while it knows no
  leader answers 503.
- **Forwarding and TLS.** A replica that does not lead forwards the writes it
  gets, logins, cookies and tokens included, and the agents' reports, log
  uploads and polls' heartbeats, to the leader at the same ports, in plaintext
  without `tls.server`, with one WARN at start that says so. Set `tls.server` on
  every replica, the CA of the replicas' certificates in every
  `tls.forward.ca_file`, and, as the pod IPs of a Deployment change, one name
  that every replica's certificate carries as `tls.forward.server_name`: see
  [TLS](#tls). Some settings must be the same on every replica, which each
  checks against its leader's: see
  [Settings every replica must share](internal/config/README.md#settings-every-replica-must-share).
- **Rate limits are per replica**, in memory, not shared through the database: a
  failover starts the new leader's limiters empty. See
  [Rate limiting](internal/config/README.md#rate-limiting).
- **`auth.rotate_refresh`** needs leader-sticky routing: with it on, a browser's
  refresh on a replica that does not lead answers 503. Route browsers by
  `/leaderz`, or leave it off.
- **Rotating the database password.** Postgres keeps the sessions it
  authenticated before `ALTER ROLE … PASSWORD`, and podium reads the URLs at
  start and sets no connection lifetime: change the password in the database,
  update the secret, then restart the replicas one at a time. Between the change
  and the restart each new connection fails with SQLSTATE 28P01.
- **A read replica lags.** The listings of the GET requests may show older state
  than the primary's: a placement preview can make `Deploy` refuse its token
  until the replica catches up, and a `DeleteIssues` right after a `Record` on
  the same replica can answer 0. Runners and every decision read the primary.
- **The agent search is linear.** The UI's search reads every agent: 24 ms at
  1000 agents and 136 ms at 5000 on the benchmark's server, against well under a
  millisecond in memory; a poll's heartbeat costs the same at every size. See
  [Performance](internal/storage/sqlstore/README.md#performance).
- **Kubernetes.** The [`podium` chart](https://github.com/soltiHQ/charts) runs
  both modes: `mode: memory` (the default, one replica, no volume) and
  `mode: database` (a Deployment of `replicas`, the URLs from a Secret, the pod
  IP as the advertise address, the schema migrated by each replica, by a
  pre-install and pre-upgrade Job that runs `podium migrate`, or by a tool of
  your own (`migrate.mode`), and an optional post-delete Job that runs
  `podium drop-schema` at `helm uninstall`). Its image must be built from a
  release with the database mode.

## Develop

Every task runs through [Task](https://taskfile.dev), and the build and check
tasks run in the CI containers of `ghcr.io/mr-chelyshkin/ci`: you need Task,
Docker and git, and no local Go or Node. The Taskfile includes the shared task
files of `github.com/mr-chelyshkin/tasks`, pinned by commit. `task --list` shows
the tasks.

| Task | Does |
| -- | -- |
| `task prepare` | Generates the sources and builds the UI assets, for a local run. |
| `task generate` | Vendors the proto schemas of `soltiHQ/proto` at `proto_ref`, and generates the Go bindings and the templ components. |
| `task assets` | Downloads Alpine and HTMX, each checked against the sha256 pinned in `Taskfile.yml`, and builds the Tailwind CSS. |
| `task ci/golang/build GOOS=linux GOARCH=amd64` | Builds `bin/podium-<os>-<arch>` with the UI embedded; linux/amd64 by default. |
| `task ci/golang/fmt`, `task golang/fix` | Checks, or applies, gofumpt. |
| `task ci/golang/lint` | Runs golangci-lint. |
| `task ci/golang/test` | Runs every test with the race detector. |
| `task ci/golang/audit` | Runs govulncheck. |
| `task ci/golang/bench` | Runs every benchmark once, as a smoke check, not a performance gate. |
| `task ci/ui/test` | Runs the UI's Node tests. |
| `task ci/markdown/fmt`, `task markdown/fix` | Checks, or applies, mdformat on every README. |

To try a build, run it on the default `memory` backend, which logs the generated
administrator password at WARN:

```sh
task ci/golang/build GOOS=darwin GOARCH=arm64
SOLTI_AUTH_JWT_SECRET=$(openssl rand -hex 32) ./bin/podium-darwin-arm64
```

Run one package's tests with
`task golang:exec CMD='go test -race ./internal/config/'`, once `task generate`
has run. Pull requests to `main` run the Markdown check, the UI tests, the Go
checks (fmt, lint, test, audit, bench) and the three builds, and need one
changelog label: `feature`, `bug`, `docs`, `deps`, `tooling`, `other` or `skip`.

## Release

1. Tag a commit of `main` with `vX.Y.Z`, or `vX.Y.Z-<pre-release>` such as
   `v1.2.0-rc.1`: SemVer with a `v` prefix, without `+build` metadata, which an
   image tag cannot carry, and with a major version of 0 or 1. Go gives v2 and
   later versions only to a module path that ends in `/v2`, which
   `github.com/soltiHQ/control-plane` does not, so a binary built at a v2 tag
   would not report it: verify refuses such a tag, and v2 needs the module path
   changed first. Push the tag:

   ```sh
   git tag vX.Y.Z <commit>
   git push origin vX.Y.Z
   ```

1. The release workflow, `.github/workflows/release.yml`, runs on the pushed
   tag. Its runs do not overlap: they share one concurrency group, without
   `cancel-in-progress`, and GitHub keeps one run waiting behind the one in
   progress. A third tag pushed while one run is in progress and another waits
   cancels the waiting run, whose tag is then not released. Push one release tag
   at a time.

   - **verify** checks the tag's format, and that `main` contains its commit.
   - **build** builds `podium-linux-amd64`, `podium-linux-arm64` and
     `podium-darwin-arm64` with `task ci/golang/build`, which embeds the checked
     UI assets.
   - **image** builds the image for linux/amd64 and linux/arm64 from the linux
     binaries, without emulation, as no stage of the Dockerfile runs a program
     of the target platform, on a BuildKit image pinned by digest, and pushes
     `ghcr.io/soltihq/podium:vX.Y.Z`, with OCI labels. Then, for a tag without a
     pre-release suffix, it points `ghcr.io/soltihq/podium:latest` at the same
     digest. No job starts the image: it is pushed without a run of it.
   - **release** creates the GitHub release with generated notes, the three
     binaries and `sha256sums.txt`, marked as a pre-release for a tag with a
     pre-release suffix. The notes group the pull requests by their changelog
     label, and leave out those labelled `skip`.

1. A failed verify or build publishes nothing. An image job that fails after the
   push leaves `ghcr.io/soltihq/podium:vX.Y.Z` pushed, with `:latest` where it
   was, and no GitHub release is made. A failed release job, after the image job
   passed, leaves `ghcr.io/soltihq/podium:vX.Y.Z` pushed, and `:latest` moved to
   it for a tag without a pre-release suffix, with no GitHub release.

The workflow has not run yet: its first run is the first pushed tag. Before that
tag, an owner of the soltiHQ organization must allow this repository's workflows
to publish packages with `GITHUB_TOKEN`: the image job logs in to ghcr.io with
it, with `packages: write`. After the first release, check the visibility of the
`podium` package in the organization's package settings: pulling the image
without credentials needs it public.

To update Alpine or HTMX, change the version and its sha256 in `Taskfile.yml`
together: see [Verification](ui/README.md#verification).

## Documentation

| README | Covers |
| -- | -- |
| [internal/config](internal/config/README.md) | Every setting and its variable, the command line, logging, the ops listener, shutdown, TLS, agent authentication and enrollment, trusted proxies, browser sessions, rate limits, storage and cluster settings, and upgrading a raft node. |
| [internal/cluster/database](internal/cluster/database/README.md) | The database mode's lease, fence, replica registry and events, its timings and the failover window. |
| [internal/storage/sqlstore](internal/storage/sqlstore/README.md) | The SQL store of the database mode: schema, migrations, reads and writes, and its benchmark. |
| [migrations](migrations/README.md) | The SQL migrations of the database mode, the contract of a file, and applying them with a tool of your own, as Bytebase. |
| [internal/raft](internal/raft/README.md) | The runbook of a three-node cluster, transport security, membership, configuration drift, follower reads and writes, and a raft node's metrics and logs. |
| [internal/bootstrap](internal/bootstrap/README.md) | The built-in roles and the first administrator. |
| [internal/auth](internal/auth/README.md) | Logins, sessions, passwords, login rate limiting and device cookies. |
| [internal/handler](internal/handler/README.md) | The REST API's routes and permissions, the agent service, workload types and their schemas, and the cluster API. |
| [internal/server](internal/server/README.md) | The runners, the metrics, and the lifecycle and history runners. |
| [internal/transport](internal/transport/README.md) | The HTTP and gRPC request path, client IPs, the leader hint and the TLS wiring. |
| [ui](ui/README.md) | The web UI and its assets. |

[internal/app](internal/app/README.md),
[internal/event](internal/event/README.md),
[internal/service](internal/service/README.md),
[internal/storage](internal/storage/README.md),
[internal/transportctx](internal/transportctx/README.md) and
[internal/uikit](internal/uikit/README.md) describe the code's structure.

## License

[Apache License 2.0](LICENSE).
