package httpd

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
	"github.com/aoagents/agent-orchestrator/backend/internal/mobilebridge"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
)

type phoneChat struct {
	controllers.ConversationService
	snapshot chatsvc.Snapshot
}

func (c *phoneChat) SnapshotPage(_ context.Context, _ domain.SessionID, _, after, limit int64) (chatsvc.Snapshot, error) {
	page := c.snapshot
	page.AfterSequence = after
	page.Messages = slices.DeleteFunc(slices.Clone(page.Messages), func(m domain.ConversationMessage) bool { return m.Sequence <= after })
	if older := len(page.Messages) - int(limit); older > 0 {
		page.Messages, page.HasMoreBefore = page.Messages[older:], true
	}
	page.Activities = slices.DeleteFunc(slices.Clone(page.Activities), func(a domain.ConversationActivity) bool { return a.Sequence <= after })
	return page, nil
}

func pairedDevice(t *testing.T, devices *mobilebridge.AccessDevices, platform string) context.Context {
	t.Helper()
	device, _, err := devices.Issue(platform, platform, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return requestscope.WithCredential(context.Background(), requestscope.Credential{Kind: requestscope.CredentialDevice, DeviceID: device.ID})
}

func automationMessage(id, turn string, sequence int64) domain.ConversationMessage {
	return domain.ConversationMessage{ID: id, TurnID: turn, Sequence: sequence, Role: domain.MessageRoleUser, Origin: domain.MessageOriginAutomation, Text: id}
}

// Hiding too much loses a message the user has no other way to see on the phone.
func TestPhonePagesLeaveOutOnlyRoutineAutomation(t *testing.T) {
	devices, err := mobilebridge.LoadAccessDevices(filepath.Join(t.TempDir(), "access-devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	phone, computer := pairedDevice(t, devices, "ios"), pairedDevice(t, devices, "darwin")
	yours := automationMessage("yours", "done", 2)
	yours.AuthoredByUser = true
	steer := func(id string, sequence int64, detail string) domain.ConversationActivity {
		return domain.ConversationActivity{ID: id, TurnID: "done", Sequence: sequence, Kind: domain.ActivityKindSystem, Status: domain.ActivityStatusCompleted, Detail: []byte(detail)}
	}
	chat := &phoneChat{snapshot: chatsvc.Snapshot{
		Conversation: domain.ConversationRecord{ID: "conversation-1", LatestSequence: 9},
		Turns: []domain.ConversationTurn{
			{ID: "done", State: domain.TurnStateCompleted}, {ID: "broken", State: domain.TurnStateFailed},
			{ID: "waiting", State: domain.TurnStateQueued}, {ID: "working", State: domain.TurnStateRunning},
		},
		Messages: []domain.ConversationMessage{
			automationMessage("routine", "done", 1), yours,
			{ID: "reply", TurnID: "done", Sequence: 3, Role: domain.MessageRoleAssistant, Origin: domain.MessageOriginProvider, Text: "reply"},
			automationMessage("failed", "broken", 4), automationMessage("queued", "waiting", 5), automationMessage("running", "working", 6),
		},
		Activities: []domain.ConversationActivity{
			steer("routine-steer", 7, `{"event":"steer","origin":"automation","text":"x"}`),
			steer("your-steer", 8, `{"event":"steer","origin":"human","text":"x"}`),
			steer("error-steer", 9, `{"event":"steer","origin":"automation","text":"x","error":"lost"}`),
		},
	}}
	everything := "routine yours reply failed queued running routine-steer your-steer error-steer"
	mode := domain.OrchestratorModeV1
	pages := &controllers.ConversationsController{Svc: chat, HidesAutomation: phoneHidesAutomation(devices, func(context.Context) domain.OrchestratorMode { return mode })}
	check := func(ctx context.Context, name, want string) {
		t.Helper()
		page, err := pages.ReadPage(ctx, "s", 0, 0, 30, 0)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, m := range page.Messages {
			ids = append(ids, m.ID)
		}
		for _, a := range page.Activities {
			ids = append(ids, a.ID)
		}
		if got := strings.Join(ids, " "); got != want {
			t.Errorf("%s got %q, want %q", name, got, want)
		}
	}
	check(phone, "phone", "yours reply failed queued your-steer error-steer")
	check(computer, "paired computer", everything)
	check(context.Background(), "this computer", everything)
	mode = domain.OrchestratorModeV2
	check(phone, "phone in V2", everything)
}

// A run of worker reports longer than a page must not open the chat blank.
func TestPhonePageReadsPastARunOfAutomation(t *testing.T) {
	chat := &phoneChat{snapshot: chatsvc.Snapshot{
		Conversation: domain.ConversationRecord{ID: "conversation-1", LatestSequence: 41},
		Turns:        []domain.ConversationTurn{{ID: "done", State: domain.TurnStateCompleted}},
		Messages:     []domain.ConversationMessage{{ID: "reply", TurnID: "done", Sequence: 1, Role: domain.MessageRoleAssistant, Origin: domain.MessageOriginProvider, Text: "reply"}},
	}}
	for sequence := int64(2); sequence <= 41; sequence++ {
		chat.snapshot.Messages = append(chat.snapshot.Messages, automationMessage("report", "done", sequence))
	}
	pages := &controllers.ConversationsController{Svc: chat, HidesAutomation: func(context.Context) bool { return true }}
	page, err := pages.ReadPage(context.Background(), "s", 0, 0, 30, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 1 || page.Messages[0].ID != "reply" {
		t.Fatalf("got %d messages, want only the reply behind the reports", len(page.Messages))
	}
}

// The stream stops reading below its floor, so a hidden prompt must hold it.
func TestPhoneStreamShowsAHiddenPromptOnceItsTurnFails(t *testing.T) {
	devices, err := mobilebridge.LoadAccessDevices(filepath.Join(t.TempDir(), "access-devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	phone := pairedDevice(t, devices, "ios")
	chat := &phoneChat{snapshot: chatsvc.Snapshot{
		Conversation: domain.ConversationRecord{ID: "conversation-1", LatestSequence: 1},
		Turns:        []domain.ConversationTurn{{ID: "turn", State: domain.TurnStateRunning}},
		Messages:     []domain.ConversationMessage{automationMessage("worker-report", "turn", 1)},
	}}
	pages := &controllers.ConversationsController{Svc: chat, HidesAutomation: phoneHidesAutomation(devices, nil)}
	stream, req := &chatRowsChat{}, &chatRowsRequest{pageSize: 30}
	for _, step := range []struct {
		state domain.TurnState
		shown bool
	}{{domain.TurnStateRunning, false}, {domain.TurnStateFailed, true}} {
		chat.snapshot.Turns = []domain.ConversationTurn{{ID: "turn", State: step.state}}
		frame, err := stream.next(phone, pages, "s", req)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(frame), "worker-report"); got != step.shown {
			t.Fatalf("%s turn: prompt sent = %v, want %v: %s", step.state, got, step.shown, frame)
		}
	}
}
