package chat_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/filesnapshot"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

func TestSnapshotCoverage(t *testing.T) {
	for _, tc := range []struct {
		name, state, reason            string
		unsupported, oversized, strict bool
	}{
		{"captured", "captured", "", false, false, true},
		{"over_budget_canary", "unavailable", "too_large", false, true, false},
		{"strict_over_budget_canary", "unavailable", "too_large", false, true, true},
		{"unsupported", "not_applicable", "unsupported", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := gitWorkspace(t)
			if tc.oversized {
				path := filepath.Join(workspace, "synthetic.bin")
				writeWorkspaceFile(t, workspace, "synthetic.bin", "")
				if err := os.Truncate(path, (50<<20)+1); err != nil {
					t.Fatal(err)
				}
			}
			var provider ports.ChatConversation = newHistoryRecorder()
			if tc.unsupported {
				provider = nil
			}
			h := newGitHarness(t, provider, workspace)
			ctx := context.Background()
			project, found, err := h.st.GetProject(ctx, string(testProject))
			if !found || err != nil {
				t.Fatal(found, err)
			}
			if tc.strict {
				project.Config.RequireFileSnapshot = true
				if err := h.st.UpsertProject(ctx, project); err != nil {
					t.Fatal(err)
				}
			}
			_, err = h.svc.Send(ctx, testSession, ports.ChatUserMessage{Text: "synthetic", Origin: domain.MessageOriginHuman})
			calls := 1
			if tc.strict && tc.oversized {
				calls = 0
				if !errors.Is(err, chatsvc.ErrSnapshotRequired) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := h.conv.sendCallCount(); got != calls {
				t.Fatalf("provider calls = %d, want %d", got, calls)
			}
			reopened, err := sqlite.Open(project.Path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			turns, err := reopened.ConversationTurns(ctx, h.ctrl.ConversationID())
			if err != nil || len(turns) != 1 {
				t.Fatal(turns, err)
			}
			turn := turns[0]
			if turn.SnapshotCoverage != tc.state || turn.SnapshotReason != tc.reason {
				t.Fatalf("persisted coverage = %q/%q", turn.SnapshotCoverage, turn.SnapshotReason)
			}
			if calls == 0 && turn.State != domain.TurnStateFailed {
				t.Fatalf("refused turn remained %s", turn.State)
			}
			if tc.oversized && gitOutputIn(t, workspace, "for-each-ref", "refs/ao/snapshots/") != "" {
				t.Fatal("oversized capture published a ref")
			}
			t.Logf("coverage=%s reason=%q provider calls=%d", turn.SnapshotCoverage, turn.SnapshotReason, calls)
		})
	}
}

func TestSnapshotCoverageTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX delayed git fixture")
	}
	workspace := gitWorkspace(t)
	h := newGitHarness(t, newHistoryRecorder(), workspace)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec sleep 60\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx := context.Background()
	turn, err := h.svc.Send(ctx, testSession, ports.ChatUserMessage{Text: "synthetic", Origin: domain.MessageOriginHuman})
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.st.TurnByID(ctx, turn.ID)
	if err != nil || got.SnapshotCoverage != "unavailable" || got.SnapshotReason != "timeout" || h.conv.sendCallCount() != 1 {
		t.Fatalf("coverage=%q/%q calls=%d err=%v", got.SnapshotCoverage, got.SnapshotReason, h.conv.sendCallCount(), err)
	}
}

func TestSnapshotCoverageFollowers(t *testing.T) {
	workspace := gitWorkspace(t)
	h := newGitHarness(t, newHistoryRecorder(), workspace)
	ctx := context.Background()
	send := func(id string) domain.ConversationTurn {
		turn, err := h.svc.Send(ctx, testSession, ports.ChatUserMessage{Text: id, ClientMessageID: id, Origin: domain.MessageOriginDaemon})
		if err != nil {
			t.Fatal(err)
		}
		return turn
	}
	active := send("active")
	first := send("first")
	second := send("second")
	for _, id := range []string{first.ID, second.ID} {
		turn, err := h.st.TurnByID(ctx, id)
		if err != nil || turn.SnapshotCoverage != "unknown" {
			t.Fatalf("before capture = %v %v", turn, err)
		}
	}
	h.conv.emit(ports.ChatEvent{Kind: ports.ChatEventTurnCompleted, ProviderTurnID: active.ProviderTurnID, TurnState: domain.TurnStateCompleted})
	h.awaitSnapshot(t, func(s store.ConversationSnapshot) bool { return h.conv.sendCallCount() == 2 })
	for _, id := range []string{first.ID, second.ID} {
		turn, err := h.st.TurnByID(ctx, id)
		if err != nil || turn.SnapshotCoverage != "captured" {
			t.Fatalf("after capture = %v %v", turn, err)
		}
		gitOutputIn(t, workspace, "rev-parse", "--verify", filesnapshot.Ref(testSession, id))
	}
}

type rollbackWriteFailure struct{ chatsvc.Store }

func (rollbackWriteFailure) RollbackTurns(context.Context, string, string, time.Time) (int, error) {
	return 0, errors.New("synthetic write fault")
}
func TestRollbackSplitAfterProviderAcknowledgement(t *testing.T) {
	provider := newHistoryRecorder()
	workspace := gitWorkspace(t)
	h := newHarnessInWorkspace(t, provider, func(st *sqlite.Store) chatsvc.Store { return rollbackWriteFailure{st} }, domain.HarnessCodex, workspace)
	ctx := context.Background()
	id := completeTurn(t, h, "synthetic", "provider-turn-1")
	h.awaitSnapshot(t, func(s store.ConversationSnapshot) bool { return len(s.Messages) == 2 })
	writeWorkspaceFile(t, workspace, "a.txt", "changed")
	plan, err := filesnapshot.Plan(ctx, workspace, filesnapshot.Ref(testSession, id))
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.Rollback(ctx, testSession, id, plan.PlanID)
	var split *chatsvc.RollbackSplit
	if !errors.As(err, &split) || split.Files != "restored" || split.Provider != "rolled_back" || split.Database != "unconfirmed" || len(provider.rollbackTargets()) != 1 {
		t.Fatalf("split=%v calls=%v", err, provider.rollbackTargets())
	}
	if got := readWorkspaceFile(t, workspace, "a.txt"); got != "base\n" {
		t.Fatal(got)
	}
}
