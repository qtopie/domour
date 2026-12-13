package assistant

import (
	"context"
	"fmt"
	"strings"

	"github.com/qtopie/domour/internal/app/assistant/shared"
	bioniccontext "github.com/qtopie/domour/internal/bionic/context"
	"github.com/qtopie/domour/internal/bionic/tool"
	appconfig "github.com/qtopie/domour/internal/config"
	providerruntime "github.com/qtopie/domour/internal/infra/llm/runtime"
)

func BuildChatPrompt(userMessage, workspace, filename, frontPart, backPart string) string {
	parts := []string{fmt.Sprintf("User request:\n%s", userMessage)}
	if workspace := strings.TrimSpace(workspace); workspace != "" {
		parts = append(parts, fmt.Sprintf("Workspace: %s", workspace))
	}
	if filename := strings.TrimSpace(filename); filename != "" {
		parts = append(parts, fmt.Sprintf("Current file: %s", filename))
	}
	if front := strings.TrimSpace(frontPart); front != "" {
		parts = append(parts, "Code before cursor:\n"+front)
	}
	if back := strings.TrimSpace(backPart); back != "" {
		parts = append(parts, "Code after cursor:\n"+back)
	}
	return strings.Join(parts, "\n\n")
}

// BuildEditorContextPrompt builds a prompt section from pinned editor context files.
func BuildEditorContextPrompt(ec *shared.EditorContext) string {
	if ec == nil || len(ec.PinnedFiles) == 0 {
		return ""
	}
	var parts []string
	parts = append(parts, "The user has pinned the following files for context:")
	for _, f := range ec.PinnedFiles {
		lang := f.Language
		if lang == "" {
			lang = guessLanguage(f.Path)
		}
		parts = append(parts, fmt.Sprintf("--- %s ---\n```%s\n%s\n```", f.Path, lang, f.Content))
	}
	return strings.Join(parts, "\n\n")
}

func guessLanguage(path string) string {
	dot := strings.LastIndex(path, ".")
	if dot < 0 {
		return ""
	}
	ext := strings.ToLower(path[dot+1:])
	switch ext {
	case "go":
		return "go"
	case "py":
		return "python"
	case "js", "ts", "jsx", "tsx":
		return ext
	case "rs":
		return "rust"
	case "java":
		return "java"
	case "c", "h":
		return "c"
	case "cpp", "cc", "cxx", "hpp":
		return "cpp"
	case "rb":
		return "ruby"
	case "json":
		return "json"
	case "yaml", "yml":
		return "yaml"
	case "md", "markdown":
		return "markdown"
	case "sql":
		return "sql"
	case "sh", "bash":
		return "bash"
	case "dockerfile":
		return "dockerfile"
	case "html", "css", "scss":
		return ext
	case "toml":
		return "toml"
	case "proto":
		return "protobuf"
	default:
		return ""
	}
}

// AppendSkillPrompts injects active or available skills into a system prompt (shared across Chat/Copilot/Autopilot).
func AppendSkillPrompts(ctx context.Context, toolMgr *tool.Manager, prompt, message string) string {
	if toolMgr == nil {
		return prompt
	}
	toolMgr.ClearActiveSkillsForContext(ctx)
	if matched := toolMgr.DetectActiveSkill(ctx, message); matched != "" {
		if activePrompt, err := toolMgr.BuildActiveSkillPrompt(ctx, matched); err == nil && activePrompt != "" && !strings.Contains(prompt, activePrompt) {
			prompt += "\n\n" + activePrompt
		}
	} else if !strings.Contains(prompt, "<available_skills>") && !strings.Contains(prompt, "<active_skill>") {
		if availablePrompt, err := toolMgr.BuildAvailableSkillsPrompt(ctx); err == nil && availablePrompt != "" {
			prompt += "\n\n" + availablePrompt
		}
	}
	return prompt
}

func BuildChatSystemPrompt(ctx context.Context, toolMgr *tool.Manager, message string, interception *shared.ChatInterception, systemPromptOverride ...string) string {
	prompt := "You are Domour Chat. Reply clearly and directly to the user. Use the provided workspace context when useful."
	hasOverride := len(systemPromptOverride) > 0 && strings.TrimSpace(systemPromptOverride[0]) != ""
	// systemPromptOverride (from ChatRequest.SystemPromptOverride) replaces the
	// default persona while still preserving interception notes, extras, and skill detection.
	if hasOverride {
		prompt = systemPromptOverride[0]
	} else {
		prompt += "\n\n[Tool Guidelines]\n" +
			"- Prefer read_file, edit_file, write_file, list_dir, find_files, and grep_search over run_command for file inspection, editing, and search.\n" +
			"- Use run_command(background=true) with manage_task for long-running processes or interactive commands.\n" +
			"- Use update_steps to track multi-step work and ask_question when requirements need structured clarification."
	}

	prompt += bioniccontext.BuildInterceptionSystemNote(interception)

	// Host-injected system prompt extras (e.g. channel-specific formatting rules
	// from cosmos-star / wechatclawbot). Passed via gRPC metadata header
	// "x-domour-system-extras" on the request.
	if extras := providerruntime.RequestMetadataFromContext(ctx).SystemPromptExtras; extras != "" && !strings.Contains(prompt, extras) {
		prompt += "\n\n" + extras
	}

	prompt = AppendSkillPrompts(ctx, toolMgr, prompt, message)

	// Active when in diagnostic mode, placed at the very end.
	rmeta := providerruntime.RequestMetadataFromContext(ctx)
	if rmeta.Mode == "diagnostic" && toolMgr != nil {
		if activePrompt, err := toolMgr.BuildActiveSkillPrompt(ctx, "cosmos-star:diagnostic"); err == nil && activePrompt != "" && !strings.Contains(prompt, activePrompt) {
			prompt += "\n\n" + activePrompt
		}
	}

	return prompt
}

