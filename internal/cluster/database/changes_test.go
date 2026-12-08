package database

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/changefeed"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/sqlstore"
	"github.com/soltiHQ/control-plane/internal/storage/sqlstore/pgtest"
)

// The tests of the change listener run on Postgres, each on a database of its
// own from pgtest, and skip without one. They write through a store of
// sqlstore, which notifies the keys of its writes in their transactions.

// changeNode is the change listener of a replica, running, with its feed and
// its log lines.
type changeNode struct {
	feed *changefeed.Feed
	logs *logBuffer
	// stop ends the listener's Run and waits for it; the test's end stops it
	// too.
	stop func()
}

// startChangeNode runs a change listener on the database at databaseURL, with a
// feed of its own, until its stop or the test's end.
func startChangeNode(t *testing.T, databaseURL string) *changeNode {
	t.Helper()
	n := &changeNode{feed: changefeed.New(), logs: &logBuffer{}}
	l := NewChangeListener(databaseURL, n.feed, zerolog.New(n.logs))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
	}()
	n.stop = sync.OnceFunc(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the change listener did not stop within 10s of its context's end")
		}
	})
	t.Cleanup(n.stop)
	return n
}

// changeSessions returns the pids of the sessions on the test's database that
// name themselves as a change listener; when listening, only those whose last
// statement, done, is the LISTEN.
func changeSessions(t *testing.T, admin *sql.DB, listening bool) []int64 {
	t.Helper()
	query := `SELECT pid FROM pg_stat_activity WHERE datname = current_database() AND application_name = $1`
	if listening {
		query += ` AND state = 'idle' AND query LIKE 'LISTEN %'`
	}
	rows, err := admin.QueryContext(t.Context(), query, changesListenerName)
	if err != nil {
		t.Fatalf("read the change listeners' sessions: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var pids []int64
	for rows.Next() {
		var pid int64
		if err := rows.Scan(&pid); err != nil {
			t.Fatalf("read a change listener's session: %v", err)
		}
		pids = append(pids, pid)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the change listeners' sessions: %v", err)
	}
	return pids
}

// changeStore opens a store, its database's only writer, on a pool of its own
// on the database at databaseURL.
func changeStore(t *testing.T, databaseURL string) *sqlstore.Store {
	t.Helper()
	s, err := sqlstore.Open(t.Context(), sqlstore.Options{Primary: pgtest.Open(t, databaseURL), Dialect: sqlstore.Postgres{}})
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	return s
}

// revisedAgent returns the agent id at revision.
func revisedAgent(t *testing.T, id string, revision uint64) *model.Agent {
	t.Helper()
	a, err := model.NewAgent(id, "agent-"+id)
	if err != nil {
		t.Fatal(err)
	}
	a.SetRevision(revision)
	return a
}

// logLine returns a line of output of a task of the agent agentID, with the ID
// id.
func logLine(t *testing.T, id uint64, agentID string) *model.LogRecord {
	t.Helper()
	r, err := model.NewLogRecord(model.LogRecordParams{
		ID: id, AgentID: agentID, TaskName: "task", TaskUID: "uid", Kind: model.LogChunk,
		Line: []byte("line"), ReceivedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// wake is what a waiter of a feed got: whether a Notify woke it, and when its
// Wait returned.
type wake struct {
	who  string
	woke bool
	at   time.Time
}

// waitOn watches key on feed, and waits on the watch, up to within, in a
// goroutine of its own: a Notify of key from the call on wakes it. Its wake
// comes on woken.
func waitOn(feed *changefeed.Feed, who, key string, within time.Duration, woken chan<- wake) {
	w := feed.Watch(key)
	go func() {
		woke := w.Wait(context.Background(), within)
		woken <- wake{who: who + " " + key, woke: woke, at: time.Now()}
	}()
}

// TestDatabaseNotifyWakesOtherReplica runs the change listeners of two replicas
// on one database, each with a feed of its own, and writes an agent and log
// records of it in one transaction of a store on the database: the waiters of
// both keys on both feeds, watching before the write, wake within a second of
// it.
func TestDatabaseNotifyWakesOtherReplica(t *testing.T) {
	databaseURL, admin := migratedDatabase(t)
	nodes := map[string]*changeNode{"a": startChangeNode(t, databaseURL), "b": startChangeNode(t, databaseURL)}
	waitFor(t, eventsWithin, "both change listeners listening", func() bool { return len(changeSessions(t, admin, true)) == 2 })
	store := changeStore(t, databaseURL)
	ctx := t.Context()

	keys := []string{changefeed.RevKey("a1"), changefeed.LogsKey("a1")}
	woken := make(chan wake, len(nodes)*len(keys))
	for name, n := range nodes {
		for _, key := range keys {
			waitOn(n.feed, "replica "+name+":", key, 10*time.Second, woken)
		}
	}
	start := time.Now()
	err := store.WithTx(ctx, func(tx storage.Storage) error {
		if err := tx.UpsertAgent(ctx, revisedAgent(t, "a1", 1)); err != nil {
			return err
		}
		return tx.AppendLogRecords(ctx, []*model.LogRecord{logLine(t, 1, "a1"), logLine(t, 2, "a1")})
	})
	if err != nil {
		t.Fatalf("the write: %v", err)
	}
	for range cap(woken) {
		switch w := <-woken; {
		case !w.woke:
			t.Errorf("the waiter of %s did not wake within 10s of the write", w.who)
		case w.at.Sub(start) >= time.Second:
			t.Errorf("the waiter of %s woke %s after the write began, want within a second", w.who, w.at.Sub(start))
		}
	}
}

// TestDatabaseWaiterRecheckWithoutNotify stops the change listener of a replica,
// so that no notification reaches its feed, as when a NOTIFY is lost with the
// listener's connection, then raises an agent's revision through a store on the
// database. A waiter that watches the agent's key, reads the revision and,
// while it is the one it had, waits on the watch at most changefeed.Recheck, as
// a Poll does, sees the new revision once a wait runs out, no later than
// Recheck and a second after the write, though no wait was woken (Review Focus
// 4).
func TestDatabaseWaiterRecheckWithoutNotify(t *testing.T) {
	databaseURL, admin := migratedDatabase(t)
	n := startChangeNode(t, databaseURL)
	waitFor(t, eventsWithin, "the change listener listening", func() bool { return len(changeSessions(t, admin, true)) == 1 })
	store := changeStore(t, databaseURL)
	ctx := t.Context()
	if err := store.UpsertAgent(ctx, revisedAgent(t, "a1", 1)); err != nil {
		t.Fatalf("write the agent at revision 1: %v", err)
	}
	n.stop()
	waitFor(t, eventsWithin, "the stopped change listener's session ending", func() bool { return len(changeSessions(t, admin, false)) == 0 })

	type seen struct {
		revision uint64
		at       time.Time
		woken    []bool
		err      error
	}
	result := make(chan seen, 1)
	waiting := make(chan struct{})
	startedWaiting := sync.OnceFunc(func() { close(waiting) })
	go func() {
		var woken []bool
		for {
			w := n.feed.Watch(changefeed.RevKey("a1"))
			a, err := store.GetAgent(ctx, "a1")
			switch {
			case err != nil:
				w.Stop()
				result <- seen{err: err}
				return
			case a.Revision() > 1:
				w.Stop()
				result <- seen{revision: a.Revision(), at: time.Now(), woken: woken}
				return
			}
			startedWaiting()
			woken = append(woken, w.Wait(ctx, changefeed.Recheck))
		}
	}()
	<-waiting
	start := time.Now()
	if err := store.UpsertAgent(ctx, revisedAgent(t, "a1", 2)); err != nil {
		t.Fatalf("write the agent at revision 2: %v", err)
	}

	var s seen
	select {
	case s = <-result:
	case <-time.After(changefeed.Recheck + 10*time.Second):
		t.Fatalf("the waiter did not see the new revision within %s of the write", changefeed.Recheck+10*time.Second)
	}
	if s.err != nil {
		t.Fatalf("the waiter's read: %v", s.err)
	}
	if s.revision != 2 {
		t.Fatalf("the waiter saw revision %d, want 2", s.revision)
	}
	if elapsed, limit := s.at.Sub(start), changefeed.Recheck+time.Second; elapsed > limit {
		t.Errorf("the waiter saw the new revision %s after the write, want within %s", elapsed, limit)
	}
	for i, woke := range s.woken {
		if woke {
			t.Errorf("wait %d of the waiter was woken, though the listener was stopped", i+1)
		}
	}
}

// TestChangeListenerReconnects ends the session of a change listener: the
// listener logs the failure, without the URL, its host or password, listens
// again on a new session after its backoff, and a write after that wakes its
// feed.
func TestChangeListenerReconnects(t *testing.T) {
	databaseURL, admin := migratedDatabase(t)
	n := startChangeNode(t, databaseURL)
	var first []int64
	waitFor(t, eventsWithin, "the change listener listening", func() bool {
		first = changeSessions(t, admin, true)
		return len(first) == 1
	})
	if _, err := admin.ExecContext(t.Context(), `SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity
 WHERE datname = current_database() AND application_name = $1`, changesListenerName); err != nil {
		t.Fatalf("end the change listener's session: %v", err)
	}
	waitFor(t, eventsWithin, "the change listener listening again, on a new session", func() bool {
		pids := changeSessions(t, admin, true)
		return len(pids) == 1 && pids[0] != first[0]
	})

	store := changeStore(t, databaseURL)
	woken := make(chan wake, 1)
	waitOn(n.feed, "the listener's feed:", changefeed.RevKey("a1"), 10*time.Second, woken)
	if err := store.UpsertAgent(t.Context(), revisedAgent(t, "a1", 1)); err != nil {
		t.Fatalf("the write: %v", err)
	}
	if w := <-woken; !w.woke {
		t.Fatal("the feed did not wake on a write once the listener listened again")
	}
	logs := n.logs.String()
	if !strings.Contains(logs, "the change listener failed") {
		t.Error("the listener's failure was not logged")
	}
	checkNoSecrets(t, "the listener's log lines", logs)
}
