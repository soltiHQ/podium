package lifecycle

import (
	"errors"
	"fmt"
	"time"
)

const (
	defaultTickInterval = 10 * time.Second
	defaultHeartbeat    = 30 * time.Second
	defaultDeleteAfter  = 24 * time.Hour

	defaultName           = "lifecycle"
	defaultMaxConcurrency = 4

	defaultInactiveMultiplier   = 2
	defaultDisconnectMultiplier = 5
	defaultDeleteMultiplier     = 10

	// pollMargin is what an agent's inactive window keeps past a poll's wait:
	// the poll's round trip and the agent's turn before the next one.
	pollMargin = 5 * time.Second
)

// Config configures the lifecycle runner.
//
// An agent is alive by its last poll: each poll is its heartbeat, and its silence counts from the last one. A poll
// waits up to 25 seconds, and the agent polls again at once, so DefaultHeartbeat is the interval within which an
// agent polls. An agent is deleted once its silence exceeds the larger of DeleteAfter and DeleteMultiplier ×
// DefaultHeartbeat.
type Config struct {
	TickInterval         time.Duration `yaml:"tick_interval"`
	DefaultHeartbeat     time.Duration `yaml:"default_heartbeat"`
	InactiveMultiplier   int           `yaml:"inactive_multiplier"`
	DisconnectMultiplier int           `yaml:"disconnect_multiplier"`
	DeleteMultiplier     int           `yaml:"delete_multiplier"`
	DeleteAfter          time.Duration `yaml:"delete_after"`
	MaxConcurrency       int           `yaml:"max_concurrency"`
	Name                 string        `yaml:"name"`
}

func (c Config) withDefaults() Config {
	if c.Name == "" {
		c.Name = defaultName
	}
	if c.TickInterval <= 0 {
		c.TickInterval = defaultTickInterval
	}
	if c.InactiveMultiplier <= 0 {
		c.InactiveMultiplier = defaultInactiveMultiplier
	}
	if c.DisconnectMultiplier <= 0 {
		c.DisconnectMultiplier = defaultDisconnectMultiplier
	}
	if c.DeleteMultiplier <= 0 {
		c.DeleteMultiplier = defaultDeleteMultiplier
	}
	if c.DeleteAfter <= 0 {
		c.DeleteAfter = defaultDeleteAfter
	}
	if c.DefaultHeartbeat <= 0 {
		c.DefaultHeartbeat = defaultHeartbeat
	}
	if c.MaxConcurrency <= 0 {
		c.MaxConcurrency = defaultMaxConcurrency
	}
	if c.DisconnectMultiplier <= c.InactiveMultiplier {
		c.DisconnectMultiplier = c.InactiveMultiplier + 1
	}
	if c.DeleteMultiplier <= c.DisconnectMultiplier {
		c.DeleteMultiplier = c.DisconnectMultiplier + 1
	}
	return c
}

// Heartbeat is DefaultHeartbeat, or its default when unset: the interval within
// which an agent polls again.
func (c Config) Heartbeat() time.Duration { return c.withDefaults().DefaultHeartbeat }

// ErrNegativeValue indicates a negative interval, multiplier or count; zero
// keeps the default.
var ErrNegativeValue = errors.New("lifecycle: negative value")

// Validate reports a negative interval, multiplier or count (zero keeps the
// default).
func (c Config) Validate() error {
	for _, v := range []struct {
		key string
		neg bool
	}{
		{"tick_interval", c.TickInterval < 0},
		{"default_heartbeat", c.DefaultHeartbeat < 0},
		{"inactive_multiplier", c.InactiveMultiplier < 0},
		{"disconnect_multiplier", c.DisconnectMultiplier < 0},
		{"delete_multiplier", c.DeleteMultiplier < 0},
		{"delete_after", c.DeleteAfter < 0},
		{"max_concurrency", c.MaxConcurrency < 0},
	} {
		if v.neg {
			return fmt.Errorf("%w: %s", ErrNegativeValue, v.key)
		}
	}
	return nil
}

// ErrHeartbeatBelowPoll indicates a DefaultHeartbeat and InactiveMultiplier
// under which an agent that waits on its polls turns inactive between two.
var ErrHeartbeatBelowPoll = errors.New("lifecycle: an agent waiting on a poll would turn inactive before its next poll")

// CheckPollWait reports a configuration under which an agent that polls again
// as each poll ends, after up to pollWait, turns inactive in between:
// DefaultHeartbeat times InactiveMultiplier, each with its default when zero,
// shorter than pollWait and 5 s more.
func (c Config) CheckPollWait(pollWait time.Duration) error {
	c = c.withDefaults()
	mult := time.Duration(c.InactiveMultiplier)
	need := pollWait + pollMargin
	if window := c.DefaultHeartbeat * mult; window < need {
		least := (need + mult - 1) / mult
		return fmt.Errorf("%w: default_heartbeat %s × inactive_multiplier %d is %s, and a poll waits up to %s, with %s more for its round trip: set default_heartbeat to %s or more, or raise inactive_multiplier",
			ErrHeartbeatBelowPoll, c.DefaultHeartbeat, c.InactiveMultiplier, window, pollWait, pollMargin, least)
	}
	return nil
}
