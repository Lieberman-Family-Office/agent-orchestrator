package sessionmanager

import (
	"context"
	"crypto/rand"
	"slices"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/persistenthost"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ErrWorkspaceWriterStopUnproven preserves an incomplete published workspace
// until recovery can establish that its prior setup writers stopped.
var ErrWorkspaceWriterStopUnproven = errors.Errorf("%w: prior setup writer stop is unproven; preserve workspace and resolve prior writers before manual recovery", ErrIncompleteHandle)

// uncertainWorkspaceLaunch recognizes an early publication, not a completed
// controller whose native identity should follow normal recovery. Setup=done
// proves the command returned, not that all of its descendants stopped. A Chat
// generation reservation precedes ControllerReady; it is not publication proof.
// ponytail: No durable setup execution owner exists; add native ownership only
// when automatic recovery must prove every prior workspace writer stopped.
func uncertainWorkspaceLaunch(rec domain.SessionRecord) bool {
	incomplete := (rec.ClientRequestID != "" && !rec.ClientRequestCommitted) ||
		slices.ContainsFunc(rec.ProvisionSteps, func(step domain.SessionProvisionStep) bool {
			return step.ID == domain.SessionProvisionStepAgent && step.Status != domain.SessionProvisionStepDone
		})
	restarted := rec.ProvisionState == domain.SessionProvisionFailed && rec.ProvisionError == interruptedProvisioningError
	if rec.ProvisionState == domain.SessionProvisionFailed && !restarted {
		return false // Keep retries of known in-process failures unchanged.
	}
	return (incomplete || restarted) && rec.Metadata.WorkspacePath != "" && (rec.Metadata.Prompt == "" || restarted) &&
		rec.Metadata.RuntimeHandleID == "" && rec.Metadata.RuntimeLaunchID == "" &&
		rec.Metadata.ProviderConversationID == "" &&
		rec.Metadata.AgentSessionID == "" && rec.Metadata.AgentSessionIDLaunchID == ""
}

// checkSessionHealth observes existing controllers. Startup must never create a
// provider, restore a worktree, or replay a task to discover whether it is alive.
func (m *Manager) checkSessionHealth(ctx context.Context, rec domain.SessionRecord) error {
	return m.checkHealthWithGeneration(ctx, rec, "")
}

func (m *Manager) checkHealthWithGeneration(ctx context.Context, rec domain.SessionRecord, generation string) error {
	// An imported history has no workspace until it is opened; it is not an interrupted spawn.
	if rec.ProvisionState.WithDefault() != domain.SessionProvisionReady || rec.NeedsImportResume() {
		return nil
	}
	if uncertainWorkspaceLaunch(rec) || unfinishedWorkspaceSetup(rec) {
		return errors.Errorf("check session %s: %w", rec.ID, ErrWorkspaceWriterStopUnproven)
	}
	if rec.BorrowsWorkspace() {
		return m.checkSubagentHealth(ctx, rec, generation)
	}
	project, err := m.loadSessionProject(ctx, rec)
	if err != nil {
		return err
	}
	if legacyInterruptedClientSetup(rec) {
		settled, current, err := m.rollbackLegacyClientSetup(ctx, rec)
		if err != nil || settled {
			return err
		}
		rec = current
	}
	// Preserve cleanup of interrupted spawns that never committed a workspace.
	// Their client request IDs must remain retryable after a daemon crash.
	if rec.Metadata.WorkspacePath == "" ||
		(rec.Metadata.Branch == "" && projectKindForSession(project, rec.ProjectID) != domain.ProjectKindScratch) {
		m.rollbackSpawnSeedRow(ctx, rec.ID)
		return nil
	}
	if domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeChat {
		if m.chat == nil {
			return errors.WithStack(ports.ErrChatUnsupported)
		}
		if m.chat.HasLiveChatController(rec.ID) {
			return nil
		}
		if rec.Metadata.ProviderConversationID == "" {
			return errors.Errorf("check session %s: %w", rec.ID, ErrIncompleteHandle)
		}
		_, err = m.resumeChatController(ctx, "check session", rec, project,
			workspaceInfo(rec), false, true, generation)
		if errors.Is(err, persistenthost.ErrIncompatible) || errors.Is(err, ports.ErrChatLaunchChanged) {
			return err // A different launch policy is not evidence of provider death.
		}
		if errors.Is(err, ports.ErrCloudSandboxRemoved) {
			if err := persistenthost.Shutdown(ctx, m.dataDir, string(rec.ID)); err != nil {
				return errors.Errorf("stop session %s of the removed Cloud sandbox: %w", rec.ID, err)
			}
			return m.recordAgentExited(ctx, rec)
		}
		if errors.Is(err, ports.ErrChatHostNotRunning) {
			return m.recordAgentExited(ctx, rec)
		}
		return err
	}
	return m.checkTerminalHealth(ctx, rec)
}

// checkTerminalHealth observes a Terminal UI session's runtime at startup,
// for project and bot sessions alike: a live one is kept as it is, a gone one
// is recorded stopped and resumable.
func (m *Manager) checkTerminalHealth(ctx context.Context, rec domain.SessionRecord) error {
	handle := runtimeHandle(rec.Metadata)
	if handle.ID == "" {
		return m.recordTerminalStoppedAtStartup(ctx, rec)
	}
	alive, err := m.runtime.IsAlive(ctx, handle)
	if err != nil {
		return errors.Errorf("check session %s: %w", rec.ID, err)
	}
	if alive {
		// The start hook may fail without stopping the TUI. Keep a live runtime
		// intact; its unverified identity will not qualify for native restore.
		return nil
	}
	return m.recordTerminalStoppedAtStartup(ctx, rec)
}

// recordTerminalStoppedAtStartup keeps a terminal whose runtime ended while AO
// was down (a reboot, a crash, a quit that stopped its agents) stopped and
// resumable, like a Chat whose host is gone. Releasing the launch first stops
// the reaper from reading that death as a crash and archiving the session.
func (m *Manager) recordTerminalStoppedAtStartup(ctx context.Context, rec domain.SessionRecord) error {
	if err := m.releaseTerminalRuntime(ctx, rec); err != nil {
		return errors.Errorf("check session %s: %w", rec.ID, err)
	}
	return m.recordAgentExited(ctx, rec)
}

var defaultStartupChatRetryDelays = []time.Duration{250 * time.Millisecond, time.Second}

// One fence spans queueing, input drain, attempts and backoff. Only the scheduler
// starts attempts. A waiter can advance one, but never owns its cancellation.
type recoveryCheck struct {
	rec               domain.SessionRecord
	ctx               context.Context
	cancel            context.CancelFunc
	first             *sync.WaitGroup
	releaseHarness    func()
	releaseSends      func()
	done              chan struct{}
	order             uint64
	queued, due       time.Time
	attempts          int
	running, promoted bool
	err               error
	// keep is set for a startup check: later reattach attempts run under it.
	keep context.Context
	// claim is the generation the last attempt tried to save. Only the running
	// attempt uses it.
	claim string
}

func canAdoptChat(rec domain.SessionRecord) bool {
	return rec.Mode == domain.SessionModeChat && rec.HibernatedAt == nil && rec.Metadata.ProviderConversationID != "" &&
		!rec.NeedsImportResume() && rec.Activity.State != domain.ActivityExited && !rec.IsTerminated &&
		rec.ProvisionState.WithDefault() == domain.SessionProvisionReady
}

// Share admission before the first caller drains input. A canceled waiter
// leaves the daemon-owned check and its original deadline intact.
func (m *Manager) manualResume(ctx context.Context, id domain.SessionID) (RestoreResult, error) {
	m.statusRecoveryMu.RLock()
	status, found := m.statusRecoveries[id]
	failed := status.failed != nil || !found && m.statusRecoveryFailed
	m.statusRecoveryMu.RUnlock()
	if !failed {
		return m.resumeAgentWithMode(ctx, id, false, nil)
	}
	rec, err := m.getRecord(ctx, id)
	if err != nil {
		return RestoreResult{}, err
	}
	if !canAdoptChat(rec) {
		return m.resumeAgentWithMode(ctx, id, false, nil)
	}
	if check := m.promoteRecovery(id); check != nil {
		return check.wait(ctx)
	}
	if err := ctx.Err(); err != nil {
		return RestoreResult{}, err
	}
	return m.adoptChat(ctx, rec)
}

// adoptChat reattaches a chat's live provider in a fresh verification window
// that concurrent callers share. It never launches a provider.
func (m *Manager) adoptChat(ctx context.Context, rec domain.SessionRecord) (RestoreResult, error) {
	done := m.manualRecoveries.DoChan(string(rec.ID), func() (any, error) {
		recovery, cancel := context.WithTimeout(m.backgroundContext, m.statusVerificationLimit)
		defer cancel()
		return m.resumeAgentGuarded(recovery, rec.ID, false, nil, nil, &rec)
	})
	select {
	case <-ctx.Done():
		return RestoreResult{}, ctx.Err()
	case r := <-done:
		if r.Err != nil {
			return RestoreResult{}, r.Err
		}
		result, ok := r.Val.(RestoreResult)
		if !ok {
			return RestoreResult{}, ports.ErrChatRecoveryInconclusive
		}
		return result, nil
	}
}

const (
	chatReattachFirstDelay = 30 * time.Second
	chatReattachMaxDelay   = 5 * time.Minute
)

// keepReattaching retries a chat startup could not reattach in time, until it is
// attached, stopped or refused for good. Its provider is still running, so
// giving up left the agent unreachable until someone pressed Resume.
func (m *Manager) keepReattaching(ctx context.Context, id domain.SessionID) {
	for delay := chatReattachFirstDelay; ; delay = min(2*delay, chatReattachMaxDelay) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		rec, err := m.getRecord(ctx, id)
		if errors.Is(err, ErrNotFound) {
			return
		}
		if err != nil {
			continue
		}
		// A resume would end an unfinished move to AO Cloud; only the user may.
		if !canAdoptChat(rec) || rec.MoveStarted != "" || m.SessionStatusReadiness(rec) == "ready" {
			return
		}
		_, err = m.adoptChat(ctx, rec)
		if !retryableStartupChatCheck(err) && !errors.Is(err, ErrResumeInProgress) && !errors.Is(err, ErrHarnessInstallActive) {
			return
		}
	}
}

