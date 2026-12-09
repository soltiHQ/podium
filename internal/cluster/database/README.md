# Package database

Package database elects podium's leader through the database, for the `database`
mode, whose replicas hold no state: a lease that one replica holds at a time, a
fence on every write transaction of the store, and a registry of the replicas.
`Leadership` is the mode's `cluster.Leadership`, `cluster.Membership` and
`sqlstore.Fence`: what the HTTP and gRPC forwarding, the trust of a forwarding
replica's `X-Forwarded-For` and the shared-settings check take, as they take
raft's, and the fence the store is built with. `New` builds it from `Options`;
`Run` takes part in the election until its context ends. `New` refuses a missing
pool, the primary's pool as the lease's (writers would starve the lease), an
empty replica ID or one a text column cannot hold, a negative lease or one under
`cluster.MinDatabaseLease` (60 ms), and an advertise address that
`cluster.CheckAdvertiseAddr` refuses: the configuration checks
`cluster.database.advertise_addr` and the lease with the same rules, which live
in `internal/cluster`, as this package imports it. `internal/app` wires it
(`buildDatabase`): see "Database mode" in `internal/app/README.md`.

The package also shares the event hub's events between the replicas:
`EventTransport` is the mode's `event.Writer`, through the table
`podium_events`, and `NewPostgresWaker` the `LISTEN` that wakes it (see
"Events"); and it hands every replica the keys of the store's commits:
`ChangeListener`, the `LISTEN` on `podium_changes` that tells the change feed
(see "Changes").

## Package map

```text
database/
├── leadership.go   Options, New, Leadership: AmLeader, CurrentLeader, WhenLeader,
│                   Run; the terms and the step-down; the package doc
├── lease.go        the lease's statements: take, renew, release, the followers'
│                   read; the session's statement timeout and isolation
├── fence.go        Check, the fence of the store's write transactions
├── registry.go     the replica registry: the heartbeat, Members, the pruning
├── stopped.go      CheckStopped, whether a replica runs: the guard of podium
│                   drop-schema
├── events.go       EventTransport, the event.Writer through podium_events: the
│                   queue, the writer, the reader, the pruning; Waker and
│                   NewPostgresWaker, the LISTEN that wakes it
└── changes.go      ChangeListener, the LISTEN on podium_changes that hands the
                    keys of the store's commits to the replica's change feed
```

## The lease

