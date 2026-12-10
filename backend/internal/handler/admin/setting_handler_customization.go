package admin

import (
	"errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"net/http"
)

// GetClaudeCustomizationSchema returns the ordered fields used by admin settings.
func (h *SettingHandler) GetClaudeCustomizationSchema(c *gin.Context) {
	response.Success(c, service.ClaudeCustomizationFields())
}

// GetClaudeCustomization returns the global Claude compatibility policy.
func (h *SettingHandler) GetClaudeCustomization(c *gin.Context) {
	cfg, invalid, err := h.settingService.ClaudeCustomizationWithInvalidFields(c.Request.Context())
	if errors.Is(err, service.ErrClaudeCustomizationCorrupt) {
		response.ErrorWithDetails(c, http.StatusInternalServerError, err.Error(), "CLAUDE_CUSTOMIZATION_CORRUPT", nil)
		return
	}
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{
		"invalid_fields": invalid,
		"hits":           customizationHits(c, h.settingService, nil),
		"global":         cfg,
		"defaults":       service.DefaultClaudeCustomizationSettings(),
		"precedence":     []string{"account", "global", "defaults"},
	})
}

func customizationHits(c *gin.Context, settings *service.SettingService, accountID *int64) map[string]service.AlignmentHitCounts {
	hits, _ := settings.AlignmentHits().Summary(c.Request.Context(), accountID)
	return hits
}

// UpdateClaudeCustomization merges explicitly supplied fields into the policy.
func (h *SettingHandler) UpdateClaudeCustomization(c *gin.Context) {
	var req map[string]any
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid customization settings: "+err.Error())
		return
	}
	if req == nil {
		response.BadRequest(c, "customization settings must be an object")
		return
	}
	cfg, err := h.settingService.PatchClaudeCustomizationSettings(c.Request.Context(), req)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	response.Success(c, gin.H{"global": cfg})
}

type applyClaudeCustomizationPresetRequest struct {
	Preset string `json:"preset" binding:"required"`
}

// ApplyClaudeCustomizationPreset applies one of the built-in policy presets.
func (h *SettingHandler) ApplyClaudeCustomizationPreset(c *gin.Context) {
	var req applyClaudeCustomizationPresetRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid preset: "+err.Error())
		return
	}
	persisted, err := h.settingService.PatchClaudeCustomizationSettings(c.Request.Context(), map[string]any{"preset": req.Preset})
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	response.Success(c, gin.H{"global": persisted})
}

// ResetClaudeCustomization restores the recommended magic preset.
func (h *SettingHandler) ResetClaudeCustomization(c *gin.Context) {
	cfg := service.DefaultClaudeCustomizationSettings()
	if err := h.settingService.SetClaudeCustomizationSettings(c.Request.Context(), cfg); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"global": cfg})
}

func (h *SettingHandler) ResetClaudeCustomizationField(c *gin.Context) {
	if err := h.settingService.ResetClaudeCustomizationField(c.Request.Context(), c.Param("field")); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	h.GetClaudeCustomization(c)
}