func (m *Manager) promoteRecovery(id domain.SessionID) *recoveryCheck {
	m.agentOpMu.Lock()
	defer m.agentOpMu.Unlock()
	check := m.recoveries[id]
	if check == nil || domain.NormalizeSessionMode(check.rec.Mode) != domain.SessionModeChat || check.rec.NeedsImportResume() || check.rec.Metadata.ProviderConversationID == "" {
		return nil
	}
	if !check.running {
		check.promoted = true
		check.due = time.Time{}
		// A retry can be promoted before its due time. Keep any age already earned.
		if now := time.Now(); check.queued.After(now) {
			check.queued = now
		}
		m.wakeRecovery()
	}
	return check
}

func (check *recoveryCheck) wait(ctx context.Context) (RestoreResult, error) {
	select {
	case <-ctx.Done():
		return RestoreResult{}, ctx.Err()
	case <-check.done:
		if check.err != nil {
			return RestoreResult{}, check.err
		}
		if check.rec.Activity.State == domain.ActivityExited {
			return RestoreResult{}, ErrAgentExited
		}
		return RestoreResult{Session: check.rec, Mode: RestoreModeNative, LiveReconnect: true}, nil
	}
}

func (m *Manager) wakeRecovery() {
	select {
	case m.recoveryWake <- struct{}{}:
	default:
	}
}

