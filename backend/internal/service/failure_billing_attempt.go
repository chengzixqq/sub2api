package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

// Match the final settlement's correlation identity before detaching the worker.
func FailureBillingAttemptBase(ctx context.Context) string {
	return resolveUsageBillingRequestID(ctx, "")
}

func FailureBillingAttemptID(base string, attempt int) string {
	suffix := ":" + strconv.Itoa(attempt)
	id := "attempt:" + base + suffix
	if len(id) <= 64 {
		return id
	}
	hash := sha256.Sum256([]byte(base))
	digest := hex.EncodeToString(hash[:20])
	return "attempt:" + digest[:min(len(digest), 64-len("attempt:")-len(suffix))] + suffix
}

func hasReportedFailureInput(u ClaudeUsage) bool {
	return u.InputTokens > 0 || u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0 ||
		u.CacheCreation5mTokens > 0 || u.CacheCreation1hTokens > 0 || u.CacheCreation30mTokens > 0 || u.CacheCreation12hTokens > 0 ||
		u.ImageInputTokens > 0 || u.ImageCacheReadTokens > 0 || u.HasCompactionUsage() || u.HasAdvisorUsage()
}
