package chat_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/acp"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/persistenthost"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

const (
	reconnectProviders = 25
	reconnectRunning   = 19
	settledTurns       = 54036 - 2
	settledMessages    = 133230 - 3
	settledActivities  = 218128 - 252
	siblingTurns       = 1
	activeHistory      = settledTurns - siblingTurns
)

type reconnectHost struct {
	Session      domain.SessionID
	Conversation string
	Provider     string
	Generation   string
	PID          int
	StartedAt    time.Time
	BoundTurn    string
	Turns        []string
}

type reconnectFixture struct {
	Dir       string
	Workspace string
	Scale     int
	Hosts     [reconnectProviders]reconnectHost
}

func replayReconnectPrompt(frame []byte, id, provider string, requestID json.RawMessage) {
	dir := os.Getenv("AO_TEST_CHAT_ACP_RELEASE")
	file, err := os.OpenFile(filepath.Join(dir, id+".receipts"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(2)
	}
	markers := regexp.MustCompile(`input-\d+-\d+;`).FindAllString(string(frame), -1)
	_, err = fmt.Fprintln(file, strings.Join(markers, ""))
	if file.Close() != nil || err != nil {
		os.Exit(2)
	}
	for _, step := range []struct{ gate, text string }{{"", "~"}, {"detached", "x"}, {"finish", ""}} {
		deadline := time.Now().Add(5 * time.Minute)
		for step.gate != "" {
			if _, err := os.Stat(filepath.Join(dir, step.gate)); err == nil {
				break
			} else if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
				os.Exit(2)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if step.text != "" {
			_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q}}}}`+"\n", provider, step.text)
		}
	}
	_, _ = fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`+"\n", requestID)
}

func TestLiveReconnectLoad(t *testing.T) {
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("AO_RECONNECT_LOAD") != "1" {
		t.Skip("GitHub-only retained-provider workload")
	}
	if os.Getenv("AO_RECONNECT_CHILD") == "1" {
		var fixture reconnectFixture
		if err := json.NewDecoder(os.Stdin).Decode(&fixture); err != nil {
			t.Fatal(err)
		}
		if fixture.Dir == "" || fixture.Dir != os.Getenv("AO_DATA_DIR") || (fixture.Scale != 1 && fixture.Scale != 2) {
			t.Fatal("unexpected reconnect fixture")
		}
		fixture.restart(t)
		return
	}
	for _, scale := range []int{1, 2} {
		t.Run(fmt.Sprintf("%dx", scale), func(t *testing.T) {
			var output bytes.Buffer
			defer func() {
				if !bytes.Contains(output.Bytes(), []byte("AO_RECONNECT_SAMPLE ")) {
					reconnectSample{Scale: scale, Failures: 1}.emit(t)
					t.Error("restart process produced no sample")
				}
			}()
			fixture := reconnectFixture{Dir: t.TempDir(), Workspace: t.TempDir(), Scale: scale}
			t.Setenv("AO_DATA_DIR", fixture.Dir)
			t.Setenv("AO_RUN_FILE", filepath.Join(fixture.Dir, "running.json"))
			fixture.prepare(t)
			if os.Getenv("AO_RECONNECT_EVICT") == "1" {
				// Drop only this closed synthetic database, never the runner's global page cache.
				cmd := exec.CommandContext(t.Context(), "python3", "-c", `import os, sys
with open(sys.argv[1], 'rb') as db:
    os.fsync(db.fileno())
    os.posix_fadvise(db.fileno(), 0, 0, os.POSIX_FADV_DONTNEED)`, filepath.Join(fixture.Dir, "ao.db"))
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("evict synthetic database pages: %v: %s", err, output)
				}
			}
			data, err := json.Marshal(fixture)
			if err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestLiveReconnectLoad$", "-test.timeout=4m")
			cmd.Env = append(os.Environ(), "AO_RECONNECT_CHILD=1")
			cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(data), &output, os.Stderr
			err = cmd.Run()
			fmt.Print(output.String())
			if err != nil {
				t.Fatalf("restart process: %v", err)
			}
		})
	}
}

// stallingStore stops answering session reads once the first claim is saved, so
// that claim cannot be confirmed. ao.db did this for 44 s at launch on 2026-12-26.
type stallingStore struct {
	*sqlite.Store
	length       time.Duration
	once         sync.Once
	began, ended chan struct{}
}

func (s *stallingStore) ClaimLiveChat(ctx context.Context, claim ports.LiveChatClaim, now time.Time) error {
	err := s.Store.ClaimLiveChat(ctx, claim, now)
	if err == nil {
		s.once.Do(func() {
			close(s.began)
			time.AfterFunc(s.length, func() { close(s.ended) })
		})
	}
	return err
}

func (s *stallingStore) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	select {
	case <-s.began:
		select {
		case <-s.ended:
		case <-ctx.Done():
			return domain.SessionRecord{}, false, fmt.Errorf("get session %s: %w", id, ctx.Err())
		}
	default:
	}
	return s.Store.GetSession(ctx, id)
}