func (m *Manager) queueRecoveryLocked(ctx context.Context, rec domain.SessionRecord, first *sync.WaitGroup) *recoveryCheck {
	m.agentOperations[rec.ID] = agentOperationReconcile
	m.beginStatusRecovery(rec.ID)
	m.recoveryOrder++
	check := &recoveryCheck{rec: rec, first: first, order: m.recoveryOrder, queued: time.Now(), done: make(chan struct{})}
	if domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeChat {
		check.ctx, check.cancel = context.WithTimeout(ctx, m.statusVerificationLimit)
	} else {
		check.ctx, check.cancel = context.WithCancel(ctx) // Terminal probes retain their own per-probe timeout.
	}
	context.AfterFunc(check.ctx, m.wakeRecovery)
	m.recoveries[rec.ID] = check
	if !m.recoveryScheduling {
		m.recoveryScheduling = true
		go m.scheduleRecoveries()
	} else {
		m.wakeRecovery()
	}
	return check
}

func (m *Manager) finishRecoveryLocked(check *recoveryCheck, err error) {
	id := check.rec.ID
	check.cancel()
	if check.releaseHarness != nil {
		check.releaseHarness()
	}
	check.err = err
	delete(m.recoveries, id)
	delete(m.agentOperations, id)
	m.recordRecoveryResult(check.rec, err)
	m.resumeDeferredInterfaceRecoveryLocked(id)
	if check.releaseSends != nil {
		check.releaseSends()
	}
	close(check.done)
	if check.first != nil {
		check.first.Done()
	}
	if check.keep != nil && canAdoptChat(check.rec) && retryableStartupChatCheck(err) {
		go m.keepReattaching(check.keep, id)
	}
}

