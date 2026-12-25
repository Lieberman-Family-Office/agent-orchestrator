package chat_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
)

type historyShutdownRefusingConversation struct {
	*nativeHistoryConversation
	shutdownErr error
}

func (c *historyShutdownRefusingConversation) Terminate() error {
	_ = c.Close()
	return c.shutdownErr
}

type retainedReplay struct {
	*terminatingConversation
	activated bool
	fail      bool
}

func (*retainedReplay) ReconnectedLive() bool { return true }

func (r *retainedReplay) ActivateLiveReconnect(context.Context, string) error {
	r.activated = true
	if r.fail {
		return context.DeadlineExceeded
	}
	return nil
}

func TestLiveReconnectDetachesOnPublicationOrActivationFailure(t *testing.T) {
	for _, stage := range []string{"publication", "activation"} {
		t.Run(stage, func(t *testing.T) {
			st := openStore(t)
			retained := &retainedReplay{terminatingConversation: &terminatingConversation{fakeConversation: newFakeConversation()}, fail: stage == "activation"}
			svc := chatsvc.New(chatsvc.Options{Store: st, Sessions: st, Drivers: fakeRegistry{driver: fakeDriver{conv: retained}},
				NewID: func() string { return "adopt-1" }})
			t.Cleanup(func() { svc.StopAll(context.Background()) })
			_, err := svc.Start(t.Context(), chatsvc.StartConfig{
				SessionID: testSession, ProjectID: testProject, Harness: domain.HarnessCodex,
				WorkspacePath: t.TempDir(), ProviderConversationID: retained.ProviderConversationID(),
				ControllerReady: func(started chatsvc.StartResult) (chatsvc.ControllerCommit, error) {
					if retained.activated || !started.LiveReconnect {
						t.Fatal("replay opened before ownership was verified")
					}
					if stage == "publication" {
						return chatsvc.ControllerCommit{}, context.DeadlineExceeded
					}
					return chatsvc.ControllerCommit{}, nil
				},
			})
			if !errors.Is(err, ports.ErrChatRecoveryInconclusive) || !errors.Is(err, context.DeadlineExceeded) ||
				retained.activated != retained.fail || retained.terminated.Load() || svc.HasLiveChatController(testSession) {
				t.Fatalf("unexpected recovery outcome: activated=%v terminated=%v err=%v", retained.activated, retained.terminated.Load(), err)
			}
		})
	}
}

func TestRequiredHistoryCannotAdoptTargetWhoseShutdownFailed(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	shutdownErr := errors.New("provider shutdown acknowledgement was lost")
	first := &historyShutdownRefusingConversation{
		nativeHistoryConversation: &nativeHistoryConversation{
			fakeConversation: newFakeConversation(), err: ports.ErrChatHistoryUnsettled,
		},
		shutdownErr: shutdownErr,
	}
	second := &liveReconnectedConversation{nativeHistoryConversation: &nativeHistoryConversation{
		fakeConversation: newFakeConversation(), err: ports.ErrChatHistoryUnsettled,
	}}
	var sequence atomic.Int64
	svc := chatsvc.New(chatsvc.Options{
		Store: st, Sessions: st, Reader: fullSnapshotReader(st),
		Drivers: fakeRegistry{driver: &sequenceDriver{conversations: []ports.ChatConversation{first, second}}},
		Log:     slog.New(slog.DiscardHandler),
		NewID:   func() string { return fmt.Sprintf("required-history-%d", sequence.Add(1)) },
	})
	t.Cleanup(func() { svc.StopAll(ctx) })
	cfg := chatsvc.StartConfig{
		SessionID: testSession, ProjectID: testProject, Harness: domain.HarnessCodex,
		WorkspacePath: t.TempDir(), ProviderConversationID: "thread-1", HistoryMode: ports.ChatHistoryRequired,
	}
	_, firstErr := svc.Start(ctx, cfg)
	if !errors.Is(firstErr, ports.ErrChatRecoveryInconclusive) || !errors.Is(firstErr, shutdownErr) {
		t.Errorf("failed history cleanup error = %v, want inconclusive shutdown with cause", firstErr)
	}
	controller, retryErr := svc.Start(ctx, cfg)
	if controller != nil || !errors.Is(retryErr, ports.ErrChatRecoveryInconclusive) {
		t.Fatalf("required-history retry adopted unpublished live host: controller=%v error=%v", controller != nil, retryErr)
	}
	if _, err := svc.Controller(testSession); !errors.Is(err, chatsvc.ErrNoController) {
		t.Fatalf("unverified history published a controller: %v", err)
	}
}
