package dto

import "strings"

const (
	secretMaskPrefixRunes = 3
	secretMaskSuffixRunes = 4
	deletedAPIKeyPrefix   = "__deleted__"
)

// MaskAPIKey keeps the first 3 and last 4 characters ("sk-…3f9a"). Deleted
// keys are stored as a "__deleted__" tombstone and mask to "".
func MaskAPIKey(key string) string {
	if strings.HasPrefix(key, deletedAPIKeyPrefix) {
		return ""
	}
	return maskSecret(key, 1)
}

// MaskRedeemCode shows edges only when at least eight characters stay hidden.
func MaskRedeemCode(code string) string {
	return maskSecret(code, 8)
}

func maskSecret(secret string, minHidden int) string {
	if secret == "" {
		return ""
	}
	runes := []rune(secret)
	if len(runes) < secretMaskPrefixRunes+secretMaskSuffixRunes+minHidden {
		return "…"
	}
	return string(runes[:secretMaskPrefixRunes]) + "…" + string(runes[len(runes)-secretMaskSuffixRunes:])
}

// HideFullKey blanks the plaintext key, keeping key_masked (key_view=masked).
func (k *APIKey) HideFullKey() {
	if k != nil {
		k.Key = ""
	}
}
