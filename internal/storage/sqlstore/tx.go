package sqlstore

import (
	"context"
	"database/sql"
	"strings"
	"unicode/utf8"

	"github.com/soltiHQ/control-plane/internal/storage"
)

// ChangesChannel is the channel a write transaction notifies the keys of its
// changes on (notifyChange), and the change listener of every replica of the
// database mode listens on.
const ChangesChannel = "podium_changes"

// notifyChangeSQL notifies ChangesChannel with a key.
const notifyChangeSQL = "SELECT pg_notify('" + ChangesChannel + "', ?)"

// handle is a write transaction as its callback sees it: every read and write
// of the callback runs on tx, on the primary, and a transaction the callback
// opens is this one. It is the storage.Storage the callback of WithTx gets.
type handle struct {
	writer
	store *Store
	tx    *sql.Tx
}

// transact runs fn in a write transaction of its own: WithTx's, or the one a
// write method called outside WithTx runs in. It waits for the store's gate,
// honouring ctx; begins the transaction on the primary at READ COMMITTED; has
// the fence check it, returning a refusal unchanged with fn never run; runs fn
// once; and commits unless fn failed or ctx is done by then, which roll the
// transaction back. fn's error comes back unchanged.
//
// fn must use the handle, never the store: a write of the store would wait for
// the gate fn holds until ctx is done. A caller that wraps its own callback in
// fn, as WithTx does, checks that callback for nil first.
func (s *Store) transact(ctx context.Context, fn func(h *handle) error) error {
	if fn == nil {
		return storage.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.gate }()

	tx, err := s.primary.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return s.fail(ctx, err)
	}
	ended := false
	defer func() {
		if !ended {
			_ = tx.Rollback()
		}
	}()
	if err := s.fence.Check(ctx, tx); err != nil {
		return err
	}
	h := &handle{writer: writer{reader: reader{d: s.dialect, q: tx}, notified: make(map[string]struct{})}, store: s, tx: tx}
	if err := fn(h); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ended = true
	if err := tx.Commit(); err != nil {
		return s.fail(ctx, err)
	}
	return nil
}

// transact runs fn in the transaction h is: a transaction inside a transaction
// is the outer one, without a savepoint, so fn's error rolls nothing back by
// itself, and the fence, which checked the outer one, does not check it again.
func (h *handle) transact(ctx context.Context, fn func(h *handle) error) error {
	if fn == nil {
		return storage.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(h)
}

// WithTx runs fn in a write transaction, with the handle that reads and writes
// it: the storage.Storage of fn. A nested WithTx on the handle runs in the same
// transaction.
func (s *Store) WithTx(ctx context.Context, fn func(tx storage.Storage) error) error {
	if fn == nil {
		return storage.ErrInvalidArgument
	}
	return s.transact(ctx, func(h *handle) error { return fn(h) })
}

// WithTx runs fn in the transaction h is, without a savepoint.
func (h *handle) WithTx(ctx context.Context, fn func(tx storage.Storage) error) error {
	if fn == nil {
		return storage.ErrInvalidArgument
	}
	return h.transact(ctx, func(h *handle) error { return fn(h) })
}

// write runs fn, a write method of a writer, as a write transaction of its own:
// the form every write method of the store takes outside WithTx.
func (s *Store) write(ctx context.Context, fn func(w *writer) error) error {
	return s.transact(ctx, func(h *handle) error { return fn(&h.writer) })
}

// notifyChange notifies key on ChangesChannel, each key once per transaction:
// Postgres delivers the notification to the listeners once the transaction
// commits, and drops it when the transaction rolls back. A key that a
// notification cannot carry, one with a NUL or not UTF-8, is not sent, so that
// the statement cannot fail the transaction; its waiters read the store again
// on their own (changefeed.Recheck). A key stays far below the 8000 bytes of a
// payload: the IDs the store writes are maxKeyBytes at most.
func (w *writer) notifyChange(ctx context.Context, key string) error {
	if _, ok := w.notified[key]; ok || strings.IndexByte(key, 0) >= 0 || !utf8.ValidString(key) {
		return nil
	}
	if _, err := w.exec(ctx, notifyChangeSQL, key); err != nil {
		return err
	}
	w.notified[key] = struct{}{}
	return nil
}