type startupSendStore struct {
	*sqlite.Store
	read chan struct{}
	once sync.Once
}

func (s *startupSendStore) ConversationForSession(ctx context.Context, id domain.SessionID) (domain.ConversationRecord, error) {
	conversation, err := s.Store.ConversationForSession(ctx, id)
	s.once.Do(func() { close(s.read) })
	return conversation, err
}

func TestSendsDuringStartupWaitForTheOriginalChat(t *testing.T) {
	for _, method := range []string{"plain", "steer-or-send", "changed-provider", "changed-branch", "canceled", "overlap", "same-thread-upgrade"} {
		t.Run(method, func(t *testing.T) {
			st := openStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			provider := newSteerRecorder()
			rec, found, err := st.GetSession(ctx, testSession)
			if err != nil || !found {
				t.Fatalf("read session: %v", err)
			}
			if method == "same-thread-upgrade" {
				rec.Harness = domain.HarnessOpenCode
			}
			rec.Metadata.ProviderConversationID = provider.ProviderConversationID()
			rec.Metadata.WorkspacePath, rec.Metadata.Branch = t.TempDir(), "main"
			rec.Activity.State = domain.ActivityIdle
			if err := st.UpdateSession(ctx, rec); err != nil {
				t.Fatal(err)
			}
			conversation, err := st.CreateConversation(ctx, "original", domain.ConversationScopeSession, testProject, testSession, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var ids atomic.Int64
			observed := &startupSendStore{Store: st, read: make(chan struct{})}
			svc := chatsvc.New(chatsvc.Options{Store: observed, Sessions: st, Reader: fullSnapshotReader(st),
				Drivers: fakeRegistry{driver: fakeDriver{conv: provider}}, NewID: func() string { return fmt.Sprint(ids.Add(1)) }})
			defer svc.StopAll(context.Background())
			launcher := &reconnectLauncher{Service: svc}
			mgr := sessionmanager.New(sessionmanager.Deps{Store: st, Agents: launcher, Chat: launcher,
				Lifecycle: lifecycle.New(st, nil), DataDir: t.TempDir(), BackgroundContext: ctx})
			if err := mgr.ReconcileStartupSafety(ctx); err != nil {
				t.Fatal(err)
			}
			if method == "overlap" {
				release := svc.HoldSends(testSession)
				release()
			}
			request, abandon := context.WithCancel(ctx)
			defer abandon()
			sent := make(chan error, 1)
			go func() {
				if method == "plain" || method == "changed-provider" {
					sent <- mgr.Send(request, testSession, "early", nil)
					return
				}
				_, err := svc.SteerOrSend(request, testSession, ports.ChatUserMessage{Text: "early", ClientMessageID: "once"}, false)
				sent <- err
			}()
			select {
			case err := <-sent:
				t.Fatalf("send returned before startup could attach the controller: %v", err)
			case <-observed.read:
			case <-ctx.Done():
				t.Fatal("send never read its original conversation")
			}
			switch method {
			case "canceled":
				abandon()
			case "same-thread-upgrade":
				provider.providerConversationID = "ao-harness:opencode-v2:" + rec.Metadata.ProviderConversationID
				if err := st.MoveSessionHarness(ctx, rec, domain.HarnessOpenCodeV2, rec.Metadata.ProviderConversationID, provider.ProviderConversationID()); err != nil {
					t.Fatal(err)
				}
				rec.Harness, rec.Metadata.ProviderConversationID = domain.HarnessOpenCodeV2, provider.ProviderConversationID()
			case "changed-provider":
				provider.providerConversationID = "other-thread"
				if err := st.RebindUnansweredBranchProvider(ctx, conversation.ID, conversation.ActiveBranchID, rec.Metadata.ProviderConversationID, provider.ProviderConversationID()); err != nil {
					t.Fatal(err)
				}
				rec.Metadata.ProviderConversationID = provider.ProviderConversationID()
				if err := st.UpdateSession(ctx, rec); err != nil {
					t.Fatal(err)
				}
			case "changed-branch":
				branch := domain.ConversationBranch{ID: "other", ConversationID: conversation.ID, SessionID: testSession,
					ParentBranchID: conversation.ActiveBranchID, ProviderConversationID: rec.Metadata.ProviderConversationID,
					ProviderScopeID: "other-scope", CreatedAt: time.Now()}
				if err := st.CreateAndActivateConversationBranch(ctx, testSession, branch, "other-generation", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := svc.Start(ctx, chatsvc.StartConfig{SessionID: testSession, ProjectID: testProject,
				Harness: rec.Harness, WorkspacePath: rec.Metadata.WorkspacePath, ProviderConversationID: rec.Metadata.ProviderConversationID}); err != nil {
				t.Fatal(err)
			}
			if err := mgr.ReconcileBackground(ctx); err != nil {
				t.Fatal(err)
			}
			err = <-sent
			if method == "canceled" || strings.HasPrefix(method, "changed-") {
				want := chatsvc.ErrControllerHandoff
				if method == "canceled" {
					want = context.Canceled
				}
				if !errors.Is(err, want) || provider.sendCallCount() != 0 {
					t.Fatalf("expected %v and no dispatch: %v, calls=%d", want, err, provider.sendCallCount())
				}
			} else if err != nil || provider.sendCallCount() != 1 {
				t.Fatalf("early send: %v, provider calls: %d, want one", err, provider.sendCallCount())
			}
		})
	}
}

func TestLiveReconnectThroughStall(t *testing.T) {
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("AO_RECONNECT_LOAD") != "1" {
		t.Skip("GitHub-only retained-provider workload")
	}
	fixture := reconnectFixture{Dir: t.TempDir(), Workspace: t.TempDir(), Scale: 1}
	t.Setenv("AO_DATA_DIR", fixture.Dir)
	t.Setenv("AO_RUN_FILE", filepath.Join(fixture.Dir, "running.json"))
	fixture.prepare(t)
	// One stall ends inside the 30 s startup window, the other outlasts it.
	for _, length := range []time.Duration{12 * time.Second, 44 * time.Second} {
		t.Run(length.String(), func(t *testing.T) { fixture.restartThroughStall(t, length) })
	}
}

// restartThroughStall restarts the daemon side over the same live providers and
// requires every one to come back without a Resume.
func (f *reconnectFixture) restartThroughStall(t *testing.T, length time.Duration) {
	st, err := sqlite.Open(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	stalled := &stallingStore{Store: st, length: length, began: make(chan struct{}), ended: make(chan struct{})}
	svc := f.serviceOver(t, true, st, stalled)
	defer closeReconnectService(t, svc, st)
	launcher := &reconnectLauncher{Service: svc, started: time.Now(), positions: make(map[domain.SessionID]int), queue: make([]float64, reconnectProviders)}
	for i, h := range f.Hosts {
		launcher.positions[h.Session] = i
	}
	manager := sessionmanager.New(sessionmanager.Deps{Store: stalled, Agents: launcher, Chat: launcher, DataDir: f.Dir,
		Lifecycle: lifecycle.New(stalled, nil), ReconcileWorkers: 4, BackgroundContext: t.Context()})
	ctx, cancel := context.WithTimeout(t.Context(), length+2*time.Minute)
	defer cancel()
	readiness := func() map[string][]domain.SessionID {
		found := make(map[string][]domain.SessionID)
		for _, h := range f.Hosts {
			rec, ok, err := st.GetSession(t.Context(), h.Session)
			if err != nil || !ok {
				t.Fatalf("load session %s: %v", h.Session, err)
			}
			state := manager.SessionStatusReadiness(rec)
			found[state] = append(found[state], h.Session)
		}
		return found
	}
	pass := make(chan error, 1)
	go func() { pass <- manager.ReconcileBackground(t.Context()) }()
	select {
	case <-stalled.ended:
	case <-ctx.Done():
		t.Fatal("no claim was saved, so nothing stalled")
	}
	// Past the startup window every agent has been given up on, so only the
	// background retry can bring it back.
	if got := readiness(); length > 30*time.Second && len(got["unavailable"]) != reconnectProviders {
		t.Fatalf("after a %s stall: %v, want all %d unavailable", length, got, reconnectProviders)
	}
	for got := readiness(); len(got["ready"]) != reconnectProviders; got = readiness() {
		select {
		case <-ctx.Done():
			t.Fatalf("not reconnected %s after launch: checking %v, unavailable %v", time.Since(launcher.started).Round(time.Second), got["checking"], got["unavailable"])
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Logf("all %d providers reattached %s after launch in %d attempts", reconnectProviders, time.Since(launcher.started).Round(time.Second), launcher.attempts.Load())
	if err := <-pass; err != nil {
		t.Fatal(err)
	}
	f.verifyAttached(ctx, t, svc, st)
}

func (f *reconnectFixture) service(t *testing.T, restart bool) (*chatsvc.Service, *sqlite.Store) {
	t.Helper()
	st, err := sqlite.Open(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	return f.serviceOver(t, restart, st, st), st
}

func (f *reconnectFixture) serviceOver(t *testing.T, restart bool, st *sqlite.Store, store interface {
	chatsvc.Store
	chatsvc.SessionReader
}) *chatsvc.Service {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := acp.Config{
		Harness:      domain.HarnessOpenCode,
		Capabilities: productionCaps(),
		Probe:        func(context.Context) error { return nil },
		Launch: func(_ context.Context, cfg acp.LaunchConfig) (acp.Launch, error) {
			if restart {
				return acp.Launch{}, errors.New("replacement provider launch forbidden")
			}
			return acp.Launch{
				Command: exe,
				Args:    []string{"-test.run=^TestACPReplayProviderHelper$"},
				Env: map[string]string{
					"AO_TEST_CHAT_ACP_REPLAY":  "1",
					"AO_TEST_CHAT_ACP_LOAD_ID": string(cfg.SessionID),
					"AO_TEST_CHAT_ACP_RELEASE": f.Dir,
				},
			}, nil
		},
	}
	var ids atomic.Uint64
	started := time.Now().UnixNano() // Two restarts over one database must not reuse ids.
	return chatsvc.New(chatsvc.Options{
		Store:    store,
		Reader:   fullSnapshotReader(st),
		Sessions: store,
		DataDir:  f.Dir,
		Drivers:  fakeRegistry{driver: acp.New(cfg, slog.New(slog.DiscardHandler))},
		Activity: &recordingActivity{},
		NewID:    func() string { return fmt.Sprintf("load-%d-%d", started, ids.Add(1)) },
	})
}

func closeReconnectService(t *testing.T, svc *chatsvc.Service, st *sqlite.Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	svc.StopAll(ctx)
	if err := st.Close(); err != nil {
		t.Error(err)
	}
}

func (f *reconnectFixture) config(i int) chatsvc.StartConfig {
	h := &f.Hosts[i]
	cfg := chatsvc.StartConfig{
		SessionID: h.Session, ProjectID: testProject, Kind: domain.KindWorker, Harness: domain.HarnessOpenCode,
		DataDir: f.Dir, WorkspacePath: f.Workspace, ProviderConversationID: h.Provider, ReconnectOnly: h.Provider != "",
	}
	if i == 0 {
		cfg.Kind = domain.KindOrchestrator
	}
	return cfg
}

func reconnectMessage(i, j int) ports.ChatUserMessage {
	return ports.ChatUserMessage{Text: fmt.Sprintf("input-%d-%d;", i, j), ClientMessageID: fmt.Sprintf("client-%d-%d", i, j)}
}

func (f *reconnectFixture) prepare(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	svc, st := f.service(t, false)
	defer func() {
		if st != nil {
			closeReconnectService(t, svc, st)
		}
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for _, h := range f.Hosts {
			if h.Session != "" {
				wg.Go(func() {
					if err := persistenthost.ShutdownQuick(ctx, f.Dir, string(h.Session)); err != nil {
						t.Errorf("shutdown %s: %v", h.Session, err)
					}
				})
			}
		}
		wg.Wait()
	})
	now := time.Now().UTC()
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: string(testProject), Path: f.Workspace, RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	for i := range 75 {
		id := domain.SessionID(fmt.Sprintf("p1-%d", i+1))
		kind := domain.KindWorker
		if i == 0 {
			kind = domain.KindOrchestrator
		}
		if _, err := st.CreateSession(ctx, domain.SessionRecord{
			ID: id, ProjectID: testProject, Kind: kind, Harness: domain.HarnessOpenCode,
			Mode: domain.SessionModeChat, CreatedAt: now, UpdatedAt: now,
			Metadata: domain.SessionMetadata{WorkspacePath: f.Workspace, Branch: "main"},
		}); err != nil {
			t.Fatal(err)
		}
		if i >= reconnectProviders {
			continue
		}
		h := &f.Hosts[i]
		h.Session = id
		c, err := svc.Start(ctx, f.config(i))
		if err != nil {
			t.Fatalf("start %s: %v", id, err)
		}
		host := readReplayDescriptor(t, f.Dir, id)
		h.PID, h.StartedAt = host.PID, host.StartedAt
		h.Provider, h.Generation, h.Conversation = c.ProviderConversationID(), c.Generation(), c.ConversationID()
	}
	initial, stopInitial := context.WithTimeout(ctx, 15*time.Second)
	defer stopInitial()
	for _, h := range f.Hosts {
		awaitACPReplay(initial, t, "initial controller event for "+string(h.Session), func() bool {
			events, err := st.ProviderEventsSince(initial, h.Conversation, 0, 1)
			if err != nil {
				t.Fatal(err)
			}
			return len(events) == 1
		})
	}
	f.seedHistory(ctx, t)
	verified := time.Now().UTC()
	if err := st.RecordAccount(ctx, f.Hosts[0].Conversation, domain.ConversationAccount{AuthenticationState: "authenticated", AuthVerifiedAt: &verified}, verified); err != nil {
		t.Fatal(err)
	}
	deltas, unsubscribe := svc.SubscribeChatDeltas()
	defer unsubscribe()
	for i := range reconnectRunning {
		h := &f.Hosts[i]
		count := 2
		if i > 0 && i <= 4 {
			count++
		}
		for j := range count {
			turn, err := svc.Send(ctx, h.Session, reconnectMessage(i, j))
			if err != nil || turn.ID == "" || (j == 0 && turn.ProviderTurnID == "") || (j > 0 && turn.State != domain.TurnStateQueued) {
				t.Fatalf("send %d/%d state=%s: %v", i, j, turn.State, err)
			}
			if j == 0 {
				h.BoundTurn = turn.ProviderTurnID
			}
			h.Turns = append(h.Turns, turn.ID)
		}
	}
	project, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	for range reconnectRunning {
		select {
		case delta := <-deltas:
			if delta.Delta != "~" {
				t.Fatal("unexpected initial projection")
			}
		case <-project.Done():
			t.Fatal(project.Err())
		}
	}
	if err := st.UpsertActivity(ctx, f.Hosts[0].Conversation, f.Hosts[0].BoundTurn, domain.ConversationActivity{
		ID: "live-command", ProviderItemID: "live-command", Kind: domain.ActivityKindCommand,
		Status: domain.ActivityStatusRunning, Detail: []byte(`{}`),
	}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	closeReconnectService(t, svc, st)
	st = nil
	if err := os.WriteFile(filepath.Join(f.Dir, "detached"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, h := range f.Hosts[:reconnectRunning] {
		awaitACPReplay(project, t, "offline updates in host journal", func() bool {
			raw, err := os.ReadFile(filepath.Join(f.Dir, "chat-hosts", string(h.Session), "acp-prompt.journal"))
			return err == nil && bytes.Count(raw, []byte{'\n'}) == 2
		})
	}
}

func (f *reconnectFixture) seedHistory(ctx context.Context, t *testing.T) {
	t.Helper()
	db, err := sql.Open("ao-sqlite", "file:"+filepath.Join(f.Dir, "ao.db")+"?_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	exec := func(want int, query string, args ...any) {
		t.Helper()
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != int64(want) {
			t.Fatalf("seeded %d rows, want %d: %v", n, want, err)
		}
	}
	for _, h := range f.Hosts {
		exec(1, `UPDATE sessions SET provider_conversation_id=? WHERE id=?`, h.Provider, h.Session)
	}
	h := f.Hosts[0]
	at := time.Now().UTC()
	exec(75-reconnectProviders, `UPDATE sessions SET hibernated_at=? WHERE provider_conversation_id=''`, at)
	exec(1, `UPDATE sessions SET activity_state='active' WHERE id=?`, h.Session)
	turns, messages := settledTurns*f.Scale, settledMessages*f.Scale
	activities, completions := settledActivities*f.Scale, 40184*f.Scale
	var parent any
	for i := range 8 {
		branch := fmt.Sprintf("branch-%d", i)
		exec(1, `INSERT INTO conversation_branches(id,conversation_id,session_id,provider_conversation_id,parent_branch_id,fork_after_sequence,provider_scope_id,provider_ids_scoped,created_at)
			SELECT ?,id,current_session_id,?,?,?,active_branch_id,1,? FROM conversations WHERE id=?`,
			branch, h.Provider, parent, i*15000*f.Scale, at, h.Conversation)
		parent = branch
	}
	exec(1, `UPDATE conversation_branches SET parent_branch_id='branch-6',fork_after_sequence=? WHERE id=(SELECT active_branch_id FROM conversations WHERE id=?)`, 105000*f.Scale, h.Conversation)
	exec(1, `UPDATE conversations SET latest_sequence=? WHERE id=?`, turns*10+251, h.Conversation)
	exec(turns, `WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<?)
		INSERT INTO conversation_turns(id,conversation_id,handled_by_session_id,provider_turn_id,controller_generation,state,requested_at,started_at,completed_at,branch_id,provider_input_text)
		SELECT 'old-'||n,c.id,c.current_session_id,'provider-'||n,CASE WHEN n>? THEN ? ELSE 'previous' END,'completed',?,?,?,
		CASE WHEN n<=? THEN 'branch-'||((n-1)/?) WHEN n<=? THEN 'branch-7' ELSE c.active_branch_id END,printf('%-1024s','synthetic input '||n)
		FROM seq CROSS JOIN conversations c WHERE c.id=?`, turns, turns-completions, h.Generation, at, at, at, 10500*f.Scale, 1500*f.Scale, (10500+siblingTurns)*f.Scale, h.Conversation)
	exec(messages, `INSERT INTO conversation_messages(id,conversation_id,turn_id,branch_id,sequence,role,origin,text,created_at,updated_at)
		SELECT 'msg-'||t.id||'-'||m,t.conversation_id,t.id,t.branch_id,10*t.rowid-9+m,
		CASE m WHEN 0 THEN 'user' ELSE 'assistant' END,CASE m WHEN 0 THEN 'human' ELSE 'provider' END,
		printf('%-512s',t.id),t.requested_at,t.requested_at FROM conversation_turns t CROSS JOIN (SELECT 0 m UNION ALL SELECT 1 UNION ALL SELECT 2)
		WHERE t.conversation_id=? AND (m<2 OR t.rowid<=?)`, h.Conversation, messages-2*turns)
	exec(activities, `INSERT INTO conversation_activities(id,conversation_id,turn_id,branch_id,sequence,kind,status,detail_json,created_at,updated_at)
		SELECT 'act-'||t.id||'-'||a,t.conversation_id,t.id,t.branch_id,10*t.rowid-6+a,'command','completed',
		json_object('command',printf('%-256s',t.id)),t.requested_at,t.requested_at FROM conversation_turns t
		CROSS JOIN (SELECT 0 a UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4)
		WHERE t.conversation_id=? AND (a<4 OR t.rowid<=?)`, h.Conversation, activities-4*turns)
	exec(251, `WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<251)
		INSERT INTO conversation_activities(id,conversation_id,branch_id,sequence,kind,status,detail_json,created_at,updated_at)
		SELECT 'turnless-'||n,id,active_branch_id,?+n,CASE WHEN n<=177 THEN 'plan' ELSE 'reasoning' END,'running','{}',?,? FROM conversations CROSS JOIN seq WHERE id=?`, turns*10, at, at, h.Conversation)
	exec(completions, `INSERT INTO conversation_provider_events(conversation_id,session_id,branch_id,provider_event_id,method,payload_json,received_at)
		SELECT conversation_id,handled_by_session_id,branch_id,'event-'||id,'turn.completed',
		json_object('providerTurnId',provider_turn_id,'providerConversationId',?,'turnState','completed'),completed_at
		FROM conversation_turns WHERE conversation_id=? AND controller_generation=?`, h.Provider, h.Conversation, h.Generation)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

type reconnectSample struct {
	Scale         int       `json:"scale"`
	Selected      float64   `json:"selected_ms"`
	AllReady      float64   `json:"all_ready_ms"`
	AllocBytes    uint64    `json:"alloc_bytes"`
	Ready         int       `json:"ready"`
	Failures      int       `json:"failures"`
	FirstProgress float64   `json:"first_progress_ms"`
	Replay        float64   `json:"replay_ms"`
	Drain         float64   `json:"drain_ms"`
	Queue         []float64 `json:"queue_ms"`
	Summary       []float64 `json:"summary_ms"`
	Send          []float64 `json:"send_ms"`
}

func reconnectMS(start time.Time) float64 {
	return float64(time.Since(start)) / float64(time.Millisecond)
}

func (sample reconnectSample) emit(t *testing.T) {
	if t.Failed() && sample.Failures == 0 {
		sample.Failures++
	}
	if sample.Ready != reconnectProviders {
		sample.AllReady = 0
	}
	data, err := json.Marshal(sample)
	if err != nil {
		t.Error(err)
		return
	}
	fmt.Printf("AO_RECONNECT_SAMPLE %s\n", data)
}

// Run the real manager, including admission and generation verification. The
// fixture provides the same narrow launcher bridge as the desktop daemon.
type reconnectLauncher struct {
	*chatsvc.Service
	started   time.Time
	positions map[domain.SessionID]int
	queue     []float64
	attempts  atomic.Int32
}

func (l *reconnectLauncher) Agent(domain.AgentHarness) (ports.Agent, bool) { return nil, false }
func (l *reconnectLauncher) QueueChatPrompt(context.Context, domain.SessionID, string, ports.PromptSender) (string, error) {
	return "", errors.New("unexpected opening prompt during recovery")
}
func (l *reconnectLauncher) DrainChatQueue(ctx context.Context, id domain.SessionID) error {
	return l.DrainQueued(ctx, id)
}
func (l *reconnectLauncher) StartChat(ctx context.Context, cfg sessionmanager.ChatStart) (sessionmanager.ChatStarted, error) {
	i, ok := l.positions[cfg.SessionID]
	if !ok || !cfg.ReconnectOnly || cfg.ControllerGeneration == "" {
		return sessionmanager.ChatStarted{}, errors.New("unexpected startup launch")
	}
	l.attempts.Add(1)
	l.queue[i] = reconnectMS(l.started)
	return l.Service.StartChat(ctx, cfg)
}

func (f *reconnectFixture) restart(t *testing.T) {
	sample := reconnectSample{Scale: f.Scale, Queue: make([]float64, reconnectProviders)}
	defer func() { sample.emit(t) }()
	svc, st := f.service(t, true)
	defer closeReconnectService(t, svc, st)
	summaries := sessionsvc.NewWithDeps(sessionsvc.Deps{Store: st, DataDir: f.Dir})
	deltas, unsubscribe := svc.SubscribeChatDeltas()
	defer unsubscribe()
	launcher := &reconnectLauncher{Service: svc, positions: make(map[domain.SessionID]int), queue: sample.Queue}
	pending := make(map[domain.SessionID]domain.SessionRecord)
	for i, host := range f.Hosts {
		launcher.positions[host.Session] = i
		rec, found, err := st.GetSession(t.Context(), host.Session)
		if err != nil || !found {
			t.Fatalf("load session %s: %v", host.Session, err)
		}
		pending[host.Session] = rec
	}
	manager := sessionmanager.New(sessionmanager.Deps{Store: st, Agents: launcher, Chat: launcher, DataDir: f.Dir,
		Lifecycle: lifecycle.New(st, nil), ReconcileWorkers: 4, BackgroundContext: t.Context()})
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	started := time.Now()
	ctx, cancel := context.WithDeadline(t.Context(), started.Add(30*time.Second))
	defer cancel()
	launcher.started = started
	pass := make(chan error, 1)
	go func() { pass <- manager.ReconcileBackground(ctx) }()
	var traffic sync.WaitGroup
	var trafficFailures atomic.Int32
	traffic.Go(func() {
		page, total, err := svc.SessionHistory(ctx, f.Hosts[0].Session, 0, 1)
		if err != nil || len(page) != 1 || total != activeHistory*f.Scale {
			t.Errorf("concurrent history: page=%d total=%d: %v", len(page), total, err)
			trafficFailures.Add(1)
		}
	})
	traffic.Go(func() {
		for range 10 {
			begin := time.Now()
			page, err := summaries.ListPage(ctx, sessionsvc.ListFilter{Summary: true})
			if err != nil || len(page.Sessions) != 75 {
				t.Errorf("summary returned %d sessions: %v", len(page.Sessions), err)
				trafficFailures.Add(1)
			}
			sample.Summary = append(sample.Summary, reconnectMS(begin))
		}
	})
	sample.Send = make([]float64, reconnectProviders-reconnectRunning)
	progress := make(chan time.Time, reconnectRunning)
	traffic.Go(func() {
		defer close(progress)
		pending := make(map[domain.SessionID]string)
		for _, h := range f.Hosts[:reconnectRunning] {
			pending[h.Session] = h.Turns[0]
		}
		for len(pending) != 0 {
			select {
			case delta, ok := <-deltas:
				if !ok {
					return
				}
				if id, want := pending[delta.SessionID]; want && delta.TurnID == id && delta.Delta == "x" {
					delete(pending, delta.SessionID)
					progress <- time.Now()
				}
			case <-ctx.Done():
				return
			}
		}
	})
	for len(pending) != 0 && ctx.Err() == nil {
		for id, rec := range pending {
			if manager.SessionStatusReadiness(rec) == "checking" || manager.SessionMutationInProgress(id) {
				continue
			}
			delete(pending, id)
			i := launcher.positions[id]
			h := &f.Hosts[i]
			c, err := svc.Controller(id)
			attach := reconnectMS(started)
			if err != nil || attach > 30000 || c == nil || c.Generation() == h.Generation || !svc.HasLiveChatGeneration(h.Session, c.Generation()) ||
				c.ProviderConversationID() != h.Provider || c.ConversationID() != h.Conversation ||
				(i < reconnectRunning && c.State() != ports.ChatControllerBusy) || (i >= reconnectRunning && c.State() != ports.ChatControllerReady) {
				t.Errorf("attach %s at %.2f ms: %v", h.Session, attach, err)
				sample.Failures++
				continue
			}
			sample.Ready++
			sample.AllReady = max(sample.AllReady, attach)
			if i == 0 {
				sample.Selected = attach
			}
			if i >= reconnectRunning {
				traffic.Go(func() {
					begin := time.Now()
					turn, err := svc.Send(ctx, h.Session, reconnectMessage(i, 0))
					sample.Send[i-reconnectRunning] = reconnectMS(begin)
					if err != nil || turn.ID == "" || turn.ProviderTurnID == "" {
						t.Errorf("interactive send %s: %v", h.Session, err)
						trafficFailures.Add(1)
						return
					}
					h.Turns = []string{turn.ID}
					h.BoundTurn = turn.ProviderTurnID
				})
			}
		}
		if len(pending) != 0 {
			time.Sleep(time.Millisecond)
		}
	}
	if err := <-pass; err != nil || len(pending) != 0 || launcher.attempts.Load() != reconnectProviders {
		t.Errorf("startup pass: pending=%d attempts=%d err=%v", len(pending), launcher.attempts.Load(), err)
		sample.Failures++
	}
	runtime.ReadMemStats(&after)
	sample.AllocBytes = after.TotalAlloc - before.TotalAlloc
	if sample.Ready != reconnectProviders {
		cancel()
	}
	traffic.Wait()
	sample.Failures += int(trafficFailures.Load())
	if sample.Failures != 0 {
		return
	}
	if len(progress) != reconnectRunning {
		t.Fatalf("only %d/%d detached updates committed before deadline", len(progress), reconnectRunning)
	}
	for at := range progress {
		sample.Replay = float64(at.Sub(started)) / float64(time.Millisecond)
		if sample.FirstProgress == 0 {
			sample.FirstProgress = sample.Replay
		}
	}
	f.verifyAttached(ctx, t, svc, st)
	finish := time.Now()
	if err := os.WriteFile(filepath.Join(f.Dir, "finish"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	drain, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	for _, h := range f.Hosts {
		awaitACPReplay(drain, t, "queue completion and ACK for "+string(h.Session), func() bool {
			c, err := svc.Controller(h.Session)
			if err != nil || c.State() == ports.ChatControllerStopped {
				t.Fatalf("lost controller %s: %v", h.Session, err)
			}
			last, err := st.TurnByID(drain, h.Turns[min(len(h.Turns), 2)-1])
			if err != nil || (last.State.Terminal() && last.State != domain.TurnStateCompleted) {
				t.Fatalf("queue drain %s state=%s: %v", h.Session, last.State, err)
			}
			info, err := os.Stat(filepath.Join(f.Dir, "chat-hosts", string(h.Session), "acp-prompt.journal"))
			return err == nil && info.Size() == 0 && last.State == domain.TurnStateCompleted && c.State() == ports.ChatControllerReady
		})
	}
	sample.Drain = reconnectMS(finish)
	f.verifyDelivered(drain, t, st)
}

func (f *reconnectFixture) verifyAttached(ctx context.Context, t *testing.T, svc *chatsvc.Service, st *sqlite.Store) {
	for _, h := range f.Hosts {
		host := readReplayDescriptor(t, f.Dir, h.Session)
		record, ok, err := st.GetSession(ctx, h.Session)
		if err != nil || !ok || host.SessionID != string(h.Session) || host.PID != h.PID || !host.StartedAt.Equal(h.StartedAt) ||
			record.Metadata.ProviderConversationID != h.Provider || !svc.HasLiveChatGeneration(h.Session, record.Metadata.ControllerGeneration) {
			t.Fatalf("retained identity changed for %s: %v", h.Session, err)
		}
		for j, id := range h.Turns {
			turn, err := st.TurnByID(ctx, id)
			if err != nil || (j == 0 && (turn.State != domain.TurnStateRunning || turn.ProviderTurnID != h.BoundTurn)) ||
				(j > 0 && (turn.State != domain.TurnStateQueued || turn.ProviderTurnID != "")) {
				t.Fatalf("unexpected pre-release turn %s (%s): %v", id, turn.State, err)
			}
		}
	}
	status, found, err := st.ActivityStatusByProviderItem(ctx, f.Hosts[0].Conversation, "live-command")
	if err != nil || !found || status != domain.ActivityStatusRunning {
		t.Fatalf("live command changed at restart: %s: %v", status, err)
	}
	account, err := st.ConversationAccount(ctx, f.Hosts[0].Conversation)
	if err != nil || account == nil || account.AuthenticationState != "authenticated" || account.AuthVerifiedAt == nil || account.ReauthRequiredAt != nil {
		t.Fatalf("verified account changed at restart: %v", err)
	}
}

func (f *reconnectFixture) verifyDelivered(ctx context.Context, t *testing.T, st *sqlite.Store) {
	db, err := sql.Open("ao-sqlite", "file:"+filepath.Join(f.Dir, "ao.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i, h := range f.Hosts {
		var expected strings.Builder
		for j, id := range h.Turns {
			msg := reconnectMessage(i, j)
			expected.WriteString(msg.Text)
			if j == 0 || j == len(h.Turns)-1 {
				expected.WriteByte('\n')
			}
			stored, found, err := st.ConversationMessageByClientID(ctx, h.Conversation, msg.ClientMessageID)
			if err != nil || !found || stored.TurnID != id || stored.Text != msg.Text {
				t.Fatalf("missing accepted message %d/%d: %v", i, j, err)
			}
			turn, err := st.TurnByID(ctx, id)
			if err != nil || turn.State != domain.TurnStateCompleted || (j == 0 && turn.ProviderTurnID != h.BoundTurn) {
				t.Fatalf("turn %s state=%s: %v", id, turn.State, err)
			}
		}
		receipts, err := os.ReadFile(filepath.Join(f.Dir, string(h.Session)+".receipts"))
		if err != nil || string(receipts) != expected.String() {
			t.Fatalf("provider %s lost, duplicated or reordered input: %v", h.Session, err)
		}
		var turns, replies, completed, deltas int
		err = db.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM conversation_turns WHERE conversation_id=?1 AND id NOT LIKE 'old-%'),
			(SELECT count(*) FROM conversation_messages WHERE conversation_id=?1 AND role='assistant' AND text='~x' AND NOT streaming),
			(SELECT count(*) FROM conversation_provider_events WHERE conversation_id=?1 AND method='turn.completed' AND provider_event_id NOT LIKE 'event-%'),
			(SELECT count(*) FROM conversation_provider_events WHERE conversation_id=?1 AND method='message.delta')`, h.Conversation).Scan(&turns, &replies, &completed, &deltas)
		prompts := min(len(h.Turns), 2)
		if err != nil || turns != len(h.Turns) || replies != prompts || completed != prompts || deltas != 2*prompts {
			t.Fatalf("%s: turns=%d replies=%d completions=%d deltas=%d: %v", h.Session, turns, replies, completed, deltas, err)
		}
	}
	var running int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM conversation_activities WHERE conversation_id=? AND kind IN ('plan','reasoning') AND status='running' AND turn_id IS NULL`, f.Hosts[0].Conversation).Scan(&running)
	if err != nil || running != 251 {
		t.Fatalf("turn-less activities still running=%d, want 251: %v", running, err)
	}
}
