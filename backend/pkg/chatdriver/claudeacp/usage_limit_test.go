package claudeacp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/claudecode"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/persistenthost"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// claude-agent-acp 0.70 returns terminal quota failures as end_turn plus AIR metadata:
// https://github.com/agentclientprotocol/claude-agent-acp/blob/v0.70.0/docs/session-failure-extension.md
const claudeTimedQuotaResponse = `{"stopReason":"end_turn","_meta":{"jetbrains":{"air":{"version":1,"sessionFailure":{"id":"native-prompt:error","revision":1,"category":"limit","severity":"error","title":"You've hit your session limit · resets 3:31pm (Asia/Calcutta)","actions":[]}}}}}`

const claudeWeeklyQuotaResponse = `{"stopReason":"end_turn","_meta":{"jetbrains":{"air":{"version":1,"sessionFailure":{"id":"native-prompt:error","revision":1,"category":"limit","severity":"error","title":"You've hit your weekly limit · resets Nov 14, 5am (Asia/Calcutta)","actions":[]}}}}}`

const claudeUnknownQuotaResponse = `{"stopReason":"end_turn","_meta":{"jetbrains":{"air":{"version":1,"sessionFailure":{"id":"native-prompt:error","revision":1,"category":"limit","severity":"error","title":"You've hit your individual spend limit · run /usage-credits to ask your admin for a higher limit","actions":[]}}}}}`

func TestClaudeNativeQuotaMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		failure, quota bool
	}{
		{"timed quota", claudeTimedQuotaResponse, true, true},
		{"unknown reset", claudeUnknownQuotaResponse, true, true},
		{"full context", `{"stopReason":"end_turn","_meta":{"jetbrains":{"air":{"version":1,"sessionFailure":{"id":"native-prompt:error","revision":1,"category":"limit","severity":"error","title":"Prompt is too long · automatic compaction failed: You've hit your Opus limit · resets 3:31pm (Asia/Calcutta)","actions":[]}}}}}`, true, true},
		{"connection failure", `{"stopReason":"end_turn","_meta":{"jetbrains":{"air":{"version":1,"sessionFailure":{"id":"native-prompt:error","revision":1,"category":"connection","severity":"error","title":"The connection to Claude was lost.","actions":["new_session"]}}}}}`, true, false},
		{"assistant quota prose", `{"stopReason":"end_turn","_meta":{"assistantMessage":"You've hit your session limit · resets 3:31pm (Asia/Calcutta)"}}`, false, false},
		{"warning", `{"stopReason":"end_turn","_meta":{"jetbrains":{"air":{"version":1,"sessionFailure":{"id":"native-prompt:error","revision":1,"category":"limit","severity":"warning","title":"Usage limit reached","actions":[]}}}}}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var response acpsdk.PromptResponse
			if err := json.Unmarshal([]byte(tc.response), &response); err != nil {
				t.Fatal(err)
			}
			failure := claudePromptResponseFailure(response, "")
			if (failure != nil) != tc.failure || errors.Is(failure, ports.ErrChatAuthRequired) {
				t.Fatalf("native failure = %v, want failure=%v without login", failure, tc.failure)
			}
			if failure != nil {
				meta := claudeNestedMap(claudeNestedMap(response.Meta, "jetbrains"), "air")
				if title := claudeNestedMap(meta, "sessionFailure")["title"]; failure.Error() != title {
					t.Fatalf("native title changed: %v, want %s", failure, title)
				}
				failedAt := time.Date(2026, 10, 17, 9, 30, 0, 0, time.UTC)
				if quota := domain.ParseConversationUsageLimit(failure.Error(), &failedAt); (quota != nil) != tc.quota {
					t.Fatalf("native failure classified as quota=%v, want %v: %v", quota, tc.quota, failure)
				}
			}
		})
	}
}

type quotaFixtureClaudePlugin struct{ binary string }

func (quotaFixtureClaudePlugin) NativeSessionConfigDir(ctx context.Context, env map[string]string) (string, error) {
	return claudecode.New().NativeSessionConfigDir(ctx, env)
}
func (quotaFixtureClaudePlugin) LocateTranscript(ctx context.Context, ref ports.NativeSessionRef) (string, bool, error) {
	return claudecode.New().LocateTranscript(ctx, ref)
}

func (p quotaFixtureClaudePlugin) ResolveBinary(context.Context) (string, error) {
	return p.binary, nil
}

func TestClaudeDriverNativeQuotaWireAndRecovery(t *testing.T) {
	weeklyReset := time.Now().Add(72 * time.Hour).Truncate(time.Second).UTC()
	for _, tc := range []struct {
		name, response, rateLimit string
		reset                     time.Time
	}{
		{"known reset", claudeTimedQuotaResponse, "", time.Date(2026, 10, 17, 10, 1, 0, 0, time.UTC)},
		{"unknown reset", claudeUnknownQuotaResponse, "", time.Time{}},
		{"structured reset", claudeWeeklyQuotaResponse, fmt.Sprintf(`{"status":"rejected","rateLimitType":"seven_day","resetsAt":%d,"overageStatus":"rejected","isUsingOverage":false}`, weeklyReset.Unix()), weeklyReset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("AO_CLAUDE_ACP_COMMAND", executable)
			t.Setenv("AO_TEST_CLAUDE_USAGE_LIMIT_RESPONSE", tc.response)
			t.Setenv("AO_TEST_CLAUDE_USAGE_LIMIT_RATE_LIMIT", tc.rateLimit)
			// Avoid model discovery or any call to the installed Claude executable.
			t.Setenv("CLAUDE_MODEL_CONFIG", `{"availableModels":["fixture-model"]}`)
			var authRejected atomic.Int32
			driver := New(quotaFixtureClaudePlugin{binary: executable}, nil, func() { authRejected.Add(1) })
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			dataDir := t.TempDir()
			t.Cleanup(func() { _ = persistenthost.Shutdown(context.Background(), dataDir, "claude-quota-fixture") })
			conversation, err := driver.Start(ctx, ports.ChatStartConfig{
				SessionID: "claude-quota-fixture", DataDir: dataDir, WorkspacePath: t.TempDir(),
			})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer conversation.(ports.ChatProviderTerminator).Terminate()
			for attempt := range 2 {
				ref, err := conversation.SendTurn(ctx, ports.ChatUserMessage{
					Text: "finish this task", ClientMessageID: fmt.Sprintf("prompt-%d", attempt), Origin: domain.MessageOriginHuman,
				})
				if err != nil {
					t.Fatalf("SendTurn: %v", err)
				}
				if err := conversation.(ports.ChatDeferredTurnStarter).StartDeferredTurn(ref.ProviderTurnID); err != nil {
					t.Fatal(err)
				}
				completed := false
				ready := false
				for !ready {
					select {
					case event, ok := <-conversation.Events():
						if !ok {
							t.Fatal("driver closed before turn completion")
						}
						if event.Kind == ports.ChatEventError {
							t.Fatalf("terminal failure emitted an extra error: %+v", event)
						}
						if event.Kind == ports.ChatEventControllerState && event.ControllerState == ports.ChatControllerReady && completed {
							ready = true
						}
						if event.Kind == ports.ChatEventTurnCompleted {
							if completed || event.ProviderTurnID == "" || event.ProviderTurnID != ref.ProviderTurnID || event.ProviderEventID == "" {
								t.Fatalf("lost native turn or durable receipt: %+v", event)
							}
							if attempt == 0 {
								if event.TurnState != domain.TurnStateFailed || event.Err == nil {
									t.Fatalf("quota completed successfully: %+v", event)
								}
								failedAt := time.Date(2026, 10, 17, 9, 30, 0, 0, time.UTC)
								limit := domain.ParseConversationUsageLimit(event.Err.Error(), &failedAt)
								if limit == nil {
									t.Fatalf("native quota was not recognised: %v", event.Err)
								}
								reset := event.UsageLimitResetsAt
								if reset.IsZero() && limit.ResetsAt != nil {
									reset = *limit.ResetsAt
								}
								if !reset.Equal(tc.reset) {
									t.Fatalf("reset = %v, want %v; error = %q", reset, tc.reset, event.Err)
								}
								if tc.rateLimit != "" && event.Err.Error() != "You've hit your weekly limit · resets Nov 14, 5am (Asia/Calcutta)" {
									t.Fatalf("provider text was changed: %q", event.Err)
								}
							} else if event.TurnState != domain.TurnStateCompleted || event.Err != nil {
								t.Fatalf("follow-up retained quota failure: %+v", event)
							}
							if err := conversation.(ports.ChatProviderEventAcknowledger).AcknowledgeProviderEvent(ctx, event.ProviderEventID); err != nil {
								t.Fatal(err)
							}
							completed = true
						}
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
			}
			if authRejected.Load() != 0 {
				t.Fatal("quota failure invalidated login")
			}
		})
	}
}

// Exercise the packaged driver's wire choice without allocating a multi-GB fixture.
func TestClaudeOversizedHistoryResume(t *testing.T) {
	const id = "953a22ba-5daf-493b-9172-a96036471a24"
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AO_CLAUDE_ACP_COMMAND", exe)
	t.Setenv("AO_TEST_CLAUDE_USAGE_LIMIT_RESPONSE", "{}")
	t.Setenv("CLAUDE_MODEL_CONFIG", `{"availableModels":["fixture-model"]}`)
	for _, tc := range []struct {
		name     string
		size     int64
		allow    bool
		required bool
		want     string
	}{
		{"large saved chat", 512 << 20, true, false, "session/resume"},
		{"cold start", 512 << 20, true, true, "session/resume"},
		{"below budget", (512 << 20) - 1, true, true, "session/load"},
		{"required history", 512 << 20, false, true, "session/load"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := realDir(t)
			profile := realDir(t)
			dir := filepath.Join(profile, "projects", claudeProjectKey(work))
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, id+".jsonl")
			if err := os.WriteFile(file, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(file, tc.size); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AO_TEST_CLAUDE_RESTORE_METHOD", tc.want)
			conv, err := New(quotaFixtureClaudePlugin{binary: exe}, nil, nil).Resume(t.Context(), ports.ChatResumeConfig{WorkspacePath: work, DataDir: t.TempDir(), SessionID: "ordinary-session", ProviderConversationID: id, HasPriorTurns: true, RequireHistory: tc.required, AllowResumeWithoutReplay: tc.allow, PrepareEnv: func(context.Context) (map[string]string, error) {
				return map[string]string{"CLAUDE_CONFIG_DIR": profile}, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer conv.(ports.ChatProviderTerminator).Terminate()
			if conv.ProviderConversationID() != id {
				t.Fatal("provider identity changed")
			}
			resumed, ok := conv.(interface{ ResumedOversizedHistory() bool })
			if !ok || resumed.ResumedOversizedHistory() != (tc.want == "session/resume") {
				t.Fatalf("oversized resume evidence does not match %s", tc.want)
			}
		})
	}
}

// serveClaudeUsageLimitFixture is a child-process ACP peer; it never launches Claude.
func serveClaudeUsageLimitFixture(firstResponse string) error {
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	prompts := 0
	for scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			return err
		}
		if len(request.ID) == 0 {
			continue
		}
		result := `{}`
		switch request.Method {
		case "initialize":
			var params acpsdk.InitializeRequest
			if err := json.Unmarshal(request.Params, &params); err != nil {
				return err
			}
			air := claudeNestedMap(claudeNestedMap(params.ClientCapabilities.Meta, "jetbrains"), "air")
			capabilities, _ := air["capabilities"].([]any)
			if air["version"] != float64(1) || len(capabilities) != 2 || capabilities[0] != "sessionFailure" || capabilities[1] != "asyncTasks" {
				return errors.New("Claude sessionFailure extension was not negotiated")
			}
			result = `{"protocolVersion":1,"agentCapabilities":{}}`
			if os.Getenv("AO_TEST_CLAUDE_RESTORE_METHOD") != "" {
				result = `{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":{}}}}`
			}
		case "session/load", "session/resume":
			if want := os.Getenv("AO_TEST_CLAUDE_RESTORE_METHOD"); request.Method != want {
				return fmt.Errorf("got %s, want %s", request.Method, want)
			}
		case "session/new":
			result = `{"sessionId":"native-claude-session"}`
		case "session/prompt":
			prompts++
			result = `{"stopReason":"end_turn"}`
			if prompts == 1 {
				result = firstResponse
				if rateLimit := os.Getenv("AO_TEST_CLAUDE_USAGE_LIMIT_RATE_LIMIT"); rateLimit != "" {
					update := fmt.Sprintf(`{"sessionId":"native-claude-session","update":{"sessionUpdate":"usage_update","used":1,"size":200000,"_meta":{"_claude/rateLimit":%s}}}`, rateLimit)
					if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": json.RawMessage(update)}); err != nil {
						return err
					}
				}
			}
		case "session/close":
		default:
			return fmt.Errorf("unexpected fixture request %q", request.Method)
		}
		if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": json.RawMessage(result)}); err != nil {
			return err
		}
	}
	return scanner.Err()
}
