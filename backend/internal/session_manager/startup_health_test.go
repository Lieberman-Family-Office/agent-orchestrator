package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type healthCheckLauncher struct {
	recordingLauncher
	checks []ChatStart
	err    error
}

func (l *healthCheckLauncher) StartChat(_ context.Context, cfg ChatStart) (ChatStarted, error) {
	l.checks = append(l.checks, cfg)
	return ChatStarted{}, l.err
}

func TestStartupHealthNeverLaunchesStoppedSessions(t *testing.T) {
	ctx := context.Background()
	m, st, rt, ws := newLifecycleManager()
	launcher := &healthCheckLauncher{err: ports.ErrChatHostNotRunning}
	m.chat = launcher
	st.sessions["mer-chat"] = startupChatRecord()
	st.sessions["mer-tui"] = domain.SessionRecord{
		ID: "mer-tui", ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		Metadata: domain.SessionMetadata{WorkspacePath: "/ws/tui", Branch: "ao/tui/root", RuntimeHandleID: "dead"},
		Activity: domain.Activity{State: domain.ActivityIdle},
	}
	st.sessions["mer-saved"] = domain.SessionRecord{
		ID: "mer-saved", ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, IsTerminated: true,
		Metadata: domain.SessionMetadata{WorkspacePath: "/ws/saved", Branch: "ao/saved/root", AgentSessionID: "native"},
		Activity: domain.Activity{State: domain.ActivityExited},
	}
	st.worktrees["mer-saved"] = []domain.SessionWorktreeRecord{{SessionID: "mer-saved", RepoName: domain.RootWorkspaceRepoName, State: "removed"}}
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if rt.created != 0 || len(ws.restoreConfigs) != 0 {
		t.Fatalf("startup launched runtime or restored workspace: runtimes=%d restores=%d", rt.created, len(ws.restoreConfigs))
	}
	if len(launcher.checks) != 1 || !launcher.checks[0].ReconnectOnly {
		t.Fatalf("startup did not enforce reconnect-only: %+v", launcher.checks)
	}
	for _, id := range []domain.SessionID{"mer-chat", "mer-tui"} {
		if st.sessions[id].Activity.State != domain.ActivityExited || st.sessions[id].IsTerminated {
			t.Fatalf("%s must stay stopped and resumable: %+v", id, st.sessions[id])
		}
	}
	if !st.sessions["mer-saved"].IsTerminated || len(st.worktrees["mer-saved"]) != 1 {
		t.Fatal("startup changed a shutdown-saved session or its restore marker")
	}
}

type viewedHealthCheckLauncher struct {
	healthCheckLauncher
	viewed domain.SessionID
}

func (l *viewedHealthCheckLauncher) OpenChats() []domain.SessionID {
	return []domain.SessionID{l.viewed}
}

