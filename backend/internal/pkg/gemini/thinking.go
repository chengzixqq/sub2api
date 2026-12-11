package gemini

import (
	"strconv"
	"strings"
)

// ThinkingParameter identifies the effort control supported by a Gemini model.
type ThinkingParameter int

const (
	ThinkingParameterNone ThinkingParameter = iota
	ThinkingParameterBudget
	ThinkingParameterLevel
)

// ThinkingParameterForModel selects budgets for Gemini 2.5 and levels for
// Gemini 3 and later. Non-thinking model families have no effort mapping.
func ThinkingParameterForModel(model string) ThinkingParameter {
	name := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "models/")
	rest, ok := strings.CutPrefix(name, "gemini-")
	if !ok {
		return ThinkingParameterNone
	}
	for _, kind := range []string{"image", "tts", "embedding", "live", "audio"} {
		if strings.Contains(rest, kind) {
			return ThinkingParameterNone
		}
	}
	version, _, _ := strings.Cut(rest, "-")
	majorText, minorText, _ := strings.Cut(version, ".")
	major, err := strconv.Atoi(majorText)
	if err != nil {
		return ThinkingParameterNone
	}
	minor := 0
	if minorText != "" {
		if minor, err = strconv.Atoi(minorText); err != nil {
			return ThinkingParameterNone
		}
	}
	switch {
	case major >= 3:
		return ThinkingParameterLevel
	case major == 2 && minor >= 5:
		return ThinkingParameterBudget
	default:
		return ThinkingParameterNone
	}
}

// ThinkingBudgetForEffort maps recognized effort levels for Gemini 2.5.
// Callers preserve explicit numeric budgets separately.
func ThinkingBudgetForEffort(model, effort string) (int, bool) {
	switch effort {
	case "none", "minimal":
		return 0, true
	case "low":
		return 1024, true
	case "medium":
		return 8192, true
	case "high", "xhigh", "max":
		if strings.Contains(strings.ToLower(model), "pro") {
			return 32768, true
		}
		return 24576, true
	default:
		return 0, false
	}
}