func (m *Manager) scheduleRecoveries() {
	for {
		var viewed []domain.SessionID
		if chats, ok := m.chat.(openChats); ok {
			viewed = chats.OpenChats()
		}
		m.agentOpMu.Lock()
		now := time.Now()
		var next *recoveryCheck
		var due time.Time
		best, running := -1, 0
		for id, check := range m.recoveries {
			if check.running {
				running++
				continue
			}
			if err := check.ctx.Err(); err != nil {
				m.finishRecoveryLocked(check, err)
				continue
			}
			if m.inputLeases[id] != 0 {
				continue
			}
			if check.due.After(now) {
				if due.IsZero() || check.due.Before(due) {
					due = check.due
				}
				continue
			}
			priority := 0
			switch {
			case check.promoted:
				priority = 3
			case slices.Contains(viewed, id):
				priority = 2
			case check.rec.Kind == domain.KindOrchestrator && check.rec.Activity.State == domain.ActivityActive:
				priority = 1
			}
			priority += int(now.Sub(check.queued) / time.Second)
			if priority > best || priority == best && check.order < next.order {
				next, best = check, priority
			}
		}
		if len(m.recoveries) == 0 {
			m.recoveryScheduling = false
			m.agentOpMu.Unlock()
			return
		}
		if next != nil && running < min(m.reconcileWorkers, 4) {
			next.running, next.promoted = true, false
			next.attempts++
			m.agentOpMu.Unlock()
			go m.runRecovery(next)
			continue
		}
		m.agentOpMu.Unlock()
		var timer <-chan time.Time
		if !due.IsZero() && running < min(m.reconcileWorkers, 4) {
			timer = time.After(time.Until(due))
		}
		select {
		case <-m.recoveryWake:
		case <-timer:
		}
	}
}

func (m *Manager) runRecovery(check *recoveryCheck) {
	started := time.Now()
	rec := check.rec
	var err error
	if domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeChat {
		rec, err = m.recoverChatAttempt(check)
	} else {
		ctx, cancel := context.WithTimeout(check.ctx, m.statusVerificationLimit)
		err = m.checkSessionHealth(ctx, rec)
		cancel()
	}
	m.agentOpMu.Lock()
	check.rec = rec
	check.running = false
	retry := check.ctx.Err() == nil && check.attempts <= min(2, len(m.startupChatRetryDelays)) &&
		domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeChat && retryableStartupChatCheck(err)
	wait := started.Sub(check.queued)
	attempt := check.attempts
	if retry {
		delay := m.startupChatRetryDelays[attempt-1]
		var jitter [1]byte
		_, _ = rand.Read(jitter[:])
		check.due = time.Now().Add(delay - delay/10 + (delay/5)*time.Duration(jitter[0])/255)
		check.queued = check.due
		if check.first != nil {
			check.first.Done()
			check.first = nil
		}
	} else {
		m.finishRecoveryLocked(check, err)
	}
	m.wakeRecovery()
	m.agentOpMu.Unlock()
	if err != nil {
		m.logger.Warn("session recovery failed", "sessionID", rec.ID, "attempt", attempt, "queued", wait, "elapsed", time.Since(started), "retrying", retry, "error", err)
		if !retry {
			captureBackgroundFault(check.ctx, err, "reconcile", "reconcile_live")
		}
	}
}

func retryableStartupChatCheck(err error) bool {
	return !errors.Is(err, persistenthost.ErrIncompatible) && !errors.Is(err, ports.ErrChatLaunchChanged) &&
		(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ports.ErrChatRecoveryInconclusive))
}

func sameRecoveryOwner(a, b domain.SessionRecord) bool {
	return a.CreatedAt.Equal(b.CreatedAt) && a.ProjectID == b.ProjectID && a.Kind == b.Kind &&
		a.ControllerOwner() == b.ControllerOwner() && a.Metadata.WorkspacePath == b.Metadata.WorkspacePath &&
		a.Metadata.Branch == b.Metadata.Branch && a.Metadata.Permissions == b.Metadata.Permissions &&
		!b.IsTerminated && b.HibernatedAt == nil && b.MovedTo == nil && !b.IsTaskPreparation &&
		b.ProvisionState.WithDefault() == domain.SessionProvisionReady
}