func TestStartupHealthChecksOpenChatFirst(t *testing.T) {
	for _, viewed := range []domain.SessionID{"mer-a", "mer-b", "mer-c"} {
		m, st, _, _ := newLifecycleManager()
		launcher := &viewedHealthCheckLauncher{healthCheckLauncher: healthCheckLauncher{err: ports.ErrChatHostNotRunning}, viewed: viewed}
		m.chat = launcher
		m.reconcileWorkers = 1
		for _, id := range []domain.SessionID{"mer-a", "mer-b", "mer-c"} {
			rec := startupChatRecord()
			rec.ID = id
			st.sessions[id] = rec
		}
		if err := m.ReconcileBackground(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(launcher.checks) != 3 {
			t.Fatalf("checks = %d, want 3", len(launcher.checks))
		}
		if got := launcher.checks[0].SessionID; got != viewed {
			t.Fatalf("first check = %s, want the viewed chat %s", got, viewed)
		}
	}
}

type lateViewLauncher struct {
	healthCheckLauncher
	store     *fakeStore
	published map[domain.SessionID]string
	mu        sync.Mutex
	viewed    domain.SessionID
	started   chan struct{}
	release   chan struct{}
}

func (l *lateViewLauncher) OpenChats() []domain.SessionID {
	l.mu.Lock()
	defer l.mu.Unlock()
	return []domain.SessionID{l.viewed}
}

func (l *lateViewLauncher) StartChat(ctx context.Context, cfg ChatStart) (ChatStarted, error) {
	if len(l.checks) == 0 {
		close(l.started)
		<-l.release
	}
	if _, err := l.healthCheckLauncher.StartChat(ctx, cfg); err != nil {
		return ChatStarted{}, err
	}
	rec := l.store.sessions[cfg.SessionID]
	if rec.ControllerOwner() != cfg.ExpectedControllerOwner || cfg.ControllerGeneration == "" || !cfg.ReconnectOnly {
		return ChatStarted{}, errors.New("invalid recovery owner")
	}
	rec.Metadata.ControllerGeneration = cfg.ControllerGeneration
	l.store.sessions[rec.ID] = rec
	started := ChatStarted{LiveReconnect: true, ProviderConversationID: cfg.ProviderConversationID, ControllerGeneration: cfg.ControllerGeneration}
	if _, err := cfg.ControllerReady(started); err != nil {
		return ChatStarted{}, err
	}
	l.published[rec.ID] = started.ControllerGeneration
	return started, nil
}

func (l *lateViewLauncher) HasLiveChatController(id domain.SessionID) bool {
	return l.published[id] != ""
}
func (l *lateViewLauncher) HasLiveChatGeneration(id domain.SessionID, generation string) bool {
	return generation != "" && l.published[id] == generation
}

func TestStartupHealthChecksAChatOpenedMidPassNext(t *testing.T) {
	m, st, _, _ := newLifecycleManager()
	launcher := &lateViewLauncher{healthCheckLauncher: healthCheckLauncher{err: ports.ErrChatHostNotRunning},
		started: make(chan struct{}), release: make(chan struct{})}
	m.chat = launcher
	m.reconcileWorkers = 1
	for _, id := range []domain.SessionID{"mer-a", "mer-b", "mer-c", "mer-d"} {
		rec := startupChatRecord()
		rec.ID = id
		st.sessions[id] = rec
	}
	done := make(chan error, 1)
	go func() { done <- m.ReconcileBackground(context.Background()) }()
	<-launcher.started
	launcher.mu.Lock()
	launcher.viewed = "mer-d"
	launcher.mu.Unlock()
	close(launcher.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var got []domain.SessionID
	for _, check := range launcher.checks {
		got = append(got, check.SessionID)
	}
	if want := []domain.SessionID{"mer-a", "mer-d", "mer-b", "mer-c"}; !slices.Equal(got, want) {
		t.Fatalf("checks = %v, want %v", got, want)
	}
}

func TestStartupHealthInconclusiveChatProbePreservesSession(t *testing.T) {
	m, st, rt, ws := newLifecycleManager()
	launcher := &healthCheckLauncher{err: ports.ErrChatRecoveryInconclusive}
	m.chat = launcher
	rec := domain.SessionRecord{ID: "mer-chat", ProjectID: "mer", Harness: domain.HarnessCodex, Mode: domain.SessionModeChat, Metadata: domain.SessionMetadata{WorkspacePath: "/ws/chat", Branch: "ao/chat/root", ProviderConversationID: "thread-1"}, Activity: domain.Activity{State: domain.ActivityActive}}
	st.sessions[rec.ID] = rec
	if err := m.checkSessionHealth(context.Background(), rec); !errors.Is(err, ports.ErrChatRecoveryInconclusive) {
		t.Fatalf("error=%v", err)
	}
	if st.sessions[rec.ID].Activity.State != domain.ActivityActive || rt.created != 0 || len(ws.restoreConfigs) != 0 {
		t.Fatal("uncertain probe changed activity or launched resources")
	}
}

func TestStartupHealthPreservesPublishedSetup(t *testing.T) {
	for _, scenario := range []string{"clean", "dirty", "committed", "runtime", "provider", "setup-done"} {
		t.Run(scenario, func(t *testing.T) {
			m, st, ws, _ := newGitTaskPreparationManager(t)
			rec, err := st.CreateSession(t.Context(), domain.SessionRecord{ProjectID: "mer", Kind: domain.KindWorker, Mode: domain.SessionModeTUI, Harness: domain.HarnessClaudeCode, ClientRequestID: "create-worker", ProvisionSteps: []domain.SessionProvisionStep{{ID: domain.SessionProvisionStepSetup, Status: domain.SessionProvisionStepRunning}}})
			if err != nil {
				t.Fatal(err)
			}
			root, err := ws.Create(t.Context(), ports.WorkspaceConfig{ProjectID: "mer", SessionID: rec.ID, Branch: "ao/login/root", BaseBranch: "main"})
			if err != nil {
				t.Fatal(err)
			}
			rec.Metadata.WorkspacePath, rec.Metadata.Branch, rec.Metadata.WorkspaceRepoPath = root.Path, root.Branch, root.RepoPath
			switch scenario {
			case "dirty":
				if err := os.WriteFile(filepath.Join(root.Path, "keep"), []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "committed":
				rec.ClientRequestCommitted = true
			case "runtime":
				rec.Metadata.RuntimeHandleID = "live-runtime"
			case "provider":
				rec.Metadata.ProviderConversationID = "live-provider"
			case "setup-done":
				rec.ProvisionSteps[0].Status = domain.SessionProvisionStepDone
			}
			st.sessions[rec.ID] = rec
			if err := m.checkSessionHealth(t.Context(), rec); !errors.Is(err, ErrWorkspaceWriterStopUnproven) {
				t.Fatalf("published setup must retain its writer fence: %v", err)
			}
			_, found := st.sessions[rec.ID]
			_, pathErr := os.Stat(root.Path)
			if !found || pathErr != nil {
				t.Fatalf("protected request or workspace lost: found=%v path=%v", found, pathErr)
			}
		})
	}
}

// flakyStartupLauncher fails reattach attempts until failures runs out, then
// reports a live controller the way a successful reconnect does.
type flakyStartupLauncher struct {
	recordingLauncher
	mu       sync.Mutex
	failures int
	err      error
	attempts []ChatStart
	attached bool
}

func (l *flakyStartupLauncher) StartChat(_ context.Context, cfg ChatStart) (ChatStarted, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.attempts = append(l.attempts, cfg)
	if l.failures != 0 {
		l.failures--
		return ChatStarted{}, l.err
	}
	l.attached = true
	return ChatStarted{}, nil
}

func (l *flakyStartupLauncher) HasLiveChatController(domain.SessionID) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.attached
}

func (l *flakyStartupLauncher) attemptCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.attempts)
}

