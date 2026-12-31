package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/persistenthost"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// relaunchLauncher fails the startup reconnect with err and accepts the full
// start that follows it.
type relaunchLauncher struct {
	recordingLauncher
	mu     sync.Mutex
	err    error
	checks []ChatStart
}

func (l *relaunchLauncher) StartChat(_ context.Context, cfg ChatStart) (ChatStarted, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.checks = append(l.checks, cfg)
	if cfg.ReconnectOnly {
		return ChatStarted{}, l.err
	}
	return ChatStarted{ProviderConversationID: "thread-1"}, nil
}

func (l *relaunchLauncher) fullStarts() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, check := range l.checks {
		if !check.ReconnectOnly {
			n++
		}
	}
	return n
}

// Only a confirmed missing host proves exit. A mismatch requires an explicit decision.
func TestStartupDoesNotReplaceAnIncompatibleHost(t *testing.T) {
	for _, tc := range []struct {
		name        string
		kind        domain.SessionKind
		err         error
		unavailable bool
	}{
		{"incompatible host", domain.KindOrchestrator,
			fmt.Errorf("%w: persistent ACP host: %w", ports.ErrChatRecoveryInconclusive, persistenthost.ErrIncompatible), true},
		{"permissions fixed", domain.KindOrchestrator,
			fmt.Errorf("%w: %w", ports.ErrChatHostNotRunning, ports.ErrChatLaunchChanged), true},
		{"host gone", domain.KindOrchestrator, ports.ErrChatHostNotRunning, false},
		{"worker launch changed", domain.KindWorker,
			ports.ErrChatLaunchChanged, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, st, _, _ := newLifecycleManager()
			m.dataDir = t.TempDir()
			m.backgroundContext = context.Background()
			m.startupChatRetryDelays = nil
			launcher := &relaunchLauncher{err: tc.err}
			m.chat = launcher
			st.sessions["mer-orch"] = domain.SessionRecord{
				ID: "mer-orch", ProjectID: "mer", Kind: tc.kind, Harness: domain.HarnessClaudeCode, Mode: domain.SessionModeChat,
				Metadata: domain.SessionMetadata{WorkspacePath: "/ws/orch", Branch: "ao/orch/root", ProviderConversationID: "thread-1", ControllerGeneration: "before-restart"},
				Activity: domain.Activity{State: domain.ActivityIdle},
			}
			if err := m.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			rec := st.sessions["mer-orch"]
			if launcher.fullStarts() != 0 || len(launcher.checks) != 1 || (m.SessionStatusReadiness(rec) == "unavailable") != tc.unavailable || (rec.Activity.State == domain.ActivityExited) == tc.unavailable {
				t.Fatalf("checks=%d state=%s readiness=%s", len(launcher.checks), rec.Activity.State, m.SessionStatusReadiness(rec))
			}
		})
	}
}

func TestStartupPreservesASubagentWhoseHostCannotBeAdopted(t *testing.T) {
	for name, metadata := range map[string]domain.SessionMetadata{
		"borrowed workspace": {ProviderConversationID: "thread-1"},
		"own workspace":      {WorkspacePath: "/ws/sub", Branch: "ao/sub/root", ProviderConversationID: "thread-1"},
	} {
		t.Run(name, func(t *testing.T) {
			launcher := &relaunchLauncher{err: fmt.Errorf("%w: persistent ACP host: %w", ports.ErrChatRecoveryInconclusive, persistenthost.ErrIncompatible)}
			m, st, _ := newChatManager(t, launcher)
			parent := subagentParent(t, st, ports.PermissionModeAuto)
			st.sessions["mer-sub"] = domain.SessionRecord{
				ID: "mer-sub", ProjectID: chatTestProject, Kind: domain.KindSubagent, ParentSessionID: parent.ID, Harness: domain.HarnessClaudeCode,
				Mode: domain.SessionModeChat, Metadata: metadata, Activity: domain.Activity{State: domain.ActivityIdle},
			}
			if err := m.checkSessionHealth(context.Background(), st.sessions["mer-sub"]); !errors.Is(err, persistenthost.ErrIncompatible) {
				t.Fatalf("startup check: %v", err)
			}
			if got := st.sessions["mer-sub"].Activity.State; got != domain.ActivityIdle {
				t.Fatalf("activity = %q, want unchanged", got)
			}
		})
	}
}

func TestStartupStopsASessionFromTheRemovedCloudSandbox(t *testing.T) {
	launcher := &relaunchLauncher{}
	m, st, _ := newChatManager(t, launcher)
	rec := domain.SessionRecord{
		ID: "mer-1", ProjectID: chatTestProject, Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Mode: domain.SessionModeChat,
		Metadata: domain.SessionMetadata{WorkspacePath: "/data/worktrees/.orchestrator-sandbox/mer/mer-1", Branch: "ao/mer-1/root", ProviderConversationID: "thread-1", ControllerGeneration: "before-restart"},
		Activity: domain.Activity{State: domain.ActivityIdle},
	}
	st.sessions["mer-1"] = rec
	if err := m.checkSessionHealth(context.Background(), rec); err != nil {
		t.Fatalf("startup check: %v", err)
	}
	if got := st.sessions["mer-1"].Activity.State; got != domain.ActivityExited {
		t.Fatalf("activity = %q, want exited", got)
	}
	if _, err := m.resumeChatController(context.Background(), "resume", rec, domain.ProjectRecord{}, workspaceInfo(rec), false, false, ""); !errors.Is(err, ports.ErrCloudSandboxRemoved) {
		t.Fatalf("resume = %v, want it refused", err)
	}
	if len(launcher.checks) != 0 {
		t.Fatalf("reached the agent: %+v", launcher.checks)
	}
}
