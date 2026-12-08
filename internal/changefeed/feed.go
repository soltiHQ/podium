// Package changefeed tells the waiters of a key in this process that the store
// committed a change under it: the revision of an agent (RevKey), or task log
// records of an agent (LogsKey). A notification is a hint, never the data: a
// waiter reads the store again once woken, and at least every Recheck, since a
// notification can be lost, as the database mode's NOTIFY is with the
// listener's connection.
package changefeed

import (
	"context"
	"sync"
	"time"
)

// Recheck is the longest a waiter waits before it reads the store again
// without a notification.
const Recheck = 5 * time.Second

// RevKey is the key of the revision of the agent agentID, which the store
// notifies as it writes the agent's row.
func RevKey(agentID string) string { return "rev:" + agentID }

// LogsKey is the key of the task log records of the agent agentID, which the
// store notifies as it appends records of the agent.
func LogsKey(agentID string) string { return "logs:" + agentID }

// Feed wakes the waiters of a key when the key is notified. It holds a key only
// while it has waiters. Use New.
type Feed struct {
	mu   sync.Mutex
	keys map[string]*generation
}

// generation is the wait for the next Notify of a key: ch closes then. waiters
// counts the waits on it, so that the last one that gives up drops the key.
type generation struct {
	ch      chan struct{}
	waiters int
}

// New returns a feed without waiters.
func New() *Feed { return &Feed{keys: make(map[string]*generation)} }

// Notify wakes every waiter of each of keys. A key without waiters costs
// nothing. It never blocks.
func (f *Feed) Notify(keys ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, key := range keys {
		if g, ok := f.keys[key]; ok {
			close(g.ch)
			delete(f.keys, key)
		}
	}
}

// Wait waits up to d for a Notify of key after it began, and reports whether
// one came: false once d passed or ctx ended. It starts no goroutine.
func (f *Feed) Wait(ctx context.Context, key string, d time.Duration) bool {
	f.mu.Lock()
	g, ok := f.keys[key]
	if !ok {
		g = &generation{ch: make(chan struct{})}
		f.keys[key] = g
	}
	g.waiters++
	f.mu.Unlock()

	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-g.ch:
		return true
	case <-timer.C:
	case <-ctx.Done():
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if g.waiters--; g.waiters == 0 && f.keys[key] == g {
		delete(f.keys, key)
	}
	return false
}