func (l *flakyStartupLauncher) setAttached() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.attached = true
}

func startupChatRecord() domain.SessionRecord {
	return domain.SessionRecord{
		ID: "mer-chat", ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, Mode: domain.SessionModeChat,
		Metadata: domain.SessionMetadata{WorkspacePath: "/ws/chat", Branch: "ao/chat/root", ProviderConversationID: "thread-1", ControllerGeneration: "before-restart"},
		Activity: domain.Activity{State: domain.ActivityIdle},
	}
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

type recoveryLauncher struct {
	recordingLauncher
	start func(context.Context, ChatStart) error
}

func (l *recoveryLauncher) StartChat(ctx context.Context, cfg ChatStart) (ChatStarted, error) {
	return ChatStarted{}, l.start(ctx, cfg)
}

func TestRecoveryRetriesBeforeUnrelatedChecksFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, rt, _ := newLifecycleManager()
		m.reconcileWorkers = 2
		rec := startupChatRecord()
		st.sessions[rec.ID] = rec
		st.sessions["tui"] = domain.SessionRecord{ID: "tui", ProjectID: "mer", Metadata: domain.SessionMetadata{
			RuntimeHandleID: "tui", Branch: "main", WorkspacePath: "/ws/tui",
		}}
		blocked := &stubbornAliveRuntime{fakeRuntime: rt, entered: make(chan domain.SessionID, 1), release: make(chan struct{})}
		defer close(blocked.release)
		m.runtime = blocked
		launcher := &flakyStartupLauncher{failures: 1, err: ports.ErrChatRecoveryInconclusive}
		m.chat = launcher
		go func() { _ = m.ReconcileBackground(t.Context()) }()
		<-blocked.entered
		synctest.Wait()
		if _, ok := m.AcquireSessionInput(rec.ID); ok || !m.SessionMutationInProgress(rec.ID) {
			t.Fatal("retry backoff opened the session to input or the reaper")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if launcher.attemptCount() != 2 || m.SessionStatusReadiness(rec) != "ready" {
			t.Fatal("a blocked runtime delayed an unrelated chat retry")
		}
	})
}

