// Package history enforces the retention of the archive of observed terminal
// runs and of the task logs on the leader.
package history

import (
	"context"
	"fmt"

	"github.com/rs/zerolog"
	"github.com/soltiHQ/control-plane/internal/cluster"
	"github.com/soltiHQ/control-plane/internal/server/runner/base"
	historysvc "github.com/soltiHQ/control-plane/internal/service/history"
	logssvc "github.com/soltiHQ/control-plane/internal/service/logs"
)

// Runner prunes the archive and the task logs every tick while this replica
// leads.
type Runner struct {
	*base.Runner
	logger zerolog.Logger
	svc    *historysvc.Service
	logs   *logssvc.Service
}

// New creates the runner.
func New(cfg Config, logger zerolog.Logger, svc *historysvc.Service, logs *logssvc.Service, leadership cluster.Leadership) (*Runner, error) {
	if svc == nil || logs == nil || leadership == nil {
		return nil, fmt.Errorf("history collector: missing dependency")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfg = cfg.WithDefaults()
	r := &Runner{logger: logger.With().Str("runner", "history").Logger(), svc: svc, logs: logs}
	r.Runner = base.New("history", cfg.TickInterval, leadership, logger, r.tick)
	// Another node may have written history while this one did not lead.
	r.OnLeader(svc.Resume)
	return r, nil
}

func (r *Runner) tick(ctx context.Context) {
	if _, err := r.svc.Prune(ctx); err != nil {
		r.logger.Warn().Err(err).Msg("archive: retention failed")
	}
	if err := r.logs.Prune(ctx); err != nil {
		r.logger.Warn().Err(err).Msg("logs: retention failed")
	}
}
