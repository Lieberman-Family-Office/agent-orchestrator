package sessionmanager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// A desktop quit stops every agent but keeps its session and worktree
// (StopAgentsForQuit), and the next launch leaves each agent stopped until a
// person opens the session. One whose agent was mid-turn at the quit would
// then wait for someone to ask it to carry on. The quit records those
// sessions here, outside the database like an owed Setup, and the daemon's
// periodic sweep (ResumeAfterQuit) starts each agent again and, on a later
// pass once it is back and idle, asks it to continue. The marker then holds
// when the sweep started the agent: the ask is owed only for that launch, and
// only until a person prompts the session.

// resumeAfterQuitMessage is what an agent the quit cut off is told once it is
// running again.
const resumeAfterQuitMessage = "Orchestrator restarted while you were working, which stopped your last turn before it finished. Pick up where you left off."

// resumeAfterQuitFor bounds how long a launch keeps trying a session's resume
// or start: an agent that has not come back by then is left for a person
// rather than retried forever. It counts from the later of the quit and this
// launch, so a quit in the evening is still resumed the next morning.
const resumeAfterQuitFor = time.Hour

func (m *Manager) resumeAfterQuitDir() string {
	if m.dataDir == "" {
		return ""
	}
	return filepath.Join(m.dataDir, "resume-after-quit")
}

// resumeAfterQuitPath is the marker for a session a quit stopped mid-turn, or
// "" when the manager has no data directory or the id is not a plain name.
func (m *Manager) resumeAfterQuitPath(id domain.SessionID) string {
	name := string(id)
	dir := m.resumeAfterQuitDir()
	if dir == "" || name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return ""
	}
	return filepath.Join(dir, name)
}

// noteResumeAfterQuit records that the quit stopped the session's agent
// mid-turn.
func (m *Manager) noteResumeAfterQuit(id domain.SessionID) error {
	path := m.resumeAfterQuitPath(id)
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return errors.Errorf("record resume after quit: %w", err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		return errors.Errorf("record resume after quit: %w", err)
	}
	return nil
}

// noteResumedAfterQuit records in the marker when the sweep started the agent:
// one that stops again in the same launch is not started a second time. The
// marker keeps its time, so markerExpired still counts from the quit or this
// launch.
func (m *Manager) noteResumedAfterQuit(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	// Do not recreate a marker removed by a concurrent explicit stop.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = file.WriteString(m.clock().UTC().Format(time.RFC3339Nano))
	return errors.Join(err, file.Close(), os.Chtimes(path, info.ModTime(), info.ModTime()))
}

// resumedAfterQuitAt is when the sweep started the session's agent, if it did.
func resumedAfterQuitAt(path string) (time.Time, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw)))
	return at, err == nil
}

// removeMarker deletes a resume or start marker; one already gone is fine.
func removeMarker(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// cancelRestart drops both markers, so the sweep neither resumes nor starts
// the session.
func (m *Manager) cancelRestart(id domain.SessionID) error {
	return errors.Join(removeMarker(m.resumeAfterQuitPath(id)), removeMarker(m.startAfterRestartPath(id)))
}

func (m *Manager) clearResumeAfterQuit(id domain.SessionID) {
	if err := removeMarker(m.resumeAfterQuitPath(id)); err != nil && m.logger != nil {
		m.logger.Warn("clear resume after quit", "sessionID", id, "error", err)
	}
}

// interruptedFor bounds how long after its last activity a session that was
// mid-turn when the daemon last stopped, by a quit or a crash, is still
// resumed at the next start; a marker older than that is dropped too.
const interruptedFor = 24 * time.Hour

// markerExpired reports a resume or start marker written at written that the
// sweep gives up on: one over interruptedFor old, or one tried for
// resumeAfterQuitFor since the later of its writing and this launch. A marker
// keeps the quit's time, so relaunching again and again does not keep it alive.
func (m *Manager) markerExpired(written time.Time) bool {
	now := m.clock()
	if now.Sub(written) > interruptedFor {
		return true
	}
	since := written
	if at := m.launchedAt.Load(); at != 0 && time.Unix(0, at).After(since) {
		since = time.Unix(0, at)
	}
	return now.Sub(since) > resumeAfterQuitFor
}

// startAfterRestartDir holds starts that must not send a continuation prompt.
func (m *Manager) startAfterRestartDir() string {
	if m.dataDir == "" {
		return ""
	}
	return filepath.Join(m.dataDir, "start-after-restart")
}

func (m *Manager) startAfterRestartPath(id domain.SessionID) string {
	name := string(id)
	dir := m.startAfterRestartDir()
	if dir == "" || name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return ""
	}
	return filepath.Join(dir, name)
}

