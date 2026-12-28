package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type coldBootChat struct {
	recordingLauncher
	mu           sync.Mutex
	attempts     map[domain.SessionID]int
	live         map[domain.SessionID]bool
	prompts      map[domain.SessionID][]string
	retry        domain.SessionID
	failure      error
	active, peak int
	firstFour    chan struct{}
}

func (c *coldBootChat) StartChat(ctx context.Context, cfg ChatStart) (ChatStarted, error) {
	if cfg.ReconnectOnly {
		return ChatStarted{}, ports.ErrChatHostNotRunning
	}
	c.mu.Lock()
	c.attempts[cfg.SessionID]++
	fail := cfg.SessionID == c.retry && c.attempts[c.retry] == 1
	c.active++
	if c.active == 4 && c.peak < 4 {
		close(c.firstFour)
	}
	c.peak = max(c.peak, c.active)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.active--
		c.mu.Unlock()
	}()
	select {
	case <-c.firstFour:
	case <-ctx.Done():
		return ChatStarted{}, ctx.Err()
	}
	if fail {
		return ChatStarted{}, c.failure
	}
	if cfg.HistoryMode != ports.ChatHistoryRequired || cfg.FreshIfProviderConversationMissing || cfg.ProviderConversationID == "" {
		return ChatStarted{}, fmt.Errorf("%s did not require native history", cfg.SessionID)
	}
	launcher := recordingLauncher{providerConversationID: cfg.ProviderConversationID}
	started, err := launcher.StartChat(ctx, cfg)
	if err == nil {
		c.mu.Lock()
		c.live[cfg.SessionID] = true
		c.mu.Unlock()
	}
	return started, err
}

func (c *coldBootChat) HasLiveChatController(id domain.SessionID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live[id]
}

func (c *coldBootChat) RelaySessionChatTurn(_ context.Context, id domain.SessionID, text, _ string, _ ports.MessageDeliveryOptions) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.live[id] {
		return "", ports.ErrChatHostNotRunning
	}
	c.prompts[id] = append(c.prompts[id], text)
	return "turn-" + string(id), nil
}

type coldQueueStore struct{ *fakeStore }

func (s coldQueueStore) NextQueuedTurn(context.Context, string) (domain.QueuedTurn, error) {
	return domain.QueuedTurn{TurnID: "waiting"}, nil
}