func BuildCopilotPrompt(userMessage, workspace, filename, before, after string, cursorOffset int32) string {
	parts := []string{strings.TrimSpace(userMessage)}
	if workspace := strings.TrimSpace(workspace); workspace != "" {
		parts = append(parts, "Workspace: "+workspace)
	}
	if filename := strings.TrimSpace(filename); filename != "" {
		parts = append(parts, "Target file: "+filename)
	}
	if before := strings.TrimSpace(before); before != "" {
		parts = append(parts, "Code before cursor:\n"+before)
	}
	if after := strings.TrimSpace(after); after != "" {
		parts = append(parts, "Code after cursor:\n"+after)
	}
	if cursorOffset > 0 {
		parts = append(parts, fmt.Sprintf("Cursor offset: %d", cursorOffset))
	}
	return strings.Join(parts, "\n\n")
}

func BuildAutopilotPrompt(goal, workspace string, constraints []string, maxSteps int32) string {
	parts := []string{
		"Goal: " + goal,
		"Workspace: " + FirstNonEmpty(strings.TrimSpace(workspace), "not provided"),
	}
	if len(constraints) > 0 {
		parts = append(parts, "Constraints: "+strings.Join(constraints, "; "))
	} else {
		parts = append(parts, "Constraints: none provided")
	}
	if maxSteps > 0 {
		parts = append(parts, fmt.Sprintf("Max steps: %d", maxSteps))
	}
	return strings.Join(parts, "\n")
}

func FirstNonEmpty(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

func BuildChatSummaryMessage(message, workspace, filename string, historyCount int, summary string) string {
	parts := []string{
		fmt.Sprintf("Message: %s", FirstNonEmpty(strings.TrimSpace(message), "Hello.")),
	}
	if workspace := strings.TrimSpace(workspace); workspace != "" {
		parts = append(parts, fmt.Sprintf("Workspace: %s", workspace))
	}
	if filename := strings.TrimSpace(filename); filename != "" {
		parts = append(parts, fmt.Sprintf("File: %s", filename))
	}
	parts = append(parts,
		fmt.Sprintf("History messages: %d", historyCount),
		summary,
	)
	return strings.Join(parts, "\n")
}

func EstimateTokenCount(content string) int {
	var total float64
	for _, r := range content {
		if r >= 0x4e00 && r <= 0x9fff {
			total += 0.8
		} else if r == '\n' || r == '\t' || r == ' ' {
			total += 0.5
		} else {
			total += 0.3
		}
	}
	return int(total)
}

func GetModelThresholds(cfg appconfig.DomourConfig, provider, model string) (int, int) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	model = strings.ToLower(strings.TrimSpace(model))

	if cfg.Providers != nil {
		pKey := provider
		if provider == "copilot-cli" || provider == "github-copilot" {
			pKey = "github-copilot-cli"
		}
		if pCfg, ok := cfg.Providers[pKey]; ok {
			if pCfg.MaxActiveTokens > 0 && pCfg.CompressTriggerTokens > 0 {
				return pCfg.MaxActiveTokens, pCfg.CompressTriggerTokens
			}
		}
	}

	if cfg.MaxActiveTokens > 0 && cfg.CompressTriggerTokens > 0 {
		return cfg.MaxActiveTokens, cfg.CompressTriggerTokens
	}

	if strings.Contains(provider, "gemini") || strings.Contains(model, "gemini") {
		return 64000, 32000
	}
	if strings.Contains(provider, "openai") || strings.Contains(model, "gpt-") ||
		strings.Contains(provider, "deepseek") || strings.Contains(model, "deepseek") ||
		strings.Contains(provider, "qwen") || strings.Contains(model, "qwen") ||
		strings.Contains(provider, "agy-sdk") || strings.Contains(provider, "agy_sdk") {
		return 24000, 16000
	}
	if strings.Contains(provider, "llamacpp") || strings.Contains(provider, "ollama") || strings.Contains(model, "llamacpp") || strings.Contains(model, "ollama") {
		return 4000, 3000
	}
	if strings.Contains(provider, "copilot") || strings.Contains(provider, "qoder") {
		return 3000, 2000
	}

	return 16000, 8000
}
