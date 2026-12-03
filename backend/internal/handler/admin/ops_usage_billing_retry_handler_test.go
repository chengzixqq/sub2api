package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type billingRetryResolutionStub struct {
	service.BillingRetryQueue
	actor, note string
}

func (s *billingRetryResolutionStub) Resolve(_ context.Context, _ int64, _ bool, actor, note string) error {
	s.actor = actor
	s.note = note
	return nil
}

func (s *billingRetryResolutionStub) Stats(context.Context) (service.BillingRetryHealth, error) {
	return service.BillingRetryHealth{}, nil
}

func (s *billingRetryResolutionStub) Claim(context.Context, string, int, time.Duration) ([]service.BillingRetryItem, error) {
	return nil, nil
}

func TestBillingRetryOpsHealthCountsInvalidFiles(t *testing.T) {
	dir := t.TempDir()
	w := service.NewUsageBillingRetryWorker(&billingRetryResolutionStub{}, nil, nil, service.BillingSpoolDirectory(dir))
	path := filepath.Join(dir, "billing-spool", "retained.jsonl.invalid")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0600))
	w.Start()
	defer w.Stop()
	h := NewOpsHandler(&service.OpsService{})
	router := gin.New()
	const pathPrefix = "/api/v1/admin/ops/usage-billing-retry"
	h.RegisterBillingRetryRoutes(router.Group(pathPrefix))
	result := httptest.NewRecorder()
	router.ServeHTTP(result, httptest.NewRequest(http.MethodGet, pathPrefix+"/health", nil))
	require.Equal(t, http.StatusOK, result.Code)
	require.Contains(t, result.Body.String(), `"spool_invalid_files":1`)
}

func TestBillingRetryOpsPermissionsAndDiscard(t *testing.T) {
	const path = "/api/v1/admin/ops/usage-billing-retry"
	read := adminaccess.Policy{GlobalPermissions: []string{"ops.read"}}
	write := adminaccess.Policy{GlobalPermissions: []string{"ops.billing-retry.write"}}
	for _, endpoint := range []string{"/health", "/items"} {
		require.True(t, adminaccess.RouteAllowed(read, http.MethodGet, path+endpoint))
	}
	for _, action := range []string{"retry", "discard"} {
		route := path + "/items/:id/" + action
		require.False(t, adminaccess.RouteAllowed(read, http.MethodPost, route))
		require.True(t, adminaccess.RouteAllowed(write, http.MethodPost, route))
	}
	q := &billingRetryResolutionStub{}
	w := service.NewUsageBillingRetryWorker(q, nil, nil, service.BillingSpoolDirectory(t.TempDir()))
	router := gin.New()
	router.POST("/items/:id/discard", func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 123})
		resolveBillingRetry(false)(c, w)
	})
	for _, tc := range []struct {
		body   string
		status int
	}{{"{}", 400}, {`{"note":"  "}`, 400}, {`{"note":" reconciled "}`, 200}} {
		result := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/items/1/discard", strings.NewReader(tc.body))
		router.ServeHTTP(result, req)
		require.Equal(t, tc.status, result.Code)
		if tc.status == 400 {
			require.Empty(t, q.actor)
		}
	}
	require.Equal(t, "123", q.actor)
	require.Equal(t, "reconciled", q.note)
}