func TestRecoveryDoesNotBlockOnAnotherSessionsInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, _, _ := newLifecycleManager()
		launcher := &healthCheckLauncher{}
		m.chat = launcher
		for _, id := range []domain.SessionID{"a", "b", "c"} {
			rec := startupChatRecord()
			rec.ID = id
			if id == "c" {
				rec.Kind, rec.Activity.State = domain.KindOrchestrator, domain.ActivityActive
			}
			st.sessions[id] = rec
		}
		release, ok := m.AcquireSessionInput("a")
		if !ok {
			t.Fatal("initial input refused")
		}
		defer release()
		go func() { _ = m.ReconcileBackground(t.Context()) }()
		synctest.Wait()
		if len(launcher.checks) != 2 || launcher.checks[0].SessionID != "c" || launcher.checks[1].SessionID != "b" {
			t.Fatalf("checks while a is draining: %+v", launcher.checks)
		}
		if !m.SessionMutationInProgress("a") {
			t.Fatal("draining session lost its fence")
		}
		release()
		synctest.Wait()
		if len(launcher.checks) != 3 || launcher.checks[2].SessionID != "a" {
			t.Fatal("drained session did not resume")
		}
	})
}

func TestRecoveryResumePromotesAndJoinsWithoutRelaunch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, _, ws := newLifecycleManager()
		for _, id := range []domain.SessionID{"a", "b", "c"} {
			rec := startupChatRecord()
			rec.ID = id
			st.sessions[id] = rec
		}
		launcher := &lateViewLauncher{store: st, published: make(map[domain.SessionID]string), started: make(chan struct{}), release: make(chan struct{})}
		m.chat = launcher
		done := make(chan error, 1)
		go func() { done <- m.ReconcileBackground(t.Context()) }()
		<-launcher.started
		time.Sleep(4 * time.Second) // The other pending worker already has four seconds of age.
		ctx, cancel := context.WithCancel(t.Context())
		abandoned := make(chan error, 1)
		go func() { _, err := m.ResumeAgentWithMode(ctx, "c"); abandoned <- err }()
		joined := make(chan RestoreResult, 1)
		go func() {
			result, err := m.ResumeAgentWithMode(t.Context(), "c")
			if err != nil {
				t.Errorf("join: %v", err)
			}
			joined <- result
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		close(launcher.release)
		if err := <-abandoned; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := <-joined; !got.LiveReconnect || got.Session.ID != "c" || got.Mode != RestoreModeNative || !launcher.HasLiveChatGeneration("c", got.Session.Metadata.ControllerGeneration) {
			t.Fatalf("wrong reconnect result: %+v", got)
		}
		if len(launcher.checks) != 3 || launcher.checks[1].SessionID != "c" || !launcher.checks[1].ReconnectOnly || len(ws.restoreConfigs) != 0 {
			t.Fatalf("Resume did not advance exactly one live check: %+v", launcher.checks)
		}
	})
}

func TestRecoveryBudgetIncludesQueueAndNeverOverlapsLateAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, _, _ := newLifecycleManager()
		first, queued := startupChatRecord(), startupChatRecord()
		first.ID, queued.ID = "first", "queued"
		st.sessions[first.ID], st.sessions[queued.ID] = first, queued
		var attempts []ChatStart
		release := make(chan struct{})
		m.chat = &recoveryLauncher{start: func(ctx context.Context, cfg ChatStart) error {
			attempts = append(attempts, cfg)
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 8*time.Second {
				t.Errorf("attempt deadline: %v", deadline)
			}
			<-ctx.Done()
			<-release
			return ctx.Err()
		}}
		done := make(chan error, 1)
		go func() { done <- m.ReconcileBackground(t.Context()) }()
		synctest.Wait()
		time.Sleep(31 * time.Second)
		synctest.Wait()
		if m.SessionStatusReadiness(queued) != "unavailable" || m.SessionMutationInProgress(queued.ID) {
			t.Error("queued check received a new deadline instead of expiring")
		}
		if m.SessionStatusReadiness(first) != "checking" || !m.SessionMutationInProgress(first.ID) {
			t.Error("canceled but unreleased attempt lost its fence")
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(attempts) != 1 || m.SessionStatusReadiness(first) != "unavailable" {
			t.Fatalf("attempts = %d, readiness = %s", len(attempts), m.SessionStatusReadiness(first))
		}
	})
}