`podium_leader` holds one row: its `epoch`, its `holder` (a replica's ID), the
`address` the others forward writes to (the holder's advertise address), and
`expires_at`, in the database's clock, so that the replicas' clocks never
compare.

- A replica takes the row when it is free (no row, or a released one) or
  expired, in one statement that raises the epoch, also when this replica held
  it last: a CTE locks the row `FOR UPDATE`, which waits for the old leader's
  writes in flight (see "The fence"), then an
  `INSERT … ON CONFLICT DO UPDATE … WHERE expires_at <= clock_timestamp()` whose
  row takes its epoch from the locked row, so that the lock is a value the
  statement stores, which no planner can drop. The server runs the statement
  within its statement timeout and commits it with no further round trip to the
  replica that sent it, so that no takeover holds the lock waiting on a replica,
  whatever becomes of it. The commit itself is outside the timeout: it can wait
  for the WAL's flush and, under synchronous replication, for the standby, the
  lock held meanwhile. The lease it takes starts once the lock is taken:
  `clock_timestamp()` is read after the wait, where `now()` would be the
  statement's start, before it. A row that another replica holds, unexpired, is
  left as it is, a row renewed while the takeover waited for the lock included
- The holder renews the row every third of the lease, an `UPDATE` of
  `expires_at` that matches its epoch and its ID. A renewal that changes no row
  finds the lease moved, and steps the replica down at once
- The holder steps down, `AmLeader` false, the contexts of `WhenLeader`
  cancelled and its writes refused, once no renewal has succeeded within two
  thirds of the lease, counted from the send of the last renewal that did, not
  from its answer: it stops a third of the lease before the row can expire,
  however long that renewal took. A renewal that answers after the step-down
  revives nothing
- The lease's statements run on a pool of their own on the primary
  (`Options.LeaseDB`, one connection), so that writers never starve them. Each
  runs under a `statement_timeout` the server enforces even on a statement that
  waits for a lock: a sixth of the lease, cut for a renewal to the time left
  before the step-down, so that none lands much after it (the server counts the
  timeout from the statement's arrival, so a renewal can still land up to one
  network delay after the step-down), and never under 10 ms. A context deadline
  a statement timeout later covers a server that does not answer
- The lease's statements run at `READ COMMITTED`, whatever the default isolation
  of the database or the role, set on the session with the statement timeout: a
  statement that waited for the row's lock reads the row's newest version once
  the lock is free, so a renewal that waited for a takeover finds the lease
  moved and steps down at once, and a takeover whose row a renewal changed while
  it waited finds the lease renewed and takes nothing. At `REPEATABLE READ` or
  `SERIALIZABLE` both would fail instead, as the row changed since they began
  (SQLSTATE 40001), each with a warning and a retry: the renewal's step-down
  comes a retry late
- When `Run`'s context ends, the replica steps down, which cancels its
  `WhenLeader` work first, waits a sixth of the lease at most for that work to
  return, then releases the row: `expires_at` becomes the database's now, epoch
  and holder kept, so that its writes stay fenced until another replica takes
  over. A planned restart, such as a rolling upgrade, so moves the leadership
  within a second instead of a lease. The app stops its leader-only runners, and
  waits for them up to its drain deadline (`server.shutdown_timeout`), before it
  ends `Run`'s context, so that the work has normally returned. Work that has
  not returned within that sixth of the lease, as runners that outlived the
  drain deadline, may still run: the row is not released then, and expires a
  lease after its last renewal, which only delays another replica's takeover,
  and the start of its leader-only work, until then; it does not stop the work
  that is stuck (a WARN, `the leader-only work has not ended`;
  `TestNoReleaseWhileLeaderWorkRuns`). The close of the pools waits for the
  queries in flight, so a runner stuck in a query can outlive the lease's
  expiry, until the shutdown's 30 s bound ends the process; until then it can
  overlap the new leader's work: its database writes stay fenced. The registry
  row is deleted either way
- `Options.Observer` is told of the lease's events, for the metrics: `Renewed`
  after each renewal that landed, `Lost` each time a term ends before `Run`'s
  end, at the step-down deadline or once a renewal or a write found the lease
  moved; the release at `Run`'s end is no loss. The app counts them in
  `podium_database_lease_renewals_total` and
  `podium_database_lease_losses_total`, and reads `AmLeader` for
  `podium_database_leader`

## The fence

`Check` runs at the start of each write transaction of the store, before its
first write:

- a replica that does not hold the lease is refused, without a statement
- the holder reads the row `SELECT epoch, holder … FOR KEY SHARE` and compares
  both with its own term's: the holder too, so that a database failover that
  brings an older row back cannot let two replicas pass with one epoch. A row
  that moved, a takeover this replica has not seen yet, or a missing one, is
  refused, and steps the replica down at once

Both refusals answer `cluster.ErrNotLeader`, with messages of their own
(`this replica does not hold the lease`, `the lease moved to another replica`):
the fence runs before the first write, so nothing was written, as raft answers
`ErrNotLeader` for a write whose term moved before it proposed it. The
transports answer it with 503, and HTTP adds the leader's address when one is
known.

The key-share lock holds the row until the transaction ends, against the
takeover alone:

- The renewals and the release change `expires_at` alone, an `UPDATE` that takes
  the row `FOR NO KEY UPDATE`, which the fence's lock does not hold: they never
  wait for a write in flight
- A takeover locks the row `FOR UPDATE` first, which waits for the writes in
  flight, each until its transaction ends, and a fence that starts while a
  takeover holds the row waits for it, then re-reads the row it left: an
  ex-leader that has not yet noticed cannot commit. A renewal does not queue
  behind a takeover that still waits for its lock, as long as no other update of
  the row is in flight, which podium never has: the holder runs its lease
  statements one at a time. The renewal lands, and the takeover, once the writes
  ended, finds the lease renewed and takes nothing
- **A statement that changes `epoch` or `holder` must lock the row with
  `SELECT … FOR UPDATE` first, in the same transaction.** The takeover's
  transaction is its statement's own, whose CTE takes that lock. An `UPDATE`
  without that lock is a no-key update: a fence neither waits for it nor
  re-reads the row after it. Postgres records an update made under that lock as
  a key update, which a key-share lock waits for, and the fence's statement then
  re-reads the row it left, as `READ COMMITTED` does after a lock's wait

What remains:

- A write transaction of any length keeps the leadership: the renewals land
  while it runs, and it commits at the epoch it began in
- A takeover waits for the old leader's writes in flight, each attempt under the
  statement timeout (a sixth of the lease) and retried, so a failover takes the
  lease plus the time those writes take to end
- A transaction that a leader cut off mid-transaction left open holds the
  takeover until the server ends it: at once when the server sees the connection
  closed. Otherwise the server notices only that the client it waits for has
  vanished: with the Linux keepalive defaults, after about 2 h 11 min. The
  server's `tcp_keepalives_*` and `tcp_user_timeout`, or
  `idle_in_transaction_session_timeout` on podium's role, shorten that; podium
  sets none of them

## Followers

A replica that does not hold the lease reads the row every second, on the
lease's pool, and answers `CurrentLeader` from what it read: the holder's
address while that lease lasts by the time the read gave, `""` once it ended,
for a released or expired row, and for this replica's own row after its
step-down. It takes the lease when it reads it free or expired, and looks again
at the expiry it read (and a hundredth of the lease), so that it takes an
expired lease at once rather than at its next read. The holder answers its own
advertise address. `Leader` answers the same holder with its replica ID, and
`WatchLeader` wakes a watcher, without blocking, at each change of it: when a
follower reads another holder, or none, and when this replica takes the lease or
steps down.

## The registry

Each replica heartbeats its row of `podium_replicas` every second: its ID, its
advertise address, the digests of the settings every replica must share
(`cluster.SharedSettings.Digests`, the four groups in order, 128 bytes), and
`last_seen` in the database's clock. The heartbeat reads the replicas seen
within three heartbeats, which `Members` answers, each as a `cluster.Peer` of
its ID and advertise address, by ID. A call reads nothing: it filters the last
list by the time each replica was seen, so that a replica drops out three
heartbeats after its last whether or not the heartbeats that follow succeed. The
replica itself is among its members while its own heartbeats succeed.

When `Run`'s context ends, a replica deletes its row. The leader prunes, every
minute, the rows unseen for an hour, of replicas that stopped without deleting
theirs.

`Digests` reads a replica's digests from its row, by its ID: the shared-settings
check of the app (`raftpkg.NewConfigCheck`, the runner `config-check`) reads the
leader's, the replica `Leader` names, at each change of leader that
`WatchLeader` reports, and compares them with this replica's own, with raft's
handling of a mismatch (see "Configuration drift" in `internal/raft/README.md`).
A replica without a row is an error, which the check retries.

`CheckStopped` reads, through a transaction it is given, whether a replica runs
on the database: one that heartbeated its row within three heartbeats, as long
as `Members` keeps it, or a lease that has not expired, both by the database's
clock at the statement. It answers `ErrRunning`, naming how many replicas
heartbeated and whether the lease is held; a missing table holds no replica. A
replica that stops cleanly deletes its row and releases the lease, so it stops
running at once; one that crashed runs until its row is three heartbeats old and
its lease expired: a crashed follower three heartbeats after its last, a crashed
leader once its lease expires. It is the guard of `podium drop-schema`, which
`sqlstore.DropSchema` asks twice in its own transaction, under the lock on the
migrations: with the tables unlocked, then with every table of the schema
locked, so that nothing changes between the second answer and the drop. It sees
the replicas that run, not one that is starting and has not heartbeated yet:
only replicas that run keep a database from being dropped.

## Events

`EventTransport` is the mode's `event.Writer`: it shares the event hub's events
between the replicas through `podium_events`, so that the UI on every replica
sees what any replica sent. `NewEventTransport` builds it on the primary's pool,
with the dialect, a waker, the hub and the leadership; the app attaches it with
`hub.SetWriter` and runs it until its context ends (`Run`).

- `Notify` and `Record` queue the event. The transport's writer writes it as a
  row, and every replica applies it, through `ApplyLocalNotify` and
  `ApplyLocalRecord`, once it reads the row back: the writer's replica too,
  never at the call, so that each replica applies each event once, in the rows'
  order
- `DeleteIssues` removes the matching issues on its replica at the call and
  returns how many, as the handlers decide on that count, as on raft, then
  queues the deletion as a row, which every replica applies when it reads it.
  The writer's replica applies it again, in sequence, where it removes nothing
  more, unless an issue whose row came before the deletion's reached it after
  the call: that one goes, as on every other replica
- A row is a kind of podium's own (`notify`, `record`, `delete_issues`), never
  the event's, which `text` would refuse with a NUL, and a payload, the
  protojson of raft's op for the event (`event_notify`, `event_record`,
  `event_delete_issues`), in `bytea`. Its sequence comes from the table's
  identity, its `created_at` from the database's clock
- The queue holds 1024 events, and queueing never waits. An event that finds it
  full, or the transport stopped, or that does not encode (a string that is not
  UTF-8, which raft's encoding refuses too), never reaches the database: it is
  applied on its replica alone, as raft's `EventWriter` falls back, and counted
  (`Dropped`)
- The writer takes the queued events, 128 at most, and writes them in one
  transaction, one attempt within 5 s: the dialect's event lock (`EventLockSQL`,
  a transaction-level advisory lock for Postgres), a row per event, and the
  dialect's wake-up (`NotifySQL`, `NOTIFY "podium_events"`), which goes out with
  the commit. The lock makes the rows' sequence order their commit order, so
  that a reader that reads the rows after the last sequence it read never skips
  a row that committed after a later one; readers take no lock. A write that
  fails before `COMMIT` applies its events on its replica alone and counts them;
  one whose `COMMIT` fails may have written them, and leaves them to the reads.
  Nothing is retried
- Each replica reads the rows after the last sequence it read, in sequence: when
  its waker wakes it, after each write of its own, and on an interval, every 5 s
  with a waker, so that a listener that died without a word delays events that
  long, and every second without one. It starts after the newest row present
  when `Run` starts: the hub's history stays transient, as in the other modes,
  and the events queued before then are written once `Run` knows where it starts
- A row of an unknown kind, or whose payload does not decode as an event of its
  kind, is skipped and logged without its payload, and the reads go on past it:
  a newer release never stalls an older one during a rolling upgrade. The fields
  of a payload this release does not know are dropped
- The leader prunes, at the start of its term and every minute, the rows older
  than ten minutes by the database's clock, under `WhenLeader`. A replica that
  falls further behind than that misses what was pruned
- When `Run`'s context ends, the events still queued, and every event sent
  after, are applied on their replica alone and counted

The waker of Postgres, `NewPostgresWaker`, listens on `EventsChannel`
(`podium_events`) through a connection of its own, never one of the store's
pool, with `application_name` `podium-events`. Its `Wait` returns on a
notification, and on each connection, the first and every reconnect, as rows may
have come while it did not listen. A connection that fails or is lost is closed,
and the next `Wait` connects again after a pause: 100 ms after the first
failure, doubling up to 5 s. Its errors pass through `sqlstore.Postgres`'s
classification: a refused connection names its SQLSTATE and nothing else, and a
connection string that does not parse is an error of its own that never quotes
it.

`LISTEN` needs a direct connection to the primary, or a pooler in session mode:
PgBouncer in transaction mode delivers no notification, and every replica then
sees the others' events only on its reads every 5 s. A notification sent while a
listener reconnects is lost, and the reconnect's own read covers it.

## Changes

A write transaction of the store notifies, on `podium_changes`, the keys of what
it changed that a replica waits on: an agent's revision (`changefeed.RevKey`),
which its polls wait on, and its logs (`changefeed.LogsKey`), which the task log
streams wait on (see "Change notifications" in
`internal/storage/sqlstore/README.md`). `ChangeListener` hands them to the
change feed of its replica, so that the waiters of every replica wake on the
writes of any. `NewChangeListener` builds it on the primary's URL; it listens
through a connection of its own, never one of a pool, with `application_name`
`podium-changes`, and `Run` listens until its context ends. A connection that
fails or is lost is opened again after a pause, as the events waker's: 100 ms
after the first failure, doubling up to 5 s. What was notified meanwhile is
lost, and the waiters find it as they read the store again on their own, every 5
s (`changefeed.Recheck`). A failure logs a WARN, at most once a minute, that
names the SQLSTATE of a server's refusal at most, never the connection string.
As for the events, `LISTEN` needs a direct connection to the primary, or a
pooler in session mode.

## Timings

| What | When |
| -- | -- |
| the lease (`Options.Lease`) | 10 s when zero; 60 ms at least |
| a renewal | every third of the lease, after the send of the last |
| the step-down | two thirds of the lease after the send of the last renewal that succeeded |
| `Run`'s end, waiting for the `WhenLeader` work before the release | a sixth of the lease at most |
| a lease statement's timeout | a sixth of the lease, cut to the step-down for a renewal; 10 ms at least |
| a retry after a lease statement that failed | a twelfth of the lease; a follower, a second at most |
| a follower's read of the lease row | every second, and at the expiry it read |
| a heartbeat | every second |
| a member | seen within three heartbeats |
| the registry's pruning | by the leader, every minute, the rows unseen for an hour |
| the event queue | 1024 events |
| a write of events | 128 at most in one transaction, one attempt within 5 s |
| a read of events, a prune | within 5 s each |
| a read of events without a wake-up | every 5 s with a waker, every second without |
| a reconnect of the waker, or of the change listener | 100 ms after the first failure, doubling up to 5 s; the waker's connection and `LISTEN` within 5 s |
| the events' pruning | by the leader, every minute, the rows older than ten minutes |
| a log line of one kind of the transport's failures | once a minute at most |

## The failover window

- A leader that crashes, or loses the database, renews nothing: the row expires
  a lease after its last renewal, and another replica takes it about a hundredth
  of the lease after the expiry, at a raised epoch. A leader that lost the
  database stepped down a third of the lease before. Writes answer 503 from the
  crash, or the step-down, until the takeover: at most a lease after the last
  renewal that landed, 10 s by default, plus the time the old leader's writes in
  flight take to end (see "The fence")
- A leader that stops cleanly releases the row: another replica takes it at its
  next read, within a second
- A leader whose process pauses past its lease, and wakes once another replica
  took over: its step-down deadline has passed on its own clock, and a write the
  clock lets through finds the row moved, which the fence refuses, stepping the
  leader down

For a moment the old leader's `WhenLeader` work and the new one's may both run:
the fence refuses the old one's writes.

`TestDatabaseFailoverUnderLoad` (`internal/app`) checks the window of a leader
cut off the database, as a partition cuts it, while simulated agents have their
labels written through three replicas: the step-down within two thirds of the
lease of the cut, the first write answered through the new leader within the
lease and a third of it, and no write lost that was answered 204 (see
`internal/app/README.md`).

## WhenLeader

`WhenLeader` keeps raft's semantics: while the replica leads, it runs `fn` with
a context cancelled when the term ends, which the end of the term does before
anything else; after a term ends it waits for the next and runs `fn` again. An
`fn` that returns nil while the replica still leads runs again at once, without
raft's barrier, as the database holds every committed write: `fn` must return
only once its context ends. Only the caller's context, `Run`'s end, as raft's
shutdown, or an error of `fn` ends it.

## Logs and errors

Every line names the replica ID (`replica_id`) and its advertise address
(`advertise_addr`), and the epoch when one is in play; never a database URL or a
credential. The package adds no host of the database itself: the app's logger
carries the primary's host, port and database (`host`, `port`, `database`),
which podium logs in place of a URL. The first failure of a run of lease
statements, or of heartbeats, logs a WARN, the success that ends the run an
INFO; the takeover, the release and the pruning an INFO, a step-down a WARN.

Errors are classified by `sqlstore.Postgres`, as the store's are: an error names
the SQLSTATE at most, never a row, a statement's argument, `PgError.Detail` or a
connection string. The statements are Postgres's; a second engine brings its
own, and its dialect the events' lock and wake-up, or no wake-up, and the
transport then polls.

The events transport logs a failure, of a write, a read, the waker, a prune, an
event that never reached the database or a row it skipped, at WARN, once a
minute at most per kind, with `held_back`, how many lines of the kind it held
back since the last; a prune that deleted rows logs at DEBUG. No line carries an
event's payload, a statement's argument or a connection string.

## Tests

The tests take a database each from `pgtest` and skip while
`PODIUM_TEST_POSTGRES_URL` is unset, but for `TestNewValidatesOptions`, which
checks `New`'s refusals, the primary's pool as the lease's among them;
`task ci/golang/test/postgres` runs them against a Postgres container. Their
leases are seconds long, and they wait on conditions:

- `TestOneLeader`: one of two replicas leads, both know where, and its term
  holds across renewals past the two thirds of the lease the takeover alone
  gives
- `TestFailoverWithinLease`: the leader's lease pool closed between two
  renewals, the other leads within the lease, at a raised epoch, never both at
  once
- `TestExLeaderWriteFenced`: an ex-leader that has not seen the takeover writes
  nothing, and steps down at once
- `TestTakeoverWaitsForAFencedWrite`: a takeover waits for the write in flight,
  and the lease it takes lasts a full lease from the end of its wait
- `TestTakeoverYieldsToARenewalWhileItWaits`: the holder's renewal lands while a
  takeover waits for a fenced write, and the takeover then takes nothing
- `TestFenceWaitsForATakeoverInFlight`: a fence that starts while a takeover,
  the package's own statement left uncommitted, holds the row waits for it, then
  refuses the write as the lease moved, and steps the leader down
- `TestFencedWriteLongerThanTheLeaseKeepsTheLead`: a write that holds the
  fence's lock for three leases: the leader renews throughout, never steps down,
  and the write commits at its epoch
- `TestLeaseStatementsRunAtReadCommitted`,
  `TestRenewalWaitingForATakeoverStepsDownAtOnce`: on a database whose sessions
  start at `REPEATABLE READ`, a lease statement runs at `READ COMMITTED`, and a
  renewal that waited for a takeover in flight steps the leader down at once,
  with no statement failed
- `TestSameHolderNewEpoch`: a replica that takes the lease again raises the
  epoch, once the row expired
- `TestStepDownBeforeExpiry`: a slow renewal lands, then renewals stop landing:
  the leader steps down two thirds of the lease after that renewal's send, not
  its answer, before the row expires
- `TestReleaseOnStop`: a stopped leader releases the lease and deletes its row,
  and the other leads well within the lease
- `TestNoReleaseWhileLeaderWorkRuns`: a leader stopped while its `WhenLeader`
  work does not return leaves the lease to expire, and the other leads once it
  expired
- `TestMembersFromRegistry`, `TestRegistryPrunedByTheLeader`: the members, their
  digests, a crashed replica's drop-out, the pruning
- `TestDigestsFromRegistry`: `Digests` reads each replica's digests, and refuses
  a replica without a row
- `TestLeaseObserved`: the renewals counted, a step-down and a moved lease
  counted as losses, a clean stop not
- `TestLeaderWatched`: `Leader` and the wake-ups of `WatchLeader` as a follower
  reads the holder, and as it takes the lease once the holder stopped
- `TestFollowerWriteWithoutLeaderIs503`: a follower that knows no leader refuses
  a write, which HTTP answers 503 once no leader comes within the `Leader`
  middleware's handover wait
- `TestWhenLeaderRaftSemantics`: `fn` runs again at each acquisition, and while
  it returns early
- `TestCheckStopped`, `TestCheckStoppedWithAReplica`,
  `TestCheckStoppedReadsTheTransaction`: a replica seen within three heartbeats
  and an unexpired lease run, an older row, an expired lease, no row and no
  table do not; a running replica runs until it stops, then at once no longer;
  and the rows the transaction wrote count

The events transport's tests turn the reads on an interval off, or shorten them,
so that only the path under test can deliver an event:

- `TestEventsReachEveryReplica`: pulses and records from several goroutines on
  two transports at once reach both hubs through the wake-ups, each once, in the
  rows' order, each goroutine's in the order sent
- `TestEventsResumeAfterReconnect`: the events written while a listener's
  session is ended are applied once it reconnects, which alone wakes it
- `TestEventQueueBounded`: with the writes stalled by a lock, no call waits, the
  events past the queue are applied on their replica alone, counted and logged,
  and the queue is written in order once the lock goes
- `TestEventWritesSerialized`: a write waits for the event lock another
  transaction holds, and takes a sequence after that one's row
- `TestDeleteIssuesCountsLocally`: the count at the call, the deletion applied
  by the other replica, and again by its writer, in sequence
- `TestRunStartsAfterTheNewestRow`, `TestUnreadableRowsSkipped`: where the reads
  start, and the rows a replica cannot read
- `TestEventsPruned`: a follower's transport keeps the old rows, and prunes them
  by the database's clock once its replica leads
- `TestWakerErrorsNeverCarryURL`: a wrong password, a host that does not
  resolve, a closed port and a URL that does not parse fail the waker without
  its URL, user, host or password

The change listener's tests run it against a store on the database:

- `TestDatabaseNotifyWakesOtherReplica`: an agent and log records of it, written
  in one transaction, wake the waiters of both keys on the feeds of two replicas
  within a second
- `TestDatabaseWaiterRecheckWithoutNotify`: with the listener's connection
  ended, a waiter that waits at most `changefeed.Recheck`, as a poll does, sees
  a raised revision no later than that and a second after the write
- `TestChangeListenerReconnects`: a listener whose session ends logs it without
  the URL, listens again after its backoff, and wakes its feed on a later write
