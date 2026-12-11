package claude

// ThinkingEnabledByDefault follows the model configuration table at
// https://platform.claude.com/docs/en/build-with-claude/thinking.
func ThinkingEnabledByDefault(model string) bool {
	switch normalizeEffortModelID(model) {
	case "claude-opus-5", "claude-opus-5-5",
		"claude-sonnet-5", "claude-sonnet-5-5", "claude-haiku-5-5",
		"claude-fable-5", "claude-fable-5-1", "claude-fable-5-2",
		"claude-mythos-preview", "claude-mythos-5", "claude-mythos-5-1", "claude-mythos-5-2":
		return true
	default:
		return false
	}
}

// RejectsThinkingBudget identifies known models that reject manual thinking.
// Unknown compatible models retain their upstream-defined budget behavior.
func RejectsThinkingBudget(model string) bool {
	id := normalizeEffortModelID(model)
	return (ThinkingEnabledByDefault(id) && id != "claude-mythos-preview") ||
		id == "claude-opus-4-7" || id == "claude-opus-4-8"
}
