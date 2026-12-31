package sessionmanager

import (
	"context"
	"sync"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/shutdownreceipt"
)

// StopAgentsForQuit releases processes without terminating sessions or removing
// worktrees. An agent stopped mid-turn is recorded so the next launch resumes
// it (see ResumeAfterQuit).
func (m *Manager) StopAgentsForQuit(ctx context.Context) error {
	return m.StopAgentsForQuitObserved(ctx, func(string, string, string) {})
}

// StopAgentsForQuitObserved releases session processes on quit and reports teardown outcomes without removing worktrees.
func (m *Manager) StopAgentsForQuitObserved(ctx context.Context, report func(string, string, string)) error {
	return m.stopAgentsForQuit(ctx, nil, report)
}

// StopOrchestratorsForQuit is StopAgentsForQuit restricted to orchestrator
// sessions, used by forced daemon stop after workers have been torn down.
func (m *Manager) StopOrchestratorsForQuit(ctx context.Context) error {
	return m.stopAgentsForQuit(ctx, func(rec domain.SessionRecord) bool {
		return rec.Kind == domain.KindOrchestrator
	}, func(string, string, string) {})
}

func (m *Manager) stopAgentsForQuit(ctx context.Context, keep func(domain.SessionRecord) bool, report func(string, string, string)) error {
	ctx = shutdownreceipt.WithObserver(ctx, report)
	records, err := m.store.ListAllSessions(ctx)
	if err != nil {
		return errors.Errorf("stop agents for quit: %w", err)
	}
	errs := make(chan error, len(records))
	var workers sync.WaitGroup
	for _, rec := range records {
		if rec.IsTerminated || rec.IsTaskPreparation {
			continue
		}
		if keep != nil && !keep(rec) {
			continue
		}
		workers.Go(func() {
			release, shellErr := m.suspendShellTerminals(ctx, rec.ID)
			if release != nil {
				defer release()
			}
			if shellErr != nil {
				report("shells", string(rec.ID), shutdownreceipt.Outcome(shellErr))
			}
			// A reviewer may be inside a provider's non-cancellable close. Do not
			// spend the final controller pass's budget waiting for that adapter.
			reviewDone := make(chan error, 1)
			go func() { reviewDone <- m.teardownReviewerTerminal(ctx, rec.ID) }()
			var reviewErr error
			select {
			case reviewErr = <-reviewDone:
			case <-ctx.Done():
				reviewErr = ctx.Err()
			}
			if reviewErr != nil {
				report("reviewer", string(rec.ID), shutdownreceipt.Outcome(reviewErr))
			}
			attempted := true
			// Markers first, so a crash during the stop still brings the
			// session back. A failed record only costs the automatic resume,
			// never the quit. An orchestrator running at the quit is started
			// again at the next launch; one a person had stopped is not.
			if rec.Kind == domain.KindOrchestrator && rec.Activity.State != domain.ActivityExited && rec.HibernatedAt == nil {
				if err := m.noteStartAfterRestart(rec.ID); err != nil && m.logger != nil {
					m.logger.Warn("record an orchestrator to start after restart", "sessionID", rec.ID, "error", err)
				}
			} else {
				m.clearStartAfterRestart(rec.ID)
			}
			// A session not mid-turn now drops a marker an earlier quit left.
			if rec.Activity.State == domain.ActivityActive {
				if err := m.noteResumeAfterQuit(rec.ID); err != nil && m.logger != nil {
					m.logger.Warn("record a session to resume after quit", "sessionID", rec.ID, "error", err)
				}
			} else {
				m.clearResumeAfterQuit(rec.ID)
			}
			var stopErr error
			if ctx.Err() != nil {
				stopErr = ctx.Err()
			} else if rec.Activity.State == domain.ActivityExited {
				// A disconnected controller can still have a surviving provider host.
				if domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeChat || rec.Metadata.RuntimeHandleID != "" {
					stopErr = m.releaseTerminalRuntime(ctx, rec)
					if stopErr == nil {
						stopErr = m.stopAgentController(ctx, rec)
					}
				} else {
					attempted = false
				}
			} else {
				_, stopErr = m.exitAgent(ctx, rec.ID, true, false)
				if errors.Is(stopErr, ErrAgentExited) {
					attempted = false
					stopErr = nil
				}
			}
			status := shutdownreceipt.Outcome(stopErr)
			if !attempted || errors.Is(stopErr, ErrIncompleteHandle) || errors.Is(stopErr, ErrSwitchSourceStopUnconfirmed) {
				status = shutdownreceipt.Unverified
			}
			report("agent", string(rec.ID), status)
			if domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeChat {
				report("provider:session", string(rec.ID), status)
			}
			if err := errors.Join(shellErr, reviewErr, stopErr); err != nil {
				errs <- errors.Errorf("stop agent %s for quit: %w", rec.ID, err)
			}
		})
	}
	workers.Wait()
	close(errs)
	var failures []error
	for err := range errs {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}