func TestUnavailableChatResumeGetsFreshReconnectOnlyWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, _, ws := newLifecycleManager()
		rec := startupChatRecord()
		st.sessions[rec.ID] = rec
		launcher := &flakyStartupLauncher{failures: 3, err: context.DeadlineExceeded}
		m.chat = launcher
		if err := m.ReconcileBackground(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(31 * time.Second)
		synctest.Wait()
		if launcher.attemptCount() != 3 || m.SessionStatusReadiness(rec) != "unavailable" {
			t.Fatal("automatic recovery did not stop after three attempts")
		}
		result, err := m.ResumeAgentWithMode(t.Context(), rec.ID)
		if err != nil || !result.LiveReconnect || launcher.attemptCount() != 4 || !launcher.attempts[3].ReconnectOnly || len(ws.restoreConfigs) != 0 || len(launcher.turns) != 0 {
			t.Fatalf("Resume must only adopt the retained chat: err=%v checks=%d", err, launcher.attemptCount())
		}
	})
}

// Found in production: a 44 s disk stall at launch used up every chat's 30 s
// budget, and 21 running agents stayed disconnected until resumed by hand.
func TestRecoveryKeepsReattachingAfterStartupGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, rt, ws := newLifecycleManager()
		rec := startupChatRecord()
		st.sessions[rec.ID] = rec
		// Startup's three attempts and the first later window all fail.
		launcher := &flakyStartupLauncher{failures: 8, err: context.DeadlineExceeded}
		m.chat = launcher
		if err := m.ReconcileBackground(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if launcher.attemptCount() != 9 || m.SessionStatusReadiness(rec) != "ready" {
			t.Fatalf("attempts = %d, readiness = %s, want the chat reattached", launcher.attemptCount(), m.SessionStatusReadiness(rec))
		}
		for i, attempt := range launcher.attempts {
			if !attempt.ReconnectOnly {
				t.Fatalf("attempt %d may launch a provider: %+v", i, attempt)
			}
		}
		if rt.created != 0 || len(ws.restoreConfigs) != 0 {
			t.Fatal("reattaching launched resources")
		}
	})
}

func TestRecoveryManualResumesJoinBeforeInputDrains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, _, ws := newLifecycleManager()
		rec := startupChatRecord()
		st.sessions[rec.ID] = rec
		m.recordRecoveryResult(rec, context.DeadlineExceeded)
		launcher := &lateViewLauncher{store: st, published: make(map[domain.SessionID]string), started: make(chan struct{}), release: make(chan struct{})}
		m.chat = launcher
		release, ok := m.AcquireSessionInput(rec.ID)
		if !ok {
			t.Fatal("could not seed an admitted input")
		}
		close(launcher.release)
		results := make(chan RestoreResult, 2)
		for range 2 {
			go func() {
				result, err := m.ResumeAgentWithMode(t.Context(), rec.ID)
				if err != nil {
					t.Errorf("manual Resume: %v", err)
				}
				results <- result
			}()
			synctest.Wait()
		}
		if len(results) != 0 || len(launcher.checks) != 0 {
			t.Error("Resume returned or started before the input lease drained")
		}
		release()
		first, second := <-results, <-results
		generation := first.Session.Metadata.ControllerGeneration
		if !first.LiveReconnect || !second.LiveReconnect || second.Session.Metadata.ControllerGeneration != generation ||
			!launcher.HasLiveChatGeneration(rec.ID, generation) || len(launcher.checks) != 1 || len(ws.restoreConfigs) != 0 {
			t.Fatalf("manual callers did not share one exact adoption: checks=%d", len(launcher.checks))
		}
	})
}

