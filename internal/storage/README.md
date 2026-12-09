# internal/storage

Persistence contracts for control-plane domain entities.\
Backend-agnostic interfaces: domain and application layers depend only on these,
never on concrete implementations.

## Backends

`cluster.backend` picks where the state lives; every backend keeps the same
contract (see "Contract suite"), so a service sees the same behaviour on each,
outages and failovers aside:

| `cluster.backend` | State | Store | Reads | Writes |
| -- | -- | -- | -- | -- |
| `memory`, one node | in memory, lost at exit | `inmemory` | the node | the node |
| `raft`, 3 or more nodes | in memory on every node, replicated by raft's log and snapshots (on disk) | `inmemory` through `overlay` and the raft state machine | each node's own copy | forwarded to the leader |
| `database`, 1 or more replicas | a Postgres database, the replicas holding none | `sqlstore` | the primary, and the read endpoint for the GET listings | forwarded to the leader, which writes |

Nothing writes the state to a file of its own: raft keeps its log and snapshots
in `cluster.raft.data_dir`. How to run each is in the root `README.md` and
`internal/config/README.md`.

## Package map

```text
storage/
├── storage.go      store interfaces + aggregate Storage + optional Scanner and Counter
├── execution.go    ExecutionStore: the retained terminal runs, and AllExecutions
├── storemeta.go    StoreMetaStore: the store identity and its revision counter; EnsureStoreMeta, RequireStoreMeta
├── agenttask.go    AgentTaskStore: the tasks agents reported, orphans included
├── logrecord.go    LogRecordStore: the task log records, and their usage by run
├── workloadschema.go WorkloadSchemaStore: the catalog of workload schemas, by fingerprint
├── session_clock.go ClockedSessionRotation: refresh rotation at a caller's timestamp
├── scan.go         All* helpers: every row of a listing, in one pass when the store is a Scanner;
│                   CountAgents / CountRollouts, in place when the store is a Counter
├── error.go        sentinel errors (ErrNotFound, ErrConflict …)
├── pagination.go   ListResult[T], ListOptions, limits
├── filter.go       backend-agnostic filter markers (AgentFilter, RolloutFilter …)
├── validate.go     ValidateEntity — the row check the in-memory store and the overlay share
├── readonly.go     MarkReadOnly / IsReadOnly — the contexts a backend's read replica may serve
│
├── inmemory/
│   ├── storage.go   Store — aggregates GenericStore instances, implements Storage; WithSink tells a
│   │                change feed the keys each commit changed
│   ├── generic.go   GenericStore[T] — thread-safe CRUD for any domain.Entity[T]
│   ├── scan.go      Scanner for Store and for its transaction handle
│   ├── filter.go    concrete filters with builder API (ByLabel, ByStatus, Query …)
│   ├── cursor.go    opaque base64 cursor encoding / decoding
│   └── tx.go …      WithTx, the store-wide gate, Counter, executions, snapshot content
│
├── overlay/
│   ├── overlay.go   Tx — a transaction over an unchanging base: reads its own writes, records them as ops
│   ├── apply.go     ApplyOps — applies recorded ops to a store, as the Raft state machine does
│   ├── command.go   EncodeCommand / DecodeCommand — the SOLTI-CMD framing of the ops
│   └── agent.go …   the Storage methods of Tx, one file per entity group
│
├── snapshot/        the versioned state codec of raft compaction and restore; entity.go: one entity
│                    as the JSON of its snapshot message, the SQL store's row body
├── sqlstore/        the SQL store of the database mode: its core and the Postgres schema (see its README)
├── storagecontract/ the contract suite every backend runs (Run), the in-memory store its reference
└── storagetest/     the fixture and the measurement the storage and service benchmarks share
```

## Store interfaces

