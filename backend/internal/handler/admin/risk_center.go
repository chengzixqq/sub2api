package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type RiskCenterHandler struct {
	Service *service.RefusalPenaltyService
	Groups  interface {
		GetRiskGroup(context.Context, int64) (*service.Group, error)
	}
}

func (h RiskCenterHandler) Register(admin *gin.RouterGroup) {
	g := admin.Group("/risk-center")
	g.GET("/config", h.config)
	g.PUT("/config", h.saveConfig)
	g.GET("/overview", h.overview)
	g.GET("/events", h.events)
	g.GET("/penalties", h.penalties)
	g.POST("/penalties/:id/lift", h.lift)
	g.GET("/users/:id/profile", h.profile)
	g.POST("/users/:id/reset-strikes", h.reset)
}

func riskResult(c *gin.Context, data any, err error) {
	if !response.ErrorFrom(c, err) {
		response.Success(c, data)
	}
}
func (h RiskCenterHandler) config(c *gin.Context) {
	v, err := h.Service.Config(c.Request.Context())
	riskResult(c, v, err)
}

func requiredFields(raw map[string]json.RawMessage, fields ...string) error {
	for _, f := range fields {
		if v := raw[f]; len(v) == 0 || string(v) == "null" {
			return fmt.Errorf("%s is required", f)
		}
	}
	return nil
}
func parseRiskConfig(raw json.RawMessage) (service.RefusalPenaltyConfig, error) {
	cfg := service.DefaultRefusalPenaltyConfig()
	var fields, categories map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return cfg, err
	}
	if err := requiredFields(fields, "enabled", "block_scope", "block_durations_minutes", "disable_after_strikes", "block_mode", "disable_enabled", "disable_minutes", "count_window_minutes", "user_policies", "categories", "group_mode", "group_ids", "exempt_user_ids"); err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(fields["categories"], &categories); err != nil {
		return cfg, fmt.Errorf("categories: %w", err)
	}
	if err := requiredFields(categories, "frontier_llm", "reasoning_extraction", "cyber", "bio", "general_harms", "unknown"); err != nil {
		return cfg, fmt.Errorf("categories.%w", err)
	}
	var policies []map[string]json.RawMessage
	if err := json.Unmarshal(fields["user_policies"], &policies); err != nil {
		return cfg, fmt.Errorf("user_policies: %w", err)
	}
	for i, policy := range policies {
		if err := requiredFields(policy, "id", "user_ids", "block_scope", "block_mode", "block_durations_minutes", "disable_enabled", "disable_after_strikes", "disable_minutes", "count_window_minutes"); err != nil {
			return cfg, fmt.Errorf("user_policies[%d].%w", i, err)
		}
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, err
	}
	if cfg.GroupMode == "all" {
		cfg.GroupIDs = []int64{}
	}
	return cfg, cfg.Validate()
}
func (h RiskCenterHandler) saveConfig(c *gin.Context) {
	var raw json.RawMessage
	if err := c.ShouldBindJSON(&raw); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	cfg, err := parseRiskConfig(raw)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	for _, id := range cfg.GroupIDs {
		if h.Groups == nil {
			response.ErrorFrom(c, errors.New("group lookup unavailable"))
			return
		}
		_, err = h.Groups.GetRiskGroup(c.Request.Context(), id)
		if errors.Is(err, service.ErrGroupNotFound) {
			response.BadRequest(c, fmt.Sprintf("group_ids contains a nonexistent group: %d", id))
			return
		}
		if response.ErrorFrom(c, err) {
			return
		}
	}
	riskResult(c, cfg, h.Service.SaveConfig(c.Request.Context(), cfg))
}

