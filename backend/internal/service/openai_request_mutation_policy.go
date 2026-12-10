package service

import (
	"context"

	"github.com/gin-gonic/gin"
)

// openAIRequestMutationPolicy resolves the request-scoped OpenAI compatibility
// controls. Settings failures intentionally fall back to the defaults so an
// explicit request parameter and encrypted reasoning payload are preserved.
func (s *OpenAIGatewayService) openAIRequestMutationPolicy(
	ctx context.Context,
	c *gin.Context,
	account *Account,
) ClaudeCustomizationSettings {
	if s == nil || s.settingService == nil {
		return DefaultClaudeCustomizationSettings()
	}
	return s.settingService.ResolveClaudeCustomizationForRequest(ctx, c, account)
}
