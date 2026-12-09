// Package changefeed tells the waiters of a key in this process that the store
// committed a change under it: the revision of an agent (RevKey), or task log
// records of an agent (LogsKey). A notification is a hint, never the data: a
// waiter reads the store again once woken, and at least every Recheck, since a
// notification can be lost, as the database mode's NOTIFY is with the
// listener's connection.
//
// A waiter watches the key before it reads the store, so that the notification
// of a change committed after the read wakes it, even one that comes before it
// waits:
//
//	for ctx.Err() == nil {
//		w := feed.Watch(changefeed.RevKey(agentID))
//		if read() != known {
//			w.Stop()
//			break
//		}
//		w.Wait(ctx, changefeed.Recheck)
//	}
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

// Feed wakes the watches of a key when the key is notified. It holds a key only
// while it is watched. Use New.
type Feed struct {
	mu   sync.Mutex
	keys map[string]*generation
}

// generation is the wait for the next Notify of a key: ch closes then. waiters
// counts the watches that joined it, so that the last one to end drops the key.
type generation struct {
	ch      chan struct{}
	waiters int
}

// New returns a feed without watches.
func New() *Feed { return &Feed{keys: make(map[string]*generation)} }

// Notify wakes every watch of each of keys. A key without watches costs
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

// Wait is Watch(key).Wait(ctx, d): it sees only a Notify of key that comes
// after it began. A waiter that reads the store first watches before the read
// instead (Watch).
func (f *Feed) Wait(ctx context.Context, key string, d time.Duration) bool {
	return f.Watch(key).Wait(ctx, d)
}

// Watch is a watch of a key of a Feed: a Notify of the key after Watch returned
// wakes its Wait, whenever Wait runs. It waits once: Wait or Stop ends it. A
// Watch belongs to one goroutine.
type Watch struct {
	f   *Feed
	key string
	// g is the generation the watch joined, nil once the watch ended.
	g *generation
}

// Watch joins the watches of key at once and returns the watch, which Wait or
// Stop ends.
func (f *Feed) Watch(key string) *Watch {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.keys[key]
	if !ok {
		g = &generation{ch: make(chan struct{})}
		f.keys[key] = g
	}
	g.waiters++
	return &Watch{f: f, key: key, g: g}
}

// Wait waits up to d for a Notify of the key since Watch, and reports whether
// one came: true at once for one that came already, false once d passed or ctx
// ended. It ends the watch: a Wait after Wait or Stop returns false at once. It
// starts no goroutine.
func (w *Watch) Wait(ctx context.Context, d time.Duration) bool {
	if w.g == nil {
		return false
	}
	defer w.Stop()
	select {
	case <-w.g.ch:
		return true
	default:
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-w.g.ch:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

// Stop ends the watch, unless it ended: the feed drops the key once no watch
// of it is left. It is idempotent.
func (w *Watch) Stop() {
	if w.g == nil {
		return
	}
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	if w.g.waiters--; w.g.waiters == 0 && w.f.keys[w.key] == w.g {
		delete(w.f.keys, w.key)
	}
	w.g = nil
}
