//go:build unit

package repository

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type httpRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f httpRoundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestUpstreamAccountNetworkPolicy(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.AllowPrivateHosts = true
	cfg.Gateway.ConnectionPoolIsolation = config.ConnectionPoolIsolationProxy
	up := ProvideHTTPUpstream(cfg, db)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(server.Close)
	for _, tc := range []struct{ id, workspace int64 }{{11, 0}, {12, 1}, {13, 2}} {
		mock.ExpectQuery("SELECT workspace_id FROM accounts").WithArgs(tc.id).WillReturnRows(sqlmock.NewRows([]string{"workspace_id"}).AddRow(tc.workspace))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		require.NoError(t, err)
		resp, err := up.Do(req, "", tc.id, 1)
		if tc.workspace == 2 {
			require.ErrorIs(t, err, netguard.ErrBlocked)
		} else {
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
		}
		for _, addr := range []string{"169.254.169.254", "100.100.100.200"} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr, nil)
			require.NoError(t, err)
			_, err = up.Do(req, "", tc.id, 1)
			require.ErrorIs(t, err, netguard.ErrBlocked)
		}
	}
	for _, target := range []string{"http://10.1.2.3", "http://100.64.1.2"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		require.NoError(t, err)
		_, err = up.Do(req, "", 13, 1)
		require.ErrorIs(t, err, netguard.ErrBlocked)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://192.0.2.1", nil)
	require.NoError(t, err)
	for _, proxy := range []string{server.URL, "socks5h://127.0.0.1:1080"} {
		_, err = up.Do(req, proxy, 13, 1)
		require.ErrorIs(t, err, netguard.ErrBlocked)
	}
	_, err = up.Do(req.WithContext(service.WithScope(t.Context(), service.Scope{WorkspaceID: 2})), server.URL, 0, 1)
	require.ErrorIs(t, err, netguard.ErrBlocked)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpstreamWorkspaceLookupUsesStoredAccount(t *testing.T) {
	repo, owner, vendor := newWorkspaceScopeAccountRepo(t)
	up := ProvideHTTPUpstream(nil, repo.sql.(*sql.DB))
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(target.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target.URL, nil)
	require.NoError(t, err)
	resp, err := up.Do(req, "", owner, 1)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	_, err = up.Do(req, "", vendor, 1)
	require.ErrorIs(t, err, netguard.ErrBlocked)
	_, err = up.Do(req, "", vendor+100, 1)
	require.ErrorIs(t, err, netguard.ErrBlocked)
	require.NotErrorIs(t, err, sql.ErrNoRows)
}

func TestUpstreamWorkspaceContextSkipsDatabaseLookup(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	up := ProvideHTTPUpstream(nil, db)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer target.Close()
	req, err := http.NewRequestWithContext(netguard.WithWorkspaceID(t.Context(), 99, 1), http.MethodGet, target.URL, nil)
	require.NoError(t, err)
	resp, err := up.Do(req, "", 99, 1)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpstreamWorkspaceContextDoesNotRelaxVendorScope(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	up := ProvideHTTPUpstream(nil, db)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer target.Close()
	ctx := netguard.WithWorkspaceID(t.Context(), 99, 1)
	ctx = service.WithScope(ctx, service.VendorScope(1, service.WorkspacePermissions{}))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.URL, nil)
	require.NoError(t, err)

	_, err = up.Do(req, "", 99, 1)
	require.ErrorIs(t, err, netguard.ErrBlocked)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpstreamColdCacheDBFailureIsSharedAndDoesNotFailRequests(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery("SELECT workspace_id FROM accounts").WithArgs(int64(77)).WillDelayFor(50 * time.Millisecond).WillReturnError(errors.New("pq: too many clients already"))
	up := ProvideHTTPUpstream(nil, db).(*httpUpstreamService)
	entry, err := up.getClientEntry("", 77, 8, service.HTTPUpstreamProfileDefault, false, false, netguard.PublicOnly)
	require.NoError(t, err)
	entry.client.Transport = httpRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
	})
	const n = 8
	results := make(chan error, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://192.0.2.77/", nil)
			if err == nil {
				var resp *http.Response
				resp, err = up.Do(req, "", 77, 8)
				if err == nil {
					err = resp.Body.Close()
				}
			}
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpstreamUnknownWorkspaceUsesAccountLookup(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	up := ProvideHTTPUpstream(nil, db).(*httpUpstreamService)
	ctx := netguard.WithWorkspaceID(t.Context(), 17, 0)
	mock.ExpectQuery("SELECT workspace_id").WithArgs(int64(17)).WillReturnError(sql.ErrConnDone)
	require.Equal(t, netguard.PublicOnly, up.networkPolicy(ctx, 17))
	for _, tc := range []struct {
		id, workspace int64
		want          netguard.Policy
	}{
		{17, 4, netguard.PublicOnly}, {18, 0, netguard.MetadataOnly},
	} {
		mock.ExpectQuery("SELECT workspace_id").WithArgs(tc.id).WillReturnRows(sqlmock.NewRows([]string{"workspace_id"}).AddRow(tc.workspace))
		ctx := netguard.WithWorkspaceID(t.Context(), tc.id, 0)
		for range 2 {
			require.Equal(t, tc.want, up.networkPolicy(ctx, tc.id))
		}
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUpstreamWorkspaceHintOnlyAppliesToSelectedAccount(t *testing.T) {
	up := ProvideHTTPUpstream(nil, nil).(*httpUpstreamService)
	ctx := netguard.WithWorkspaceID(t.Context(), 47, 1)
	require.Equal(t, netguard.MetadataOnly, up.networkPolicy(ctx, 47))
	require.Equal(t, netguard.PublicOnly, up.networkPolicy(ctx, 48))
}