func (m *Manager) noteStartAfterRestart(id domain.SessionID) error {
	path := m.startAfterRestartPath(id)
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return errors.Errorf("record start after restart: %w", err)
	}
	return os.WriteFile(path, nil, 0o600)
}

func (m *Manager) clearStartAfterRestart(id domain.SessionID) {
	if err := removeMarker(m.startAfterRestartPath(id)); err != nil && m.logger != nil {
		m.logger.Warn("clear start after restart", "sessionID", id, "error", err)
	}
}

func (m *Manager) logResume(msg string, args ...any) {
	if m.logger != nil {
		m.logger.Info(msg, args...)
	}
}

// NoteInterruptedWork runs before startup probes mark missing providers exited.
// A reboot leaves no processes. A daemon replacement can leave live hosts, so
// the sweep must wait for reconciliation before it acts on these markers.
func (m *Manager) NoteInterruptedWork(ctx context.Context) error {
	recs, err := m.store.ListAllSessions(ctx)
	if err != nil {
		return errors.Errorf("note interrupted work: %w", err)
	}
	now := m.clock()
	m.launchedAt.Store(now.UnixNano())
	var errs []error
	for _, rec := range recs {
		if !restartEligible(rec) || rec.Activity.State == domain.ActivityExited {
			continue
		}
		if rec.Activity.State == domain.ActivityActive {
			if since := now.Sub(rec.Activity.LastActivityAt); rec.Activity.LastActivityAt.IsZero() || since > interruptedFor {
				m.logResume("skipped: interrupted turn too old to resume", "sessionID", rec.ID, "lastActivityAt", rec.Activity.LastActivityAt)
			} else if _, statErr := os.Stat(m.resumeAfterQuitPath(rec.ID)); errors.Is(statErr, os.ErrNotExist) {
				errs = append(errs, m.noteResumeAfterQuit(rec.ID))
				m.logResume("interrupted turn found; resuming it once startup finishes", "sessionID", rec.ID)
			}
		}
		if rec.Kind == domain.KindOrchestrator || rec.Kind == domain.KindWorker &&
			(rec.Activity.State == domain.ActivityIdle || rec.Activity.State.NeedsInput()) {
			errs = append(errs, m.noteStartAfterRestart(rec.ID))
		}
	}
	return errors.Join(errs...)
}

func restartEligible(rec domain.SessionRecord) bool {
	return !rec.IsTerminated && !rec.IsTaskPreparation && rec.HibernatedAt == nil &&
		rec.MoveStarted == "" && rec.MovedTo == nil && !rec.NeedsImportResume() &&
		rec.ProvisionState.WithDefault() == domain.SessionProvisionReady
}

// ResumeAfterQuit shares the four restart slots with version moves. An
// interrupted orchestrator can have both markers; schedule each ID once.
func (m *Manager) ResumeAfterQuit(ctx context.Context) error {
	if m.dataDir == "" {
		return nil
	}
	var ids []domain.SessionID
	seen := make(map[domain.SessionID]bool)
	for _, dir := range []string{m.resumeAfterQuitDir(), m.startAfterRestartDir()} {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.Errorf("list restart markers: %w", err)
		}
		for _, entry := range entries {
			id := domain.SessionID(entry.Name())
			if !seen[id] && entry.Type().IsRegular() && m.resumeAfterQuitPath(id) != "" {
				ids = append(ids, id)
				seen[id] = true
			}
		}
	}
	return m.forEachVersionMove(ctx, ids, m.resumeAfterQuitSession)
}

func (m *Manager) restartMarker(id domain.SessionID) (os.FileInfo, bool, error) {
	info, err := os.Lstat(m.resumeAfterQuitPath(id))
	if !errors.Is(err, os.ErrNotExist) {
		return info, true, err
	}
	info, err = os.Lstat(m.startAfterRestartPath(id))
	return info, false, err
}

