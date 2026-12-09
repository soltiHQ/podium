package lifecycle

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// An agent that waits out every poll, and polls again at once, is silent for a
// poll's wait between two heartbeats: DefaultHeartbeat times InactiveMultiplier,
// each with its default when zero, must leave that wait and 5 s more, or every
// such agent turns inactive. The refusal names both settings and the heartbeat
// that would do at the multiplier.
func TestCheckPollWait(t *testing.T) {
	const wait = 25 * time.Second
	for _, tc := range []struct {
		name string
		cfg  Config
		ok   bool
		says string
	}{
		{"the defaults", Config{}, true, ""},
		{"15s, twice", Config{DefaultHeartbeat: 15 * time.Second}, true, ""},
		{"14s, twice", Config{DefaultHeartbeat: 14 * time.Second}, false, "default_heartbeat 14s × inactive_multiplier 2 is 28s"},
		{"10s, three times", Config{DefaultHeartbeat: 10 * time.Second, InactiveMultiplier: 3}, true, ""},
		{"9s, three times", Config{DefaultHeartbeat: 9 * time.Second, InactiveMultiplier: 3}, false, "set default_heartbeat to 10s or more"},
		{"the default heartbeat, once", Config{InactiveMultiplier: 1}, true, ""},
		{"20s, once", Config{DefaultHeartbeat: 20 * time.Second, InactiveMultiplier: 1}, false, "set default_heartbeat to 30s or more"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.CheckPollWait(wait)
			if tc.ok {
				if err != nil {
					t.Fatalf("CheckPollWait(%s) = %v, want nil", wait, err)
				}
				return
			}
			if !errors.Is(err, ErrHeartbeatBelowPoll) || !strings.Contains(err.Error(), tc.says) || !strings.Contains(err.Error(), "a poll waits up to 25s") {
				t.Fatalf("CheckPollWait(%s) = %v, want ErrHeartbeatBelowPoll saying %q and the poll's wait", wait, err, tc.says)
			}
		})
	}
}
