package handler

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type openAIWSContinuationGatewayCache struct {
	service.GatewayCache
	mu          sync.Mutex
	responseKey string
	accountID   int64
	lookups     int
	refreshes   int
}

func (s *openAIWSContinuationGatewayCache) GetSessionAccountID(_ context.Context, groupID int64, key string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if groupID == 4201 && key == s.responseKey {
		s.lookups++
		if s.accountID > 0 {
			return s.accountID, nil
		}
	}
	return 0, service.ErrStickySessionNotFound
}

func (s *openAIWSContinuationGatewayCache) SetSessionAccountID(_ context.Context, groupID int64, key string, _ int64, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Previous-response selection refreshes this binding before forwarding.
	if groupID == 4201 && key == s.responseKey {
		s.refreshes++
	}
	return nil
}

func (s *openAIWSContinuationGatewayCache) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}

func (s *openAIWSContinuationGatewayCache) DeleteSessionAccountID(context.Context, int64, string) error {
	return nil
}

func TestOpenAIResponsesWebSocket_PreservesFirstFrameContinuation(t *testing.T) {
	const previousResponseID = "resp_explicit_external_anchor"
	tests := []struct {
		name               string
		platform           string
		ingressMode        string
		previousResponseID string
		stickyAccountID    int64
	}{
		{
			name:               "grok_http_bridge_with_id",
			platform:           service.PlatformGrok,
			previousResponseID: previousResponseID,
		},
		{
			name:     "grok_http_bridge_without_id",
			platform: service.PlatformGrok,
		},
		{
			name:               "openai_passthrough_sticky_miss",
			platform:           service.PlatformOpenAI,
			ingressMode:        service.OpenAIWSIngressModePassthrough,
			previousResponseID: previousResponseID,
		},
		{
			name:               "openai_passthrough_sticky_hit",
			platform:           service.PlatformOpenAI,
			ingressMode:        service.OpenAIWSIngressModePassthrough,
			previousResponseID: previousResponseID,
			stickyAccountID:    9901,
		},
		{
			name:        "openai_passthrough_without_id",
			platform:    service.PlatformOpenAI,
			ingressMode: service.OpenAIWSIngressModePassthrough,
		},
		{
			name:               "openai_ctx_pool_sticky_miss",
			platform:           service.PlatformOpenAI,
			ingressMode:        service.OpenAIWSIngressModeCtxPool,
			previousResponseID: previousResponseID,
		},
		{
			name:               "openai_ctx_pool_sticky_hit",
			platform:           service.PlatformOpenAI,
			ingressMode:        service.OpenAIWSIngressModeCtxPool,
			previousResponseID: previousResponseID,
			stickyAccountID:    9901,
		},
		{
			name:        "openai_ctx_pool_without_id",
			platform:    service.PlatformOpenAI,
			ingressMode: service.OpenAIWSIngressModeCtxPool,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := `{"type":"response.create","model":"gpt-5.4","stream":false,"input":[{"type":"message","role":"user","content":"Continue from the existing response."}]}`
			if tc.platform == service.PlatformGrok {
				var err error
				payload, err = sjson.Set(payload, "model", "grok-4.3")
				require.NoError(t, err)
			}
			if tc.previousResponseID != "" {
				var err error
				payload, err = sjson.Set(payload, "previous_response_id", tc.previousResponseID)
				require.NoError(t, err)
			}
			cache := &openAIWSContinuationGatewayCache{
				responseKey: fmt.Sprintf("openai:response:%x", sha256.Sum256([]byte(previousResponseID))),
				accountID:   tc.stickyAccountID,
			}

			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				firstPayload:    payload,
				accountPlatform: tc.platform,
				ingressMode:     tc.ingressMode,
				gatewayCache:    cache,
				group:           &service.Group{ID: 4201, Platform: tc.platform},
			})

			upstreamPreviousResponseID := gjson.GetBytes(got.upstreamFirstPayload, "previous_response_id")
			assert.Equal(t, tc.previousResponseID != "", upstreamPreviousResponseID.Exists(), "upstream payload: %s", got.upstreamFirstPayload)
			assert.Equal(t, tc.previousResponseID, upstreamPreviousResponseID.String(), "upstream must receive the explicit continuation anchor")
			assert.JSONEq(t, gjson.Get(payload, "input").Raw, gjson.GetBytes(got.upstreamFirstPayload, "input").Raw)
			assert.Equal(t, gjson.Get(payload, "model").String(), gjson.GetBytes(got.upstreamFirstPayload, "model").String())

			cache.mu.Lock()
			lookups, refreshes := cache.lookups, cache.refreshes
			cache.mu.Unlock()
			if tc.platform == service.PlatformOpenAI && tc.previousResponseID != "" {
				assert.Positive(t, lookups, "scheduler must look up the continuation binding")
			}
			if tc.stickyAccountID > 0 {
				assert.Positive(t, refreshes, "sticky selection must refresh the bound previous response")
			} else {
				assert.Zero(t, refreshes, "unbound responses must reach upstream through normal scheduling")
			}
		})
	}
}
