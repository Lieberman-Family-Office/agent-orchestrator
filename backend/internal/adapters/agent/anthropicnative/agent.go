package anthropicnative

import (
	"context"
	"os"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/agentbase"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/authprobe"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Plugin registers the built-in Anthropic Messages chat harness.
type Plugin struct{ agentbase.Base }

// Manifest identifies the harness and its capabilities.
func (Plugin) Manifest() adapters.Manifest {
	return adapters.Manifest{ID: string(domain.HarnessAnthropicNative), Name: "Anthropic Native", Description: "Built-in Anthropic Messages chat harness.", Version: "0.1.0", Capabilities: []adapters.Capability{adapters.CapabilityAgent}}
}

// GetConfigSpec describes the model setting for the Anthropic Messages endpoint.
func (Plugin) GetConfigSpec(ctx context.Context) (ports.ConfigSpec, error) {
	return agentbase.ModelConfigSpec(ctx, "Exact model ID for the Anthropic Messages endpoint.")
}

// ResolveBinary returns the executable hosting the built-in harness.
func (Plugin) ResolveBinary(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return os.Executable()
}

// AuthStatus reports whether the credential environment supplies an Anthropic API key.
func (Plugin) AuthStatus(ctx context.Context) (ports.AgentAuthStatus, error) {
	if err := ctx.Err(); err != nil {
		return ports.AgentAuthStatusUnknown, err
	}
	if authprobe.CredentialEnvironment(ctx, domain.AgentAccountMethodAPIKey, "ANTHROPIC_API_KEY") != "" {
		return ports.AgentAuthStatusConfigured, nil
	}
	return ports.AgentAuthStatusUnknown, nil
}

// GetLaunchCommand returns an error because the harness supports chat only.
func (Plugin) GetLaunchCommand(ctx context.Context, _ ports.LaunchConfig) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("anthropic-native supports chat only")
}

// SupportsTerminalVersionRefresh reports false because the harness has no terminal binary.
func (Plugin) SupportsTerminalVersionRefresh() bool { return false }
