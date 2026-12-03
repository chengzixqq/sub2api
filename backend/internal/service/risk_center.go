package service

import (
	"context"
	"encoding/json"
	"time"
)

type RefusalEventFilter struct {
	UserID, GroupID, ChannelID int64
	Category                   string
	From, To                   *time.Time
}

type RefusalPenaltyFilter struct {
	UserID      int64
	State, Kind string
}

type RiskPage struct {
	Items []json.RawMessage
	Total int64
}

// RefusalLiftResult carries the committed effects for auditing alongside the API response.
type RefusalLiftResult struct {
	Penalty      json.RawMessage
	Kind         string
	StrikesReset bool
}

type RiskCenterStore interface {
	ListRefusalEvents(context.Context, RefusalEventFilter, int, int) (RiskPage, error)
	ListRefusalPenalties(context.Context, RefusalPenaltyFilter, int, int) (RiskPage, error)
	LiftRefusalPenalty(context.Context, int64, int64, string) (*RefusalLiftResult, error)
	ResetRefusalStrikes(context.Context, int64) (time.Time, error)
	RefusalOverview(context.Context, string, int) (json.RawMessage, error)
	RefusalProfile(context.Context, int64, RefusalPenaltyConfig) (json.RawMessage, error)
}