func TestColdBootAfterFailedUpgradeDrainsOnce(t *testing.T) {
	chat := &recordingLauncher{providerConversationID: "thread-existing"}
	m, st, _ := newChatManager(t, chat)
	seedChatResumeSession(st, domain.ActivityExited)
	rec := st.sessions["mer-1"]
	now := time.Now()
	rec.StaleBinary = &domain.SessionStaleBinary{Version: "new", SwitchFailedAt: &now}
	st.sessions[rec.ID] = rec
	st.conversations[rec.ID] = domain.ConversationRecord{ID: "saved", SessionID: rec.ID}
	m.store = coldQueueStore{st}
	if err := m.noteResumeAfterQuit(rec.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := m.ResumeAfterQuit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(chat.drained) != 1 || chat.drained[0] != rec.ID || len(chat.relayed) != 0 {
		t.Fatalf("want one drain without a continuation, got drains=%v prompts=%v", chat.drained, chat.relayed)
	}
}

func TestColdBootRestarts25ChatsWithoutSurvivingProviders(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st := sqlitetest.MustOpenAt(t, dir)
	before := time.Now().UTC().Add(-time.Hour)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: t.TempDir(), Config: testRoleAgents(), RegisteredAt: before}); err != nil {
		t.Fatal(err)
	}
	read := func(id domain.SessionID) domain.SessionRecord {
		t.Helper()
		rec, ok, err := st.GetSession(ctx, id)
		if err != nil || !ok {
			t.Fatalf("read %s: found=%t err=%v", id, ok, err)
		}
		return rec
	}
	var thread int
	seed := func(kind domain.SessionKind, state domain.ActivityState, archived bool) domain.SessionRecord {
		t.Helper()
		rec := startupChatRecord()
		rec.Kind, rec.Activity.State, rec.IsTerminated = kind, state, archived
		rec.CreatedAt, rec.UpdatedAt, rec.Activity.LastActivityAt = before, before, before
		rec.Metadata.WorkspacePath = t.TempDir()
		thread++
		rec.Metadata.ProviderConversationID = fmt.Sprintf("thread-%d", thread)
		created, err := st.CreateSession(ctx, rec)
		if err != nil {
			t.Fatal(err)
		}
		scope := domain.ConversationScopeSession
		if kind == domain.KindOrchestrator {
			scope = domain.ConversationScopeProject
		}
		if _, err := st.CreateConversation(ctx, "conv-"+string(created.ID), scope, created.ProjectID, created.ID, before); err != nil {
			t.Fatal(err)
		}
		return read(created.ID)
	}
	running := []domain.SessionRecord{seed(domain.KindOrchestrator, domain.ActivityIdle, false)}
	for i := range 24 {
		state := domain.ActivityIdle
		if i%3 == 0 {
			state = domain.ActivityActive
		}
		running = append(running, seed(domain.KindWorker, state, false))
	}
	stopped := seed(domain.KindWorker, domain.ActivityExited, false)
	archived := seed(domain.KindWorker, domain.ActivityIdle, true)
	asleep := seed(domain.KindWorker, domain.ActivityIdle, false)
	if ok, err := st.SetSessionHibernated(ctx, asleep.ID, asleep.Revision, &before); err != nil || !ok {
		t.Fatalf("hibernate %s: applied=%t err=%v", asleep.ID, ok, err)
	}
	chat := &coldBootChat{
		attempts: make(map[domain.SessionID]int), live: make(map[domain.SessionID]bool),
		prompts: make(map[domain.SessionID][]string), firstFour: make(chan struct{}),
		retry: running[1].ID, failure: errors.New("temporary provider failure"),
	}
	m := New(Deps{Store: st, Lifecycle: lifecycle.New(st, nil), Chat: chat, Agents: testAgentRegistry{}, DataDir: dir, ReconcileWorkers: 4})
	if err := m.NoteInterruptedWork(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.ReconcileBackground(ctx); err != nil {
		t.Fatal(err)
	}
	for _, rec := range running {
		if got := read(rec.ID); got.Activity.State != domain.ActivityExited || got.IsTerminated {
			t.Fatalf("%s after missing host: state=%s terminated=%t", rec.ID, got.Activity.State, got.IsTerminated)
		}
	}
	first, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := m.ResumeAfterQuit(first); !errors.Is(err, chat.failure) {
		t.Fatalf("first sweep: peak=%d err=%v, want transient failure", chat.peak, err)
	}
	if len(chat.live) != len(running)-1 || len(chat.prompts) != 0 || read(chat.retry).Activity.State != domain.ActivityExited {
		t.Fatalf("first sweep: live=%d attempts=%v prompts=%v", len(chat.live), chat.attempts, chat.prompts)
	}
	for range 3 {
		if err := m.ResumeAfterQuit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if chat.peak != 4 {
		t.Errorf("peak simultaneous provider starts = %d, want 4", chat.peak)
	}
	for _, rec := range running {
		got := read(rec.ID)
		want := 1
		if rec.ID == chat.retry {
			want++
		}
		if chat.attempts[rec.ID] != want || !chat.live[rec.ID] || got.Activity.State != domain.ActivityIdle || got.IsTerminated ||
			got.Metadata.ProviderConversationID != rec.Metadata.ProviderConversationID || got.Metadata.ControllerGeneration == rec.Metadata.ControllerGeneration {
			t.Errorf("%s: starts=%d live=%t state=%s owner=%+v", rec.ID, chat.attempts[rec.ID], chat.live[rec.ID], got.Activity.State, got.ControllerOwner())
		}
		prompts := chat.prompts[rec.ID]
		if rec.Activity.State == domain.ActivityActive {
			if len(prompts) != 1 || !strings.Contains(prompts[0], "Pick up where you left off") {
				t.Errorf("%s interrupted: want one continuation, got %q", rec.ID, prompts)
			}
		} else if len(prompts) != 0 {
			t.Errorf("%s idle: unexpected prompts %q", rec.ID, prompts)
		}
	}
	for _, rec := range []domain.SessionRecord{stopped, archived, asleep} {
		got := read(rec.ID)
		if chat.attempts[rec.ID] != 0 || len(chat.prompts[rec.ID]) != 0 || got.Activity.State != rec.Activity.State ||
			got.IsTerminated != rec.IsTerminated || (got.HibernatedAt != nil) != (rec.ID == asleep.ID) || got.ControllerOwner() != rec.ControllerOwner() {
			t.Errorf("%s: changed stopped, archived or hibernated session", rec.ID)
		}
	}
}
