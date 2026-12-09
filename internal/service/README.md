# internal/service

Application-level use-cases built on top of `storage` contracts. Each
sub-package owns a single domain aggregate and exposes a `Service` struct with
business methods.

## Package map

```text
service/
├── helper.go         shared utilities (NormalizeListLimit)
├── error.go          ErrNilService, which the handler constructors panic with on a nil service
│
├── access/           authentication: login, logout, permission listing
├── agent/            agent listing, the heartbeat of a poll, label patching, credentials (enrollment, check, sweep, reset), deletion with rollouts and reported tasks
├── cluster/          raft membership: status, adding and removing members (over cluster.Admin, not storage)
├── credential/       credential lifecycle, password creation, verifier cascade
├── desired/          an agent's desired state: the deployed manifests at its revision; task cancel, orphan purge
├── history/          run history: the archive of finished runs agents report (recording, listing, retention)
├── logs/             task logs as bounded history: append, tail, the leader's ingest rate, retention
├── report/           what agents report: their tasks, the rollouts' statuses, finished runs, the applied revision
├── role/             role CRUD
├── session/          session retrieval, revocation, bulk deletion
├── spec/             spec CRUD, deployment (rollouts with the deployed manifest), placement, rollout queries
├── upgrade/          the state a podium before agent pull wrote, upgraded at each leadership term: manifests for its rollouts, its soft-deleted specs deleted
├── user/             user CRUD, cascading deletion, role validation, permission ceilings, last admin
└── workload/         the catalog of the workload schemas agents offer
```

## Service anatomy

Most sub-packages follow the same structure; `desired`, `report` and `logs` keep
their types in `service.go`, and `upgrade` has no service, only its function
`Run`:

```text
<pkg>/
├── service.go   Service struct + New constructor + business methods
└── types.go     request/response DTOs (ListQuery, Page, …)
```

- `New(store, …)` panics on nil dependencies — fail-fast at startup;
  `history.New` returns an error instead, `logs.New` panics on a configuration
  that fails validation, which loading checked before, and `workload.New` checks
  nothing.
- Methods accept `context.Context` as first argument.
- Returned entities are always **clones** — callers cannot mutate storage state.
- Errors are `storage.Err*` sentinels, a sub-package's own (such as
  `user.ErrLastAdmin` or `agent.ErrUnauthenticated`), or the errors of
  `internal/auth`, all compatible with `errors.Is()`.

## Dependency direction

```text
  handler / runner
        │
        ▼
    service/*          ← business rules, validation, orchestration
        │
        ▼
    storage.Storage    ← interface only, no concrete backend
```

Services depend on `storage.Storage` (interface), never on `inmemory` or any
concrete backend. Filters are created by the caller (handler) and passed through
the service to the store. The one exception is `cluster`, which changes no state
of the store: it depends on `cluster.Admin` (interface), the administration of a
raft node, never on hashicorp/raft, and exists in raft mode only.

## Shared helpers

| Function | Purpose |
| -- | -- |
| `NormalizeListLimit` | Clamps page size: applies default if ≤ 0, caps at `storage.MaxListLimit` |