```text
  Storage (aggregate)
  ├── ExecutionStore    Upsert / Get / List / Delete
  ├── WorkloadSchemaStore  Upsert / Get / List
  ├── StoreMetaStore    Get / Upsert
  ├── AgentTaskStore    Upsert / Delete / DeleteByAgent / List
  ├── LogRecordStore    Append / List / ListRun / Delete / ScanLogUsage
  ├── FilterFactory     BuildExecutionFilter / BuildAgentFilter / BuildUserFilter / BuildRolloutFilter / BuildSpecFilter
  ├── TxStore           WithTx
  ├── AgentStore        Upsert / Get / List / Delete
  ├── AgentCredentialStore  Upsert / Get / List / Delete
  ├── UserStore         Upsert / Get / GetBySubject / List / Delete
  ├── CredentialStore   Upsert / Get / GetByUserAndAuth / ListByUser / Delete
  ├── VerifierStore     Upsert / Get / GetByCredential / Delete / DeleteByCredential
  ├── SessionStore      Create / Get / ListByUser / RotateRefresh / Revoke / Delete / DeleteByUser
  ├── RoleStore         Upsert / Get / GetMany / GetByName / List / Delete
  ├── SpecStore         Upsert / Get / List / Delete
  └── RolloutStore      Upsert / Get / List / Delete / DeleteBySpec
```

Every method documents sentinel errors it may return.

## Error model

```text
  Error               When                                       Retryable?
  ─────               ────                                       ──────────
  ErrNotFound         entity does not exist                      no
  ErrAlreadyExists    create conflict (duplicate ID)             no
  ErrConflict         concurrent modification / version mismatch no
  ErrInvalidArgument  bad input, malformed cursor, wrong filter  no
  ErrUnavailable      temporary backend failure                  yes
  ErrInternal         unexpected / invariant-violating failure   no
```

All errors are compatible with `errors.Is()`.

## Pagination

```text
  caller                          storage
  ──────                          ───────
  ListAgents(filter, ListOptions{   ──→  sort the stored values by (CreatedAt DESC, ID ASC), under the read lock
      Limit:  50,                        clone the page [cursor … cursor+limit]
      Cursor: "…",                       encode last item as NextCursor
  })                               ◀──  ListResult{ Items, NextCursor }
        │
        ▼
  next page: ListOptions{ Cursor: result.NextCursor }
```

- **Ordering**: `(CreatedAt DESC, ID ASC)` — deterministic, no gaps or
  duplicates
- **Cursor**: opaque base64 JSON token, backend-validated
- **Limits**: 1 .. 500 (default 100)

## Scanning

`AllAgents`, `AllRollouts`, `AllSpecs` and `AllExecutions` return every row a
filter matches. Draining a listing makes an in-process backend scan and sort its
whole store again for every page of 500, so a backend that holds its rows in
process implements the optional `Scanner` interface, and the helpers use it:

```text
  AllAgents(ctx, store, filter)
      store is a Scanner  ──→  ScanAgents     one pass: filter, clone the matches, sort once
      any other store     ──→  CollectPages   ListAgents, page by page
```

- A scan returns what `CollectPages` returns: the same rows, in the listing
  order, as clones the caller owns
- The filter runs once per row, not once per row per page
- The rows are one consistent state, not one state per page
- `inmemory.Store` and its transaction handle, `raft.Store` and the `overlay.Tx`
  that `raft.Store.WithTx` hands out are Scanners. A wrapper that embeds
  `storage.Storage` hides the interface and gets the paged path too: forward the
  four `Scan*` methods to keep the single pass
- A page asked for with `Limit` and `Cursor`, as the API and the UI do, is
  unchanged

## Transaction overlay

`overlay.Tx` holds a transaction in memory over a base store that does not
change while it runs. `raft.Store.WithTx` runs its callback on one and
replicates what it recorded:

```text
  tx := overlay.New(base)      writes land in tx; every read of tx sees them over the base
  tx.UpsertAgent(ctx, a)       checked as the state machine will apply it, recorded as a SOLTI-CMD op
  tx.Ops(), tx.Empty()         the recorded ops in write order; nothing to commit when empty
  overlay.EncodeCommand(ops)   the SOLTI-CMD command Raft replicates
  overlay.ApplyOps(ctx, s, …)  applies the ops to s, as the Raft state machine does on commit
```

- Point reads, index lookups, listings and scans merge the base with the
  transaction's writes. A page of a listing is cut from one scan of the base
  merged with those writes, so each page clones every match where the in-memory
  store clones the page alone; users and roles, which have no scan, drain the
  base's listing instead. Nothing rebuilds a store
- A write the state machine would refuse fails in the transaction and records
  nothing. Deleting a row the transaction does not see gives `ErrNotFound`, as
  the stores do
- A bulk delete removes the rows it matches when it is called, the transaction's
  own included, and not the rows written after it. One that matches none records
  nothing, so `Empty` is exact

## Filter pattern