func TestRecoveryManualAdmissionOutlivesFirstCallerButNotBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, _, _ := newLifecycleManager()
		rec := startupChatRecord()
		st.sessions[rec.ID] = rec
		m.recordRecoveryResult(rec, context.DeadlineExceeded)
		launcher := &healthCheckLauncher{}
		m.chat = launcher
		release, ok := m.AcquireSessionInput(rec.ID)
		if !ok {
			t.Fatal("initial input refused")
		}
		defer release()
		resume := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() { _, err := m.ResumeAgentWithMode(ctx, rec.ID); done <- err }()
			synctest.Wait()
			return done
		}
		ctx, cancel := context.WithCancel(t.Context())
		first := resume(ctx)
		time.Sleep(20 * time.Second)
		second := resume(t.Context())
		cancel()
		synctest.Wait()
		if !errors.Is(<-first, context.Canceled) || !m.SessionMutationInProgress(rec.ID) || len(second) != 0 {
			t.Fatal("canceling the first waiter canceled the shared admission")
		}
		time.Sleep(11 * time.Second)
		synctest.Wait()
		if len(second) == 0 || !errors.Is(<-second, context.DeadlineExceeded) || m.SessionMutationInProgress(rec.ID) || len(launcher.checks) != 0 {
			t.Fatal("input drain exceeded the shared verification budget or started a provider")
		}
	})
}

func TestRecoveryMissingHostResumeReportsAgentExited(t *testing.T) {
	m, st, _, ws := newLifecycleManager()
	rec := startupChatRecord()
	st.sessions[rec.ID] = rec
	m.recordRecoveryResult(rec, context.DeadlineExceeded)
	launcher := &claimedRecoveryLauncher{}
	var attempts int
	launcher.start = func(_ context.Context, cfg ChatStart) error {
		attempts++
		if !cfg.ReconnectOnly {
			t.Error("Resume launched a replacement")
		}
		return ports.ErrChatHostNotRunning
	}
	m.chat = launcher
	_, err := m.ResumeAgentWithMode(t.Context(), rec.ID)
	if !errors.Is(err, ErrAgentExited) || attempts != 1 || st.sessions[rec.ID].Activity.State != domain.ActivityExited || len(ws.restoreConfigs) != 0 {
		t.Fatalf("missing host: attempts=%d activity=%s err=%v", attempts, st.sessions[rec.ID].Activity.State, err)
	}
}

func TestQueuedRecoveryYieldsToStopAndRejectsOwnerChanges(t *testing.T) {
	for _, change := range []string{"stop", "generation", "branch", "permissions"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, st, _, _ := newLifecycleManager()
				rec := startupChatRecord()
				st.sessions[rec.ID] = rec
				launcher := &flakyStartupLauncher{failures: 1, err: context.DeadlineExceeded}
				m.chat = launcher
				if err := m.ReconcileBackground(t.Context()); err != nil {
					t.Fatal(err)
				}
				switch change {
				case "stop":
					if _, err := m.ExitAgent(t.Context(), rec.ID); err != nil {
						t.Fatal(err)
					}
				case "generation":
					rec.Metadata.ControllerGeneration = "replacement"
				case "branch":
					rec.Metadata.Branch = "other"
				case "permissions":
					rec.Metadata.Permissions = ports.PermissionModeAuto
				}
				if change != "stop" {
					// Publish the fake store update before the scheduler admits the next attempt.
					m.agentOpMu.Lock()
					st.sessions[rec.ID] = rec
					m.agentOpMu.Unlock()
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if launcher.attemptCount() != 1 || m.SessionMutationInProgress(rec.ID) {
					t.Fatal("retry retained ownership after a conflicting change")
				}
			})
		})
	}
}

type claimedRecoveryLauncher struct {
	recoveryLauncher
	liveGeneration string
}

func (l *claimedRecoveryLauncher) HasLiveChatGeneration(_ domain.SessionID, generation string) bool {
	return generation != "" && l.liveGeneration == generation
}

func (l *claimedRecoveryLauncher) HasLiveChatController(domain.SessionID) bool {
	return l.liveGeneration != ""
}

