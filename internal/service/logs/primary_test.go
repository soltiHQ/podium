package logs_test

import (
	"database/sql"
	"testing"

	"github.com/soltiHQ/control-plane/internal/service/logs"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/sqlstore"
	"github.com/soltiHQ/control-plane/internal/storage/sqlstore/pgtest"
)

// In database mode a tail reads the primary, whatever its context says: the
// GET of the live logs is marked read-only, but a tail reads again as the
// change feed tells of a commit, which a read replica may not hold yet; and so
// does the start of a tail, whose records the tail then reads. The replica here
// lags for good: it holds no record.
func TestDatabaseTailReadsThePrimary(t *testing.T) {
	ctx := t.Context()
	primary := pgtest.Open(t, pgtest.NewDatabase(t))
	replica := pgtest.Open(t, pgtest.NewDatabase(t))
	for _, db := range []*sql.DB{primary, replica} {
		if err := sqlstore.Migrate(ctx, db, sqlstore.Postgres{}); err != nil {
			t.Fatal(err)
		}
	}
	store, err := sqlstore.Open(ctx, sqlstore.Options{Primary: primary, Replica: replica, Dialect: sqlstore.Postgres{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.EnsureStoreMeta(ctx, store, epoch); err != nil {
		t.Fatal(err)
	}
	svc := resumed(t, store, logs.DefaultConfig(), newClock())
	if err := svc.Append(ctx, agentID, lines(t, 1, 1, 3, 2*kib)); err != nil {
		t.Fatal(err)
	}

	got, err := svc.Tail(storage.MarkReadOnly(ctx), agentID, taskUID, 0, 10)
	if err != nil || len(got) != 3 {
		t.Fatalf("Tail of a read-only context: %d records, %v; want the primary's 3", len(got), err)
	}
	// The start of a tail reads the primary too: a budget of two of the three
	// starts after the oldest.
	if after, err := svc.TailStart(storage.MarkReadOnly(ctx), agentID, taskUID, 2*got[0].Size()); err != nil || after != got[0].ID() {
		t.Fatalf("TailStart of a read-only context: %d, %v; want %d, from the primary's records", after, err, got[0].ID())
	}
}
