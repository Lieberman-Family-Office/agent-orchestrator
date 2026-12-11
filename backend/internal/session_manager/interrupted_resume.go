package sessionmanager

import (
	"context"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
)

// ErrInterruptedStartChanged indicates that the selected start can no longer be confirmed.
var ErrInterruptedStartChanged = errors.New("interrupted start no longer matches the selected revision")

// ErrInterruptedSetup indicates that the project has Setup scripts that guarded resume cannot run.
var ErrInterruptedSetup = errors.New("guarded Resume does not run project Setup scripts")

type interruptedStartStore interface {
	ClaimInterruptedStart(context.Context, domain.SessionRecord, time.Time) (bool, error)
	CompleteInterruptedStart(context.Context, domain.SessionID, int64, string, time.Time) error
	HasInterruptedResumeReceipt(context.Context, domain.SessionID, int64, string) (bool, error)
}

type interruptedSelection struct {
	generation string
	project    domain.ProjectID
	created    time.Time
	revision   int64
	done       chan struct{}
	already    bool
}

// InterruptedStartRevision advertises selection, not permission to start a writer.
func InterruptedStartRevision(rec domain.SessionRecord) *int64 {
	if rec.IsTerminated || rec.IsTaskPreparation || rec.Kind != domain.KindWorker || rec.Mode != domain.SessionModeChat || rec.CreatedAt.IsZero() || rec.ProvisionState != domain.SessionProvisionFailed || rec.ProvisionError != interruptedProvisioningError {
		return nil
	}
	return &rec.Revision
}

// ResumeInterrupted resumes the selected interrupted start or confirms an earlier resume against the live controller.
func (m *Manager) ResumeInterrupted(ctx context.Context, id domain.SessionID, project domain.ProjectID, created time.Time, revision int64) (string, error) {
	s := &interruptedSelection{project: project, created: created, revision: revision, done: make(chan struct{})}
	_, err := m.resumeAgentGuarded(ctx, id, false, s, nil)
	if err != nil {
		return "", err
	}
	if s.already {
		return "already_resumed", nil
	}
	// The ordinary Resume returns on handoff. A serial batch waits for the actual start to settle.
	select {
	case <-s.done:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	rec, err := m.getRecord(ctx, id)
	if err != nil {
		return "", err
	}
	if err := m.confirmInterruptedResume(ctx, rec, s); err != nil {
		return "", err
	}
	return "resumed", nil
}

func (m *Manager) claimInterruptedStart(ctx context.Context, rec domain.SessionRecord) (domain.SessionRecord, error) {
	store, ok := m.store.(interruptedStartStore)
	if !ok {
		return domain.SessionRecord{}, errors.New("guarded Resume store unavailable")
	}
	applied, err := store.ClaimInterruptedStart(ctx, rec, m.clock())
	if err != nil {
		return domain.SessionRecord{}, err
	}
	if !applied {
		return domain.SessionRecord{}, ErrInterruptedStartChanged
	}
	rec, err = m.getRecord(ctx, rec.ID)
	if err == nil && m.provisionObserver != nil {
		m.provisionObserver(ctx, rec, domain.SessionProvisionProvisioning, nil)
	}
	return rec, err
}

func (m *Manager) completeInterruptedStart(ctx context.Context, id domain.SessionID, s *interruptedSelection) error {
	store, ok := m.store.(interruptedStartStore)
	if !ok {
		return errors.New("guarded Resume store unavailable")
	}
	if err := store.CompleteInterruptedStart(ctx, id, s.revision, s.generation, m.clock()); err != nil {
		return err
	}
	if m.provisionObserver != nil {
		rec, err := m.getRecord(ctx, id)
		if err != nil {
			return err
		}
		m.provisionObserver(ctx, rec, domain.SessionProvisionReady, nil)
	}
	return nil
}

func (m *Manager) confirmInterruptedResume(ctx context.Context, rec domain.SessionRecord, s *interruptedSelection) error {
	generation := rec.Metadata.ControllerGeneration
	if rec.ProjectID != s.project || !rec.CreatedAt.Equal(s.created) || rec.IsTerminated || rec.ProvisionState != domain.SessionProvisionReady || rec.Metadata.ProviderConversationID == "" || generation == "" {
		return ErrInterruptedStartChanged
	}
	store, ok := m.store.(interruptedStartStore)
	if !ok {
		return ErrInterruptedStartChanged
	}
	found, err := store.HasInterruptedResumeReceipt(ctx, rec.ID, s.revision, generation)
	if err != nil {
		return err
	}
	live, ok := m.chat.(interface {
		HasLiveChatGeneration(domain.SessionID, string) bool
	})
	if !found || !ok || !live.HasLiveChatGeneration(rec.ID, generation) {
		return ErrInterruptedStartChanged
	}
	return nil
}

func (m *Manager) checkInterruptedSelection(ctx context.Context, rec domain.SessionRecord, s *interruptedSelection) error {
	if rec.ProjectID != s.project || !rec.CreatedAt.Equal(s.created) || rec.IsTerminated || rec.Mode != domain.SessionModeChat || rec.Kind != domain.KindWorker || m.chat == nil {
		return ErrInterruptedStartChanged
	}
	// Observe a ready, owned controller. Never wake or reattach a session on replay.
	if rec.ProvisionState == domain.SessionProvisionReady {
		if err := m.confirmInterruptedResume(ctx, rec, s); err != nil {
			return err
		}
		s.already = true
		return nil
	}
	if InterruptedStartRevision(rec) == nil || rec.Revision != s.revision {
		return ErrInterruptedStartChanged
	}
	// The async path publishes the workspace before Setup and provider launch. Once it
	// has published either, daemon restart alone cannot prove that all writers stopped.
	md := rec.Metadata
	if md.WorkspacePath != "" || md.ControllerGeneration != "" || md.RuntimeLaunchID != "" || md.RuntimeHandleID != "" || md.AgentSessionID != "" || md.ProviderConversationID != "" || unfinishedWorkspaceSetup(rec) || m.chat.HasLiveChatController(rec.ID) {
		return ErrWorkspaceWriterStopUnproven
	}
	return nil
}
