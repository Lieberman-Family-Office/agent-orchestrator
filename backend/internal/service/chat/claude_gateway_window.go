package chat

import (
	"context"
	"regexp"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/pkg/agentcreds"
)

var routedMillionTokenOpus = regexp.MustCompile(`^cc/claude-opus-5-[56](\((low|medium|high|xhigh|max)\))?$`)

type claudeGatewayWindow struct {
	enabled, defaultOpus, opusAlias bool
}

func resolveClaudeGatewayWindow(ctx context.Context, cfg StartConfig) claudeGatewayWindow {
	if cfg.Harness != domain.HarnessClaudeCode {
		return claudeGatewayWindow{}
	}
	settings := agentcreds.ResolveClaudeSettings(ctx, cfg.WorkspacePath, cfg.Env, agentcreds.ResolveOptions{})
	provider, ok := agentcreds.ResolveProvider("", agentcreds.ResolveOptions{Env: func(key string) string { return settings.Env[key] }})
	if !ok || provider != agentcreds.ProviderGateway {
		return claudeGatewayWindow{}
	}
	switch strings.ToLower(settings.Env["CLAUDE_CODE_DISABLE_1M_CONTEXT"]) {
	case "", "0", "false", "no", "off":
	default:
		return claudeGatewayWindow{}
	}
	switch strings.ToLower(settings.Env[claudeAutoCompactWindowEnv]) {
	case "1000000", "1m", "1000k":
	default:
		return claudeGatewayWindow{}
	}
	opus := routedMillionTokenOpus.MatchString(settings.Env["ANTHROPIC_DEFAULT_OPUS_MODEL"])
	return claudeGatewayWindow{
		enabled:     true,
		defaultOpus: routedMillionTokenOpus.MatchString(settings.Model) || (isOpusAlias(settings.Model) && opus),
		opusAlias:   opus,
	}
}

func isOpusAlias(model string) bool {
	return model == "opus" || model == "opus[1m]"
}

func (s *Service) applyStoredClaudeWindow(ctx context.Context, session domain.SessionRecord, record *domain.ConversationRecord) {
	if session.Harness != domain.HarnessClaudeCode || record.Usage == nil || record.Usage.ContextWindow != 200_000 {
		return
	}
	project, found, err := s.store.GetProject(ctx, string(session.ProjectID))
	if err != nil || !found {
		return
	}
	cfg := StartConfig{Harness: session.Harness, WorkspacePath: session.Metadata.WorkspacePath, Env: project.Config.Env}
	resolveClaudeGatewayWindow(ctx, cfg).apply(record)
}

func (w claudeGatewayWindow) matches(model string) bool {
	switch {
	case model == "" || model == "default":
		return w.defaultOpus
	case isOpusAlias(model):
		return w.opusAlias
	default:
		return routedMillionTokenOpus.MatchString(model)
	}
}

func (w claudeGatewayWindow) apply(record *domain.ConversationRecord) {
	if !w.enabled || record.Usage == nil || record.Usage.ContextWindow != 200_000 {
		return
	}
	if compact := record.Settings.AutoCompactWindow; compact != "" && compact != "1m" {
		return
	}
	model := record.Settings.Model
	if !w.matches(model) {
		return
	}
	if r := record.ModelReroute; r != nil && (r.FromModel == "" || model == "" || r.FromModel == model) {
		if r.ToModel != "claude-opus-5-5" && r.ToModel != "claude-opus-5-6" && !routedMillionTokenOpus.MatchString(r.ToModel) {
			return
		}
	}
	usage := *record.Usage
	usage.ContextWindow = 1_000_000
	record.Usage = &usage
}