func (m *Manager) recoverChatAttempt(check *recoveryCheck) (domain.SessionRecord, error) {
	ctx, before := check.ctx, check.rec
	deadline, _ := ctx.Deadline()
	// Preserve time to verify a claim even when its own attempt expires.
	remaining := time.Until(deadline) - min(time.Second, m.statusVerificationLimit/10)
	attempt, cancel := context.WithTimeout(ctx, min(remaining, 8*time.Second))
	defer cancel()
	if err := attempt.Err(); err != nil {
		return before, err
	}
	rec, err := m.getRecord(attempt, before.ID)
	if err != nil {
		return before, err
	}
	if check.claim != "" && rec.Metadata.ControllerGeneration == check.claim {
		// The last attempt saved its claim but ran out of time to confirm it.
		before.Metadata.ControllerGeneration = check.claim
	}
	if !sameRecoveryOwner(before, rec) || rec.Activity.State == domain.ActivityExited && before.Activity.State != domain.ActivityExited {
		return rec, ErrResumeInProgress
	}
	generation := m.newLaunchID()
	check.claim = generation
	err = m.checkHealthWithGeneration(attempt, rec, generation)
	cancel()
	if err != nil && !retryableStartupChatCheck(err) {
		return rec, err
	}
	live, exact := m.chat.(liveChatGenerations)
	if !exact || rec.NeedsImportResume() || rec.Metadata.ProviderConversationID == "" {
		return rec, err
	}
	verify, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	current, readErr := m.getRecord(verify, rec.ID)
	if readErr != nil {
		return rec, errors.Join(err, readErr)
	}
	if current.Metadata.ControllerGeneration == generation {
		rec.Metadata.ControllerGeneration = generation
	}
	if !sameRecoveryOwner(rec, current) {
		return current, ErrResumeInProgress
	}
	if live.HasLiveChatGeneration(rec.ID, current.Metadata.ControllerGeneration) {
		return current, nil
	}
	if m.chat.HasLiveChatController(rec.ID) {
		return current, ErrResumeInProgress
	}
	if current.Activity.State == domain.ActivityExited && err == nil {
		return current, nil
	}
	if err == nil {
		err = ports.ErrChatRecoveryInconclusive
	}
	return current, err
}

// legacyInterruptedClientSetup matches a synchronous client start that a build
// from before background branch naming checkpointed setup for and then lost to
// a restart. Nothing creates this state any more; such a start was never
// acknowledged, so it is rolled back to keep its client request retryable.
// ponytail: upgrade path for older builds; delete once they are no longer in use.
func legacyInterruptedClientSetup(rec domain.SessionRecord) bool {
	return rec.ClientRequestID != "" && !rec.ClientRequestCommitted && !rec.IsTerminated &&
		rec.Metadata.RuntimeHandleID == "" && rec.Metadata.ProviderConversationID == "" &&
		slices.ContainsFunc(rec.ProvisionSteps, func(step domain.SessionProvisionStep) bool {
			return step.ID == domain.SessionProvisionStepSetup && step.Status == domain.SessionProvisionStepRunning
		})
}

// rollbackLegacyClientSetup reports settled when the session is gone or was
// rolled back; otherwise it returns the current record for the normal check.
func (m *Manager) rollbackLegacyClientSetup(ctx context.Context, rec domain.SessionRecord) (bool, domain.SessionRecord, error) {
	release := sync.OnceFunc(m.acquireWorkspaceGate(rec.ProjectID))
	defer release()
	ctx = context.WithValue(ctx, spawnWorkspaceGateKey{}, release)
	current, found, err := m.store.GetSession(ctx, rec.ID)
	if err != nil || !found {
		return true, current, err
	}
	// An initial spawn can finish while this pass waits for the project gate.
	if !current.CreatedAt.Equal(rec.CreatedAt) || !legacyInterruptedClientSetup(current) {
		return false, current, nil
	}
	rows, isProject, err := m.workspaceProjectRows(ctx, current)
	if err != nil {
		return true, current, err
	}
	var info *ports.WorkspaceProjectInfo
	if isProject {
		info = &ports.WorkspaceProjectInfo{Root: workspaceInfo(current), Worktrees: rows}
	}
	// The old build saved this unacknowledged path; clear it so the seed row
	// can be deleted once the worktree is gone.
	m.clearProvisionedWorkspace(ctx, current.ID, current.Metadata.WorkspacePath)
	m.rollbackSeedSpawnWorkspace(ctx, current, workspaceInfo(current), info, false, false)
	return true, current, nil
}
