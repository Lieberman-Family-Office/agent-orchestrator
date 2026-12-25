package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	browsersvc "github.com/aoagents/agent-orchestrator/backend/internal/service/browser"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestInterruptedResume(t *testing.T) {
	ctx := t.Context()
	st := sqlitetest.MustOpenAt(t, t.TempDir())
	provider := newIntegrationChatConversation("synthetic-thread")
	var starts, ids atomic.Int64
	chat := chatsvc.New(chatsvc.Options{Store: st, Sessions: st, NewID: func() string { return fmt.Sprintf("fixture-%d", ids.Add(1)) }, Drivers: integrationChatRegistry{domain.HarnessCodex: integrationChatDriver{harness: domain.HarnessCodex, start: func() ports.ChatConversation { starts.Add(1); return provider }}}, Log: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() { chat.StopAll(context.Background()) })
	launcher := integrationChatLauncher{service: chat}
	m, _, _ := newChatManager(t, launcher)
	m.store = st
	m.lcm = lifecycle.New(st, nil)
	m.dataDir = t.TempDir()
	m.workspace.(*fakeWorkspace).path = t.TempDir()
	m.browserCapabilities = browsersvc.NewAuthority()
	project := domain.ProjectRecord{ID: "mer", Path: t.TempDir(), Config: testRoleAgents()}
	if err := st.UpsertProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	seed := domain.SessionRecord{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, Mode: domain.SessionModeChat, ProvisionState: domain.SessionProvisionProvisioning, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	for _, followup := range []bool{false, true} {
		t.Run(fmt.Sprintf("crash before opening prompt, followup=%t", followup), func(t *testing.T) {
			partial, err := st.CreateSession(ctx, seed)
			if err != nil {
				t.Fatal(err)
			}
			if followup {
				if _, err := chat.QueueUserMessage(ctx, partial.ID, ports.ChatUserMessage{Text: "not the opening task", Origin: domain.MessageOriginHuman}); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.FailInterruptedProvisioning(ctx); err != nil {
				t.Fatal(err)
			}
			partial, err = m.getRecord(ctx, partial.ID)
			if err != nil {
				t.Fatal(err)
			}
			out, err := m.ResumeInterrupted(ctx, partial.ID, partial.ProjectID, partial.CreatedAt, partial.Revision)
			if !errors.Is(err, ErrInterruptedStartChanged) || out != "" || starts.Load() != 0 {
				t.Fatalf("outcome=%q err=%v starts=%d", out, err, starts.Load())
			}
			current, err := m.getRecord(ctx, partial.ID)
			if err != nil || current.Revision != partial.Revision || current.ProvisionState != domain.SessionProvisionFailed {
				t.Fatalf("refused resume mutated session: revision=%d state=%s err=%v", current.Revision, current.ProvisionState, err)
			}
		})
	}
	rec, err := st.CreateSession(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := launcher.QueueChatPrompt(ctx, rec.ID, "synthetic opening task", ports.PromptSender{}); err != nil {
		t.Fatal(err)
	}
	if err := m.FailInterruptedProvisioning(ctx); err != nil {
		t.Fatal(err)
	}
	rec, err = m.getRecord(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan func(), 1)
	m.runBackground = func(work func()) { gate <- work }
	resume := func() (string, error) {
		return m.ResumeInterrupted(ctx, rec.ID, rec.ProjectID, rec.CreatedAt, rec.Revision)
	}
	if _, err := m.ResumeInterrupted(ctx, rec.ID, rec.ProjectID, rec.CreatedAt, rec.Revision-1); !errors.Is(err, ErrInterruptedStartChanged) {
		t.Fatalf("stale selection: %v", err)
	}
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() { out, err := resume(); done <- result{out, err} }()
	var work func()
	select {
	case work = <-gate:
	case r := <-done:
		t.Fatalf("no admitted start: %+v", r)
	case <-time.After(10 * time.Second):
		t.Fatal("no start")
	}
	if _, err := resume(); !errors.Is(err, ErrResumeInProgress) {
		t.Fatalf("racing selection: %v", err)
	}
	work()
	r := <-done
	if r.err != nil || r.out != "resumed" {
		t.Fatalf("start: %+v", r)
	}
	// Discard the first acknowledgement. Reconcile against the same live incarnation.
	if out, err := resume(); err != nil || out != "already_resumed" {
		t.Fatalf("replay: %s %v", out, err)
	}
	if out, err := m.ResumeInterrupted(ctx, rec.ID, rec.ProjectID, rec.CreatedAt, rec.Revision-1); !errors.Is(err, ErrInterruptedStartChanged) || out != "" {
		t.Fatalf("unclaimed revision replay: %q %v", out, err)
	}
	// A replacement may retain the same provider thread. Its generation is not the selected attempt's.
	if err := st.ClaimChatControllerGeneration(ctx, rec.ID, "replacement-generation"); err != nil {
		t.Fatal(err)
	}
	if out, err := resume(); !errors.Is(err, ErrInterruptedStartChanged) || out != "" {
		t.Fatalf("replacement replay: %q %v", out, err)
	}
	conv, err := st.ConversationForSession(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := st.LoadConversationSnapshot(ctx, conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if starts.Load() != 1 || len(provider.sent) != 1 || provider.sent[0].Text != "synthetic opening task" || len(snapshot.Turns) != 1 || len(snapshot.Messages) != 1 {
		t.Fatalf("starts=%d provider deliveries=%d durable turns=%d messages=%d", starts.Load(), len(provider.sent), len(snapshot.Turns), len(snapshot.Messages))
	}
	t.Logf("starts=%d provider deliveries=%d durable turns=%d messages=%d; race refused, lost acknowledgement reconciled", starts.Load(), len(provider.sent), len(snapshot.Turns), len(snapshot.Messages))
}

func TestInterruptedResumeRefuses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*domain.SessionRecord, *domain.ProjectRecord)
		want   error
	}{
		{"unknown writer", func(r *domain.SessionRecord, _ *domain.ProjectRecord) { r.Metadata.WorkspacePath = "/unverified" }, ErrWorkspaceWriterStopUnproven},
		{"reserved generation", func(r *domain.SessionRecord, _ *domain.ProjectRecord) { r.Metadata.ControllerGeneration = "unknown" }, ErrWorkspaceWriterStopUnproven},
		{"user stopped", func(r *domain.SessionRecord, _ *domain.ProjectRecord) { r.IsTerminated = true }, ErrInterruptedStartChanged},
		{"ordinary failure", func(r *domain.SessionRecord, _ *domain.ProjectRecord) { r.ProvisionError = "git failed" }, ErrInterruptedStartChanged},
		{"setup script", func(_ *domain.SessionRecord, p *domain.ProjectRecord) { p.Config.PostCreate = []string{"false"} }, ErrInterruptedSetup},
		{"child setup script", func(_ *domain.SessionRecord, p *domain.ProjectRecord) { p.Kind = domain.ProjectKindWorkspace }, ErrInterruptedSetup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &recordingLauncher{}
			m, st, _ := newChatManager(t, l)
			rec := domain.SessionRecord{ID: "s", ProjectID: "mer", Kind: domain.KindWorker, Mode: domain.SessionModeChat, Harness: domain.HarnessCodex, Revision: 7, CreatedAt: time.Now(), ProvisionState: domain.SessionProvisionFailed, ProvisionError: interruptedProvisioningError}
			p := st.projects["mer"]
			tc.change(&rec, &p)
			st.sessions[rec.ID] = rec
			st.projects["mer"] = p
			if p.Kind == domain.ProjectKindWorkspace {
				st.workspaceRepo["mer"] = []domain.WorkspaceRepoRecord{{Name: "child", Setup: domain.WorkspaceRepoSetup{PostCreate: []string{"false"}}}}
			}
			_, err := m.ResumeInterrupted(context.Background(), rec.ID, rec.ProjectID, rec.CreatedAt, rec.Revision)
			if !errors.Is(err, tc.want) || len(l.started) != 0 || len(l.drained) != 0 {
				t.Fatalf("err=%v starts=%d drains=%d", err, len(l.started), len(l.drained))
			}
		})
	}
}