func TestRecoveryChecksExactPublicationAfterUncertainClaim(t *testing.T) {
	for _, outcome := range []string{"published", "claimed", "superseded", "verification-failed"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, st, _, _ := newLifecycleManager()
				rec := startupChatRecord()
				rec.Metadata.ControllerGeneration = "old"
				st.sessions[rec.ID] = rec
				launcher := &claimedRecoveryLauncher{}
				m.chat = launcher
				var checks []ChatStart
				launcher.start = func(_ context.Context, cfg ChatStart) error {
					checks = append(checks, cfg)
					if !cfg.ReconnectOnly || cfg.ControllerGeneration == "" || cfg.ExpectedControllerOwner != rec.ControllerOwner() {
						t.Error("attempt did not fence the observed owner and reserve its own generation")
					}
					rec.Metadata.ControllerGeneration = cfg.ControllerGeneration
					st.sessions[rec.ID] = rec
					if outcome == "verification-failed" {
						if len(checks) == 3 {
							st.getSessionErr = errors.New("verification read failed after claim")
						}
					} else if outcome == "published" || len(checks) == 2 {
						launcher.liveGeneration = cfg.ControllerGeneration
					} else if outcome == "superseded" {
						launcher.liveGeneration = "another-generation"
					}
					return context.DeadlineExceeded
				}
				if err := m.ReconcileBackground(t.Context()); err != nil {
					t.Fatal(err)
				}
				time.Sleep(3 * time.Second)
				synctest.Wait()
				want, readiness := 1, "ready"
				switch outcome {
				case "claimed":
					want = 2
				case "superseded":
					readiness = "unavailable"
				case "verification-failed":
					want, readiness = 3, "unavailable"
					st.getSessionErr = nil
				}
				if len(checks) != want || m.SessionStatusReadiness(rec) != readiness {
					t.Fatalf("attempts=%d readiness=%s", len(checks), m.SessionStatusReadiness(rec))
				}
				if outcome == "verification-failed" {
					launcher.liveGeneration = "wrong-generation"
					if m.SessionStatusReadiness(rec) != "unavailable" {
						t.Fatal("another generation cleared an uncertain claim")
					}
					launcher.liveGeneration = rec.Metadata.ControllerGeneration
					if m.SessionStatusReadiness(rec) != "ready" {
						t.Fatal("exact publication did not clear uncertainty")
					}
				}
			})
		})
	}
}

// A stall can let a claim commit and then time out both reads that would
// confirm it. The next attempt finds a generation it did not start from: its own.
func TestRecoveryRecognizesItsOwnUnconfirmedClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, _, _ := newLifecycleManager()
		rec := startupChatRecord()
		st.sessions[rec.ID] = rec
		launcher := &claimedRecoveryLauncher{}
		m.chat = launcher
		attempts := 0
		launcher.start = func(_ context.Context, cfg ChatStart) error {
			attempts++
			rec.Metadata.ControllerGeneration = cfg.ControllerGeneration
			st.sessions[rec.ID] = rec
			if attempts == 1 {
				st.getSessionErr = context.DeadlineExceeded
				return context.DeadlineExceeded
			}
			launcher.liveGeneration = cfg.ControllerGeneration
			return nil
		}
		if err := m.ReconcileBackground(t.Context()); err != nil {
			t.Fatal(err)
		}
		// The stall ends before the scheduler admits the next attempt.
		m.agentOpMu.Lock()
		st.getSessionErr = nil
		m.agentOpMu.Unlock()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if attempts != 2 || m.SessionStatusReadiness(rec) != "ready" {
			t.Fatalf("attempts = %d, readiness = %s, want the chat reattached", attempts, m.SessionStatusReadiness(rec))
		}
	})
}

func TestStartupChatCheckRetriesTransientFailure(t *testing.T) {
	for name, cause := range map[string]error{
		// The production failure: the check spent its deadline waiting for the writer.
		"deadline":     fmt.Errorf("reconcile conversation authentication: %w", context.DeadlineExceeded),
		"inconclusive": fmt.Errorf("persistent host: %w", ports.ErrChatRecoveryInconclusive),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m, st, rt, ws := newLifecycleManager()
			launcher := &flakyStartupLauncher{failures: 2, err: cause}
			m.chat = launcher
			m.startupChatRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
			rec := startupChatRecord()
			st.sessions[rec.ID] = rec
			if err := m.ReconcileBackground(ctx); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the retry to reattach", func() bool { return launcher.HasLiveChatController(rec.ID) })
			waitFor(t, "ready readiness", func() bool { return m.SessionStatusReadiness(st.sessions[rec.ID]) == "ready" })
			if got := launcher.attemptCount(); got != 3 {
				t.Fatalf("attempts = %d, want the startup check plus two retries", got)
			}
			for i, attempt := range launcher.attempts {
				if !attempt.ReconnectOnly {
					t.Fatalf("attempt %d may launch a provider: %+v", i, attempt)
				}
			}
			if rt.created != 0 || len(ws.restoreConfigs) != 0 || st.sessions[rec.ID].Activity != rec.Activity {
				t.Fatal("retry launched resources or changed activity")
			}
		})
	}
}

