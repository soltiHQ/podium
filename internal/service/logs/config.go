package logs

import (
	"fmt"
	"time"
)

// Config bounds the task logs podium keeps. Each run keeps its newest records
// within MaxRunBytes, all runs together within MaxBytes, the runs appended to
// least recently leaving first, whole, and no record older than Retention, aged
// from the time podium received it. IngestRate is the bytes per second the leader takes in, with a burst of
// one second's worth. Bytes are LogRecord.Size: a record's line and 64.
type Config struct {
	Retention   time.Duration `yaml:"retention"`
	MaxBytes    int64         `yaml:"max_bytes"`
	MaxRunBytes int64         `yaml:"max_run_bytes"`
	IngestRate  int64         `yaml:"ingest_rate"`
}

func DefaultConfig() Config {
	return Config{Retention: 7 * 24 * time.Hour, MaxBytes: 64 << 20, MaxRunBytes: 1 << 20, IngestRate: 1 << 20}
}

func (c Config) WithDefaults() Config {
	d := DefaultConfig()
	if c.Retention == 0 {
		c.Retention = d.Retention
	}
	if c.MaxBytes == 0 {
		c.MaxBytes = d.MaxBytes
	}
	if c.MaxRunBytes == 0 {
		c.MaxRunBytes = d.MaxRunBytes
	}
	if c.IngestRate == 0 {
		c.IngestRate = d.IngestRate
	}
	return c
}

func (c Config) Validate() error {
	c = c.WithDefaults()
	if c.Retention <= 0 || c.MaxBytes <= 0 || c.MaxRunBytes <= 0 || c.IngestRate <= 0 {
		return fmt.Errorf("history logs: retention, max_bytes, max_run_bytes and ingest_rate must be positive")
	}
	if c.MaxRunBytes > c.MaxBytes {
		return fmt.Errorf("history logs: max_run_bytes must not exceed max_bytes")
	}
	return nil
}
