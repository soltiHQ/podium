package database

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"

	"github.com/soltiHQ/control-plane/internal/changefeed"
	"github.com/soltiHQ/control-plane/internal/storage/sqlstore"
)

// changesListenerName is the application_name of the change listener's
// connection, which names it in pg_stat_activity.
const changesListenerName = "podium-changes"

// errChangesURL is the error of a connection string that does not parse,
// which never names the string: it carries a password.
var errChangesURL = errors.New("database: the change listener's connection string does not parse")

// ChangeListener hands the keys that the store's write transactions notify on
// sqlstore.ChangesChannel to the change feed of its replica, so that the
// waiters of every replica wake on the writes of any. It listens on a
// connection of its own, not one of a pool, with application_name
// podium-changes: LISTEN needs a direct connection to the primary, or a pooler
// in session mode, as for the events waker. A connection that fails or is lost
// is opened again after a pause that grows with the failures in a row, as the
// events waker's: 100 ms after the first, doubling up to 5 s. What was notified
// meanwhile is lost, and the waiters find it as they read the store again on
// their own (changefeed.Recheck). A failure logs a WARN, at most once a minute,
// that names the SQLSTATE of a server's refusal at most, never the connection
// string.
type ChangeListener struct {
	connString string
	feed       *changefeed.Feed
	logger     zerolog.Logger
	// timeout is listenTimeout; backoffMin and backoffMax are reconnectMin and
	// reconnectMax.
	timeout, backoffMin, backoffMax time.Duration
	failLog                         logLimit
}

// NewChangeListener returns the listener that hands feed the keys notified on
// the database of connString, which Run connects to.
func NewChangeListener(connString string, feed *changefeed.Feed, logger zerolog.Logger) *ChangeListener {
	return &ChangeListener{
		connString: connString,
		feed:       feed,
		logger:     logger,
		timeout:    listenTimeout,
		backoffMin: reconnectMin,
		backoffMax: reconnectMax,
	}
}

// Run listens until ctx ends, and closes its connection then.
func (l *ChangeListener) Run(ctx context.Context) {
	var (
		conn     *pgx.Conn
		failures int
	)
	defer func() {
		if conn != nil {
			closeConn(conn)
		}
	}()
	for {
		if conn == nil {
			if !l.pause(ctx, failures) {
				return
			}
			c, err := l.connect(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				failures++
				l.warn(err)
				continue
			}
			conn, failures = c, 0
		}
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			closeConn(conn)
			conn = nil
			if ctx.Err() != nil {
				return
			}
			failures++
			l.warn(failed(ctx, err))
			continue
		}
		l.feed.Notify(n.Payload)
	}
}

// pause waits before a reconnect, after failures in a row: backoffMin after the
// first, doubling up to backoffMax; nothing before the first connection. It
// reports whether ctx is still live.
func (l *ChangeListener) pause(ctx context.Context, failures int) bool {
	if failures == 0 {
		return ctx.Err() == nil
	}
	d := l.backoffMax
	if shift := failures - 1; shift < 32 {
		d = min(l.backoffMin<<shift, l.backoffMax)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// connect opens the listener's connection and listens on
// sqlstore.ChangesChannel, within the timeout. Its errors pass through
// Postgres's classification, which names the SQLSTATE at most.
func (l *ChangeListener) connect(ctx context.Context) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(l.connString)
	if err != nil {
		return nil, errChangesURL
	}
	cfg.RuntimeParams["application_name"] = changesListenerName
	stmt, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(stmt, cfg)
	if err != nil {
		return nil, failed(ctx, err)
	}
	if _, err := conn.Exec(stmt, "LISTEN "+pgx.Identifier{sqlstore.ChangesChannel}.Sanitize()); err != nil {
		closeConn(conn)
		return nil, failed(ctx, err)
	}
	return conn, nil
}

// warn logs err at WARN, unless failLog holds the line back.
func (l *ChangeListener) warn(err error) {
	if ok, held := l.failLog.allow(eventsLogEvery); ok {
		l.logger.Warn().Err(err).Int("held_back", held).
			Msg("database: the change listener failed: reconnecting; the waiters read the store again every few seconds meanwhile")
	}
}
