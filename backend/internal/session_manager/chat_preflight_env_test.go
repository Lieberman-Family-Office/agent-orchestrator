package sessionmanager

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestNativeRouterBindingAtAdmissionAndLaunch(t *testing.T) {
	m, _, _ := newChatManager(t, &recordingLauncher{})
	m.dataDir = t.TempDir()
	cfg := ports.SpawnConfig{ProjectID: chatTestProject, Harness: domain.HarnessAnthropicNative}
	const origin = "http://127.0.0.1:20296"
	if _, err := harnessendpoint.ForDataDir(m.dataDir).Save(string(cfg.Harness), harnessendpoint.Input{BaseURL: origin, APIKey: "fixture", Model: "fixture-model"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	preflight, err := m.chatPreflightEnv(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	launch, _, err := m.launchRuntimeEnvForHarness("session", cfg.ProjectID, "", nil, cfg.Harness)
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range []map[string]string{preflight, launch} {
		if env["NINEROUTER_BASE_URL"] != origin || env["NINEROUTER_API_KEY"] != "fixture" || env["ANTHROPIC_MODEL"] != "fixture-model" {
			t.Fatal("missing saved native router binding")
		}
	}
	project := map[string]string{"NINEROUTER_BASE_URL": "http://127.0.0.1:20297", "ANTHROPIC_API_KEY": "not-a-router-key"}
	if env, err := m.chatPreflightEnv(cfg, project); len(env) != 0 || !errors.Is(err, harnessendpoint.ErrIncompleteOverride) {
		t.Fatal("unsafe project override produced a usable preflight environment")
	}
	if env, _, err := m.launchRuntimeEnvForHarness("session", cfg.ProjectID, "", project, cfg.Harness); env != nil || !errors.Is(err, harnessendpoint.ErrIncompleteOverride) {
		t.Fatalf("expected rejected router override: %v", err)
	}
}

type preflightEnvAccounts struct {
	*transitionAccounts
	ids []domain.SessionID
}

func (a *preflightEnvAccounts) SessionLaunchEnv(_ context.Context, id domain.SessionID, _ domain.AgentHarness) (map[string]string, error) {
	a.ids = append(a.ids, id)
	return map[string]string{}, nil
}

func (a *preflightEnvAccounts) SessionLaunchEnvWith(_ context.Context, id domain.SessionID, _ domain.AgentHarness, _ string) (map[string]string, error) {
	a.ids = append(a.ids, id)
	return map[string]string{}, nil
}

// Chat admission runs before the session exists. Resolving its account would
// bind the provider's default to the empty session ID, so admission must leave
// account environment to the launch while still carrying the project's keys.
func TestChatPreflightEnvDoesNotResolveAnAccountForTheUnbornSession(t *testing.T) {
	manager, _, _ := newExitedResumeManager(t, &fakeRuntime{}, &importEnvAgent{})
	accounts := &preflightEnvAccounts{transitionAccounts: newTransitionAccounts(new([]string))}
	manager.agentAccounts = accounts
	for _, accountID := range []string{"", "acct-b"} {
		cfg := ports.SpawnConfig{ProjectID: "mer", Harness: domain.HarnessDockerAgent, AgentAccountID: accountID}
		env, err := manager.chatPreflightEnv(cfg, map[string]string{"OPENAI_API_KEY": "project-key"})
		if err != nil {
			t.Fatal(err)
		}
		if env["OPENAI_API_KEY"] != "project-key" {
			t.Fatalf("account %q: preflight env lost the project key: %v", accountID, env)
		}
	}
	if len(accounts.ids) != 0 {
		t.Fatalf("preflight resolved accounts for session IDs %q; it must not bind the unborn session", accounts.ids)
	}
}