func (m *Manager) resumeAfterQuitSession(ctx context.Context, id domain.SessionID) error {
	rec, ok, err := m.store.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if !ok || !restartEligible(rec) {
		return m.cancelRestart(id)
	}
	// Re-read after waiting for a slot. An explicit Stop removes both files.
	info, interrupted, err := m.restartMarker(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || m.markerExpired(info.ModTime()) ||
		(!interrupted && rec.Kind != domain.KindWorker && rec.Kind != domain.KindOrchestrator) {
		return m.cancelRestart(id)
	}
	if m.statusRecoveryPending(id) {
		return nil
	}
	if rec.ProjectID != "" {
		project, found, err := m.store.GetProject(ctx, string(rec.ProjectID))
		if err != nil {
			return err
		}
		if !found || !project.ArchivedAt.IsZero() {
			return m.cancelRestart(id)
		}
	}
	if rec.Activity.State == "" {
		return nil // Not yet observed. Never infer a dead host from a failed probe.
	}
	path := m.startAfterRestartPath(id)
	if interrupted {
		path = m.resumeAfterQuitPath(id)
	}
	resumedAt, resumed := resumedAfterQuitAt(path)
	if rec.Activity.State == domain.ActivityExited {
		if resumed && !resumedAt.Before(time.Unix(0, m.launchedAt.Load())) {
			return m.cancelRestart(id) // Stopped again after this launch resumed it.
		}
		return m.restartAgent(ctx, rec, path, interrupted)
	}
	if !resumed || rec.Activity.State != domain.ActivityIdle || rec.Metadata.LatestUserPromptAt.After(resumedAt) {
		return m.cancelRestart(id) // Already attached, active, or taken over by a person.
	}
	return m.finishRestart(ctx, rec, interrupted, info.ModTime())
}

func (m *Manager) restartAgent(ctx context.Context, rec domain.SessionRecord, path string, interrupted bool) error {
	id := rec.ID
	result, err := m.resumeAgentWithMode(ports.WithColdStart(ctx), id, true, nil, domain.NewSessionVersionMove(rec))
	if err != nil {
		if errors.Is(err, ports.ErrNativeHistoryUnavailable) || errors.Is(err, ErrNotResumable) || errors.Is(err, ports.ErrChatUsageLimited) {
			m.logResume("skipped: agent cannot resume", "sessionID", id, "reason", err)
			return m.cancelRestart(id)
		}
		return errors.Errorf("restart %s: %w", id, err)
	}
	if result.LiveReconnect {
		return m.cancelRestart(id)
	}
	m.logResume("restarted agent", "sessionID", id, "interrupted", interrupted)
	if err := m.noteResumedAfterQuit(path); err != nil {
		return err
	}
	return m.finishRestart(ctx, rec, interrupted, time.Time{})
}

func (m *Manager) finishRestart(ctx context.Context, rec domain.SessionRecord, interrupted bool, markerTime time.Time) error {
	id := rec.ID
	queued, err := m.restartQueuePending(ctx, rec)
	if err != nil {
		return err
	}
	if queued {
		if err := m.chat.DrainChatQueue(ctx, id); err != nil {
			return errors.Errorf("restart %s: drain queue: %w", id, err)
		}
	} else if interrupted {
		if markerTime.IsZero() {
			return nil // Only the next sweep may send the continuation.
		}
		// A retry after a lost acknowledgement must name the same durable message.
		key := "resume-after-quit:" + string(id) + ":" + markerTime.UTC().Format(time.RFC3339Nano)
		if err := m.SendWithClientMessageID(ctx, id, resumeAfterQuitMessage, key); err != nil && !errors.Is(err, ErrDeliveryUnconfirmed) {
			return err
		}
		m.logResume("asked the resumed agent to pick up where it left off", "sessionID", id)
	}
	return m.cancelRestart(id)
}

// A queued message is already an instruction. Drain it through the normal
// dispatcher instead of adding a synthetic continuation behind it.
func (m *Manager) restartQueuePending(ctx context.Context, rec domain.SessionRecord) (bool, error) {
	store, ok := m.store.(interface {
		conversationSettingsStore
		NextQueuedTurn(context.Context, string) (domain.QueuedTurn, error)
	})
	if !ok || rec.Mode != domain.SessionModeChat || m.chat == nil {
		return false, nil
	}
	conversation, err := store.ConversationForSession(ctx, rec.ID)
	if err != nil {
		return false, err
	}
	_, err = store.NextQueuedTurn(ctx, conversation.ID)
	if errors.Is(err, domain.ErrNoQueuedTurn) {
		return false, nil
	}
	return err == nil, err
}