func TestStartupChatCheckDoesNotRetryPermanentFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, st, _, _ := newLifecycleManager()
	launcher := &flakyStartupLauncher{failures: -1, err: errors.New("provider rejected the permission mode")}
	m.chat = launcher
	m.startupChatRetryDelays = []time.Duration{time.Millisecond}
	rec := startupChatRecord()
	st.sessions[rec.ID] = rec
	if err := m.ReconcileBackground(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := launcher.attemptCount(); got != 1 {
		t.Fatalf("attempts = %d, want no retry", got)
	}
	if got := m.SessionStatusReadiness(st.sessions[rec.ID]); got != "unavailable" {
		t.Fatalf("readiness = %s, want unavailable so Resume is offered", got)
	}
}

func TestStartupChatCheckRetryStopsOnceReattached(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, st, _, _ := newLifecycleManager()
	launcher := &flakyStartupLauncher{failures: -1, err: ports.ErrChatRecoveryInconclusive}
	m.chat = launcher
	m.startupChatRetryDelays = []time.Duration{20 * time.Millisecond, time.Millisecond}
	rec := startupChatRecord()
	st.sessions[rec.ID] = rec
	if err := m.ReconcileBackground(ctx); err != nil {
		t.Fatal(err)
	}
	launcher.setAttached() // Resume reconnected before the first retry.
	time.Sleep(80 * time.Millisecond)
	if got := launcher.attemptCount(); got != 1 {
		t.Fatalf("attempts = %d, want the retry to leave a reattached chat alone", got)
	}
	if got := m.SessionStatusReadiness(st.sessions[rec.ID]); got != "ready" {
		t.Fatalf("readiness = %s, want the reattached chat settled as ready", got)
	}
}

func TestStartupChatCheckStaysCheckingWhileRetryPending(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, st, _, _ := newLifecycleManager()
	launcher := &flakyStartupLauncher{failures: 1, err: ports.ErrChatRecoveryInconclusive}
	m.chat = launcher
	m.startupChatRetryDelays = []time.Duration{100 * time.Millisecond}
	rec := startupChatRecord()
	st.sessions[rec.ID] = rec
	if err := m.ReconcileBackground(ctx); err != nil {
		t.Fatal(err)
	}
	// The startup attempt failed, but a reattach is scheduled: clients must show
	// a reconnect in progress, not offer Resume.
	if got := m.SessionStatusReadiness(st.sessions[rec.ID]); got != "checking" {
		t.Fatalf("readiness while a retry is pending = %s, want checking", got)
	}
	waitFor(t, "the retry to reattach", func() bool { return launcher.HasLiveChatController(rec.ID) })
	waitFor(t, "ready readiness", func() bool { return m.SessionStatusReadiness(st.sessions[rec.ID]) == "ready" })
}

func TestStartupChatCheckRetryGivesUpAfterSchedule(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, st, _, _ := newLifecycleManager()
	launcher := &flakyStartupLauncher{failures: -1, err: ports.ErrChatRecoveryInconclusive}
	m.chat = launcher
	m.startupChatRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	rec := startupChatRecord()
	st.sessions[rec.ID] = rec
	if err := m.ReconcileBackground(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "every scheduled retry", func() bool { return launcher.attemptCount() == 3 })
	time.Sleep(20 * time.Millisecond)
	if got := launcher.attemptCount(); got != 3 {
		t.Fatalf("attempts = %d, want one per scheduled delay", got)
	}
	if got := m.SessionStatusReadiness(st.sessions[rec.ID]); got != "unavailable" {
		t.Fatalf("readiness = %s, want unavailable so Resume is offered", got)
	}
}