func (h RiskCenterHandler) overview(c *gin.Context) {
	period := c.DefaultQuery("range", "24h")
	if period != "24h" && period != "7d" {
		response.BadRequest(c, "range must be 24h or 7d")
		return
	}
	ctx := c.Request.Context()
	cfg, err := h.Service.Config(ctx)
	if response.ErrorFrom(c, err) {
		return
	}
	data, err := h.Service.RefusalOverview(ctx, period, cfg.CountWindowMinutes)
	riskResult(c, data, err)
}
func riskID(c *gin.Context, field string) (int64, bool) {
	raw := c.Query(field)
	if field == "id" {
		raw = c.Param("id")
	} else if raw == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		response.BadRequest(c, field+" must be a positive integer")
		return 0, false
	}
	return n, true
}
func riskDate(c *gin.Context, name string) (*time.Time, bool) {
	raw := c.Query(name)
	if raw == "" {
		return nil, true
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		response.BadRequest(c, name+" must be RFC3339")
		return nil, false
	}
	return &t, true
}
func (h RiskCenterHandler) events(c *gin.Context) {
	user, ok := riskID(c, "user_id")
	if !ok {
		return
	}
	group, ok := riskID(c, "group_id")
	if !ok {
		return
	}
	channel, ok := riskID(c, "channel_id")
	if !ok {
		return
	}
	from, ok := riskDate(c, "from")
	if !ok {
		return
	}
	to, ok := riskDate(c, "to")
	if !ok {
		return
	}
	if from != nil && to != nil && from.After(*to) {
		response.BadRequest(c, "from must precede to")
		return
	}
	page, size := response.ParsePagination(c)
	data, err := h.Service.ListRefusalEvents(c.Request.Context(), service.RefusalEventFilter{UserID: user, GroupID: group, ChannelID: channel, From: from, To: to, Category: c.Query("category")}, page, size)
	if !response.ErrorFrom(c, err) {
		response.Paginated(c, data.Items, data.Total, page, size)
	}
}
func (h RiskCenterHandler) penalties(c *gin.Context) {
	user, ok := riskID(c, "user_id")
	if !ok {
		return
	}
	state, kind := c.DefaultQuery("state", "active"), c.Query("kind")
	if state != "active" && state != "all" {
		response.BadRequest(c, "state must be active or all")
		return
	}
	if kind != "" && kind != "block" && kind != "disable" {
		response.BadRequest(c, "kind must be block or disable")
		return
	}
	page, size := response.ParsePagination(c)
	data, err := h.Service.ListRefusalPenalties(c.Request.Context(), service.RefusalPenaltyFilter{UserID: user, State: state, Kind: kind}, page, size)
	if !response.ErrorFrom(c, err) {
		response.Paginated(c, data.Items, data.Total, page, size)
	}
}

func riskNote(c *gin.Context) (string, bool) {
	var b struct {
		Note string `json:"note"`
	}
	err := c.ShouldBindJSON(&b)
	note := httputil.NormalizePersistentText(b.Note, 0)
	if (err != nil && !errors.Is(err, io.EOF)) || utf8.RuneCountInString(note) > 500 {
		response.BadRequest(c, "note must contain at most 500 characters")
		return "", false
	}
	return note, true
}
func (h RiskCenterHandler) lift(c *gin.Context) {
	id, ok := riskID(c, "id")
	if !ok {
		return
	}
	note, ok := riskNote(c)
	if !ok {
		return
	}
	actor, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok || actor.UserID <= 0 {
		response.Unauthorized(c, "Missing admin identity")
		return
	}
	result, err := h.Service.LiftRefusalPenalty(c.Request.Context(), id, actor.UserID, note)
	if response.ErrorFrom(c, err) {
		return
	}
	middleware.SetAuditExtra(c, map[string]any{"penalty_kind": result.Kind, "strikes_reset": result.StrikesReset})
	response.Success(c, result.Penalty)
}

func (h RiskCenterHandler) profile(c *gin.Context) {
	id, ok := riskID(c, "id")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	cfg, err := h.Service.Config(ctx)
	if response.ErrorFrom(c, err) {
		return
	}
	data, err := h.Service.RefusalProfile(ctx, id, cfg)
	riskResult(c, data, err)
}
func (h RiskCenterHandler) reset(c *gin.Context) {
	id, ok := riskID(c, "id")
	if !ok {
		return
	}
	if _, ok = riskNote(c); !ok {
		return
	}
	at, err := h.Service.ResetRefusalStrikes(c.Request.Context(), id)
	riskResult(c, gin.H{"current_strikes": 0, "strike_reset_at": at}, err)
}