Filters are **backend-specific**. The storage package declares empty marker
interfaces (`AgentFilter`, `RolloutFilter` …) and backend-agnostic criteria
(`AgentQueryCriteria`, `RolloutQueryCriteria` …). Code outside
`internal/storage` builds a filter from criteria through the store's
`FilterFactory`, and never names a backend:

```text
  store.BuildAgentFilter(storage.AgentQueryCriteria{
      Query:         "web-",
      StaleAtBefore: now,
  })                                    ──→  this store's storage.AgentFilter

  store.BuildRolloutFilter(storage.RolloutQueryCriteria{
      SpecID:   "spec-42",
      Statuses: []enum.SyncStatus{enum.SyncStatusPending},
  })                                    ──→  this store's storage.RolloutFilter
```

A backend implements only the factory. The builder chains of `inmemory`
(`NewAgentFilter().ByLabel(…)`, `NewRolloutFilter().BySpecID(…)` …) belong to
the in-memory store, whose factory composes them, and to its tests.

Passing a filter of another backend, or one the factory built for another
listing, returns `ErrInvalidArgument`.

## Contract suite

`storagecontract.Run` is the storage contract as a test suite: the behaviour of
`storage.Storage` that a caller can observe. It describes the in-memory store,
the reference backend, so a backend that passes it behaves as the in-memory
store does. A backend runs it from a test of its own, with a constructor that
opens an empty store; `inmemory` does so in `contract_test.go`:

```go
func TestContract(t *testing.T) {
	storagecontract.Run(t, func(t *testing.T) storage.Storage { return open(t) })
}
```

It pins:

- the round trip: every field of every entity written, read back through each
  read that returns it, times compared as instants; for a full row, and for a
  minimal one whose zero values (no exit code, zero times) come back zero
- the rows a store refuses (`ValidateEntity`: nil, no ID, no creation time),
  `ErrNotFound` for a missing ID, and an upsert that replaces the whole row, its
  creation time included
- the listing order `(CreatedAt DESC, ID ASC)` to the nanosecond, IDs compared
  as bytes, the limits (default 100, at most 500), a cursor that is a place in
  that order and drains every row once, of a filtered listing too, a malformed
  or foreign cursor refused, and an empty page that is an empty list
- each criteria field of the filter factory, a query matched as a literal
  substring (`%`, `_` and a backslash included) in any case, beyond ASCII too,
  and a filter of another backend or of another listing refused
- the lookups by subject, role name, user and auth kind, and credential: exact,
  and `ErrInternal` when two rows match; the listings by user, which return
  every row, more than a page holds included
- `GetRoles`, the bulk deletes, the execution record kept as first written, and
  the rotation and revocation of sessions
- `WithTx`: it reads its own writes, rolls every write back on a callback error
  or on a context done before the commit, runs its callback once, nests without
  a savepoint and goes on after a write it refuses; its handle rotates sessions
  at the caller's time
- `Scan*` against the drained listing and `Count*` by status, in a transaction
  too

The groups are subtests, so that a backend can run one at a time
(`go test -run 'TestContract/Agents'`): `Agents`, `AgentCredentials`, `Specs`,
`Rollouts`, `Executions`, `WorkloadSchemas`, `StoreMeta`, `AgentTasks`,
`LogRecords`, `Users`, `Credentials`, `Verifiers`, `Sessions`, `Roles`,
`Pagination`, `Tx`, `Scanner` and `Counter`; the last two skip a store that
lacks the interface. Every check opens its own store and none runs in parallel.
The suite imports no backend: the foreign filter and the foreign cursor it
passes are its own.

## In-memory implementation

### GenericStore[T]

Thread-safe CRUD for any `domain.Entity[T]`:

```text
  GenericStore[T domain.Entity[T]]
  ├── mu   sync.RWMutex
  └── data map[string]T

  Create(entity)           insert, fail if exists
  Upsert(entity)           insert or replace
  Update(id, fn(T) T)      load clone → apply fn → store (under lock)
  Get(id)        → clone   retrieve by ID
  GetMany(ids)   → clones  batch get, preserve order
  List(pred, opts) → page  match → sort → cursor → clone the page
  All(pred, less) → clones every match in one pass, sorted once (nil less = listing order)
  Delete(id)               remove by ID
```

- Entities are **cloned** on writing and on read — no shared mutable state
- Long scans check `ctx.Done()` every 1000 iterations
- `List` sorts the stored values and clones only the page it returns, all under
  one read lock
