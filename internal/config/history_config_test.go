package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/soltiHQ/control-plane/internal/service/logs"
)

func TestLoadHistoryConfigurationAndEnvironmentPrecedence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "history:\n  archive:\n    retention: 48h\n    max_records: 23\n    max_bytes: 4096\n  collector:\n    tick_interval: 2s\n" +
		"  logs:\n    retention: 72h\n    max_bytes: 8388608\n    max_run_bytes: 65536\n    ingest_rate: 4096\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_PATH", path)
	t.Setenv("SOLTI_AUTH_JWT_SECRET", strings.Repeat("x", 32))
	t.Setenv("SOLTI_HISTORY_ARCHIVE_MAX_RECORDS", "31")
	t.Setenv("SOLTI_HISTORY_COLLECTOR_TICK_INTERVAL", "3s")
	t.Setenv("SOLTI_HISTORY_LOGS_MAX_RUN_BYTES", "131072")
	cfg, err := load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.History.Archive.Retention != 48*time.Hour || cfg.History.Archive.MaxRecords != 31 || cfg.History.Archive.MaxBytes != 4096 {
		t.Fatalf("archive configuration did not preserve YAML and ENV priority: %+v", cfg.History.Archive)
	}
	collector := cfg.History.Collector
	if collector.TickInterval != 3*time.Second {
		t.Fatalf("collector configuration did not preserve YAML and ENV priority: %+v", collector)
	}
	if got, want := cfg.History.Logs, (logs.Config{Retention: 72 * time.Hour, MaxBytes: 8 << 20, MaxRunBytes: 128 << 10, IngestRate: 4096}); got != want {
		t.Fatalf("logs configuration did not preserve YAML and ENV priority: %+v, want %+v", got, want)
	}
}

// The task logs keep 7 days, 64 MiB in all and 1 MiB per run, and take in
// 1 MiB/s, unless set.
func TestLogsDefaults(t *testing.T) {
	want := logs.Config{Retention: 7 * 24 * time.Hour, MaxBytes: 64 << 20, MaxRunBytes: 1 << 20, IngestRate: 1 << 20}
	if got := Default().History.Logs; got != want {
		t.Fatalf("default logs configuration %+v, want %+v", got, want)
	}
	if got := (logs.Config{}).WithDefaults(); got != want {
		t.Fatalf("logs configuration with defaults %+v, want %+v", got, want)
	}
}

func TestLoadRejectsInvalidArchiveAndCollectorBudgets(t *testing.T) {
	for _, tc := range []struct{ name, key, value, errorPath string }{
		{"retention", "SOLTI_HISTORY_ARCHIVE_RETENTION", "-1s", "config.history.archive"},
		{"record budget", "SOLTI_HISTORY_ARCHIVE_MAX_RECORDS", "-1", "config.history.archive"},
		{"payload budget", "SOLTI_HISTORY_ARCHIVE_MAX_BYTES", "-1", "config.history.archive"},
		{"tick interval", "SOLTI_HISTORY_COLLECTOR_TICK_INTERVAL", "-1s", "config.history.collector"},
		{"logs retention", "SOLTI_HISTORY_LOGS_RETENTION", "-1s", "config.history.logs"},
		{"logs budget", "SOLTI_HISTORY_LOGS_MAX_BYTES", "-1", "config.history.logs"},
		{"logs run budget", "SOLTI_HISTORY_LOGS_MAX_RUN_BYTES", "-1", "config.history.logs"},
		{"logs run budget over the budget", "SOLTI_HISTORY_LOGS_MAX_RUN_BYTES", "67108865", "config.history.logs"},
		{"ingest rate", "SOLTI_HISTORY_LOGS_INGEST_RATE", "-1", "config.history.logs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CONFIG_PATH", "")
			t.Setenv("SOLTI_AUTH_JWT_SECRET", strings.Repeat("x", 32))
			t.Setenv(tc.key, tc.value)
			_, err := load("")
			if err == nil || !strings.Contains(err.Error(), tc.errorPath) {
				t.Fatalf("want actionable %s error, got %v", tc.errorPath, err)
			}
		})
	}
}
