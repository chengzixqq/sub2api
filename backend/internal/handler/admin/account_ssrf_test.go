//go:build unit

package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestVendorPreviewAndImportRejectPrivateEndpoints(t *testing.T) {
	h := &AccountHandler{}
	scope := service.WithScope(t.Context(), service.Scope{WorkspaceID: 2})
	for _, tc := range []struct {
		handler gin.HandlerFunc
		body    string
	}{
		{h.SyncUpstreamModelsPreview, `{"platform":"openai","type":"apikey","api_key":"test","base_url":"http://127.0.0.1"}`},
		{h.BatchCreate, `{"accounts":[{"platform":"openai","type":"apikey","name":"test","credentials":{"base_url":"http://10.1.1.2"}}]}`},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequestWithContext(scope, http.MethodPost, "/", strings.NewReader(tc.body))
		c.Request.Header.Set("Content-Type", "application/json")
		tc.handler(c)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), "public")
	}
	_, err := h.importData(scope, DataImportRequest{Data: DataPayload{Accounts: []DataAccount{{Credentials: map[string]any{"api_base_urls": map[string]any{"responses": "https://100.64.1.2"}}}}}})
	require.ErrorContains(t, err, "public")
}
