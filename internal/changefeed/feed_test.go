package changefeed

import (
	"context"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// waiting returns how many waiters wait for key in f.
func waiting(f *Feed, key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if g := f.keys[key]; g != nil {
		return g.waiters
	}
	return 0
}

// waitUntil fails t unless cond holds within five seconds.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 5s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestFeedWakesWaitersOfTheKeyOnly starts eight waiters of the revision key of
// agent a and eight of agent b, then notifies other keys, the log key of a
// among them, which wake nobody, then the revision key of a: its eight waiters
// all wake, and those of b wait on until their context ends.
func TestFeedWakesWaitersOfTheKeyOnly(t *testing.T) {
	const n = 8
	f := New()
	a, b := RevKey("a"), RevKey("b")
	ctxB, cancelB := context.WithCancel(t.Context())
	defer cancelB()
	wokeA, wokeB := make(chan bool, n), make(chan bool, n)
	for range n {
		go func() { wokeA <- f.Wait(t.Context(), a, time.Minute) }()
		go func() { wokeB <- f.Wait(ctxB, b, time.Minute) }()
	}
	waitUntil(t, "every waiter waiting", func() bool { return waiting(f, a) == n && waiting(f, b) == n })

	f.Notify(LogsKey("a"), RevKey("c"))
	if got := waiting(f, a); got != n {
		t.Fatalf("%d waiters of %s wait after a Notify of other keys, want %d", got, a, n)
	}
	f.Notify(a)
	for i := range n {
		select {
		case woke := <-wokeA:
			if !woke {
				t.Fatalf("a waiter of %s: Wait = false after a Notify of its key", a)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%d of the %d waiters of %s did not wake within 5s of a Notify of their key", n-i, n, a)
		}
	}
	if got := waiting(f, b); got != n {
		t.Fatalf("%d waiters of %s wait after a Notify of %s, want %d", got, b, a, n)
	}
	select {
	case <-wokeB:
		t.Fatalf("a waiter of %s returned on a Notify of %s", b, a)
	default:
	}

	cancelB()
	for range n {
		select {
		case woke := <-wokeB:
			if woke {
				t.Fatalf("a waiter of %s whose context ended: Wait = true, want false", b)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("a waiter of %s did not return within 5s of its context's end", b)
		}
	}
}

// TestFeedWaitTimesOut checks that Wait returns false once its time is up, or
// at once for a context that ended, with no Notify of its key since it began: a
// Notify just before it does not count. A hundred waiters that time out leave
// no goroutine and no key behind.
func TestFeedWaitTimesOut(t *testing.T) {
	f := New()
	key := LogsKey("a")

	start := time.Now()
	if f.Wait(t.Context(), key, 50*time.Millisecond) {
		t.Fatal("Wait = true without a Notify")
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Fatalf("Wait returned after %s, before its 50ms were up", elapsed)
	}

	f.Notify(key)
	if f.Wait(t.Context(), key, 50*time.Millisecond) {
		t.Fatal("Wait = true for a Notify before it began")
	}

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	start = time.Now()
	if f.Wait(ended, key, time.Minute) {
		t.Fatal("Wait = true for a context that ended")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Wait on a context that ended returned after %s", elapsed)
	}

	before := runtime.NumGoroutine()
	const n = 100
	done := make(chan bool, n)
	for i := range n {
		go func() { done <- f.Wait(t.Context(), RevKey(strconv.Itoa(i%10)), 20*time.Millisecond) }()
	}
	for range n {
		if <-done {
			t.Fatal("a waiter that timed out: Wait = true")
		}
	}
	waitUntil(t, "the goroutines of the waiters that timed out ending", func() bool { return runtime.NumGoroutine() <= before })
	f.mu.Lock()
	left := len(f.keys)
	f.mu.Unlock()
	if left != 0 {
		t.Fatalf("the waiters that timed out left %d keys behind", left)
	}
}

// TestFeedWatchSeesNotifyBeforeWait watches a key, as a waiter does before it
// reads the store, and notifies the key before the watch waits: its Wait
// returns true at once. A Notify of another key in between does not count. A
// watch waits once: a second Wait returns false at once, and the key is gone.
func TestFeedWatchSeesNotifyBeforeWait(t *testing.T) {
	f := New()
	key := RevKey("a")

	other := f.Watch(key)
	f.Notify(LogsKey("a"))
	if other.Wait(t.Context(), 50*time.Millisecond) {
		t.Fatal("Wait = true for a Notify of another key between Watch and Wait")
	}

	w := f.Watch(key)
	f.Notify(key)
	start := time.Now()
	if !w.Wait(t.Context(), 5*time.Second) {
		t.Fatal("Wait = false for a Notify between Watch and Wait")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Wait returned %s after it began for a Notify that came before, want at once", elapsed)
	}
	start = time.Now()
	if w.Wait(t.Context(), 5*time.Second) {
		t.Fatal("a second Wait of a watch = true")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("a second Wait of a watch returned after %s, want at once", elapsed)
	}
	f.mu.Lock()
	left := len(f.keys)
	f.mu.Unlock()
	if left != 0 {
		t.Fatalf("the watches that waited left %d keys behind", left)
	}
}

// TestFeedWatchStopLeavesNothing stops a watch of a key twice, without a Wait,
// while another watch of the key goes on: the second Stop changes nothing, and
// the other watch still wakes on a Notify. A watch stopped without a Wait
// leaves no key and no goroutine behind, and its Wait returns false at once.
func TestFeedWatchStopLeavesNothing(t *testing.T) {
	f := New()
	key := RevKey("a")
	before := runtime.NumGoroutine()

	a, b := f.Watch(key), f.Watch(key)
	if got := waiting(f, key); got != 2 {
		t.Fatalf("%d watches of %s, want 2", got, key)
	}
	a.Stop()
	a.Stop()
	if got := waiting(f, key); got != 1 {
		t.Fatalf("%d watches of %s once one stopped twice, want 1", got, key)
	}
	f.Notify(key)
	if !b.Wait(t.Context(), 5*time.Second) {
		t.Fatal("the watch that goes on: Wait = false after a Notify of its key")
	}

	c := f.Watch(key)
	c.Stop()
	c.Stop()
	start := time.Now()
	if c.Wait(t.Context(), 5*time.Second) {
		t.Fatal("Wait of a stopped watch = true")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Wait of a stopped watch returned after %s, want at once", elapsed)
	}
	f.mu.Lock()
	left := len(f.keys)
	f.mu.Unlock()
	if left != 0 {
		t.Fatalf("the stopped watches left %d keys behind", left)
	}
	if now := runtime.NumGoroutine(); now > before {
		t.Fatalf("%d goroutines once the watches stopped, %d before them", now, before)
	}
}
