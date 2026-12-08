package history

import (
	"fmt"
	"time"
)

type Config struct {
	TickInterval time.Duration `yaml:"tick_interval"`
}

func DefaultConfig() Config {
	return Config{TickInterval: 5 * time.Second}
}

func (c Config) WithDefaults() Config {
	if c.TickInterval == 0 {
		c.TickInterval = DefaultConfig().TickInterval
	}
	return c
}

func (c Config) Validate() error {
	if c.WithDefaults().TickInterval <= 0 {
		return fmt.Errorf("history collector: tick_interval must be positive")
	}
	return nil
}
