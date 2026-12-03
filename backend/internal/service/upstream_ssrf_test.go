//go:build unit

package service

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
	"github.com/gin-gonic/gin"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestMonitorReservedNetworks(t *testing.T) {
	for _, addr := range []string{"198.18.1.2", "240.0.0.1", "192.0.0.8", "64:ff9b::1", "224.0.1.1", "ff05::1"} {
		require.True(t, isPrivateIP(net.ParseIP(addr)), addr)
	}
}

func TestWebSocketBlocksMetadata(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, _, _, err := newDefaultOpenAIWSClientDialer().Dial(ctx, "ws://metadata.invalid", nil, "http://100.100.100.200:80")
	require.ErrorContains(t, err, "not allowed")
}

func TestAccountTestEchoLimit(t *testing.T) {
	data := strings.Repeat("x", 70<<10)
	r := strings.NewReader(data)
	body, err := readAccountTestBody(r)
	require.NoError(t, err)
	require.Len(t, body, 65536)
	require.Equal(t, len(data)-65536, r.Len())
	for _, tc := range []struct {
		owner bool
		want  int
	}{{true, 1200}, {false, 512}} {
		svc, _, _, c, rec := newTypeSafeAccountTestFixture(t, http.StatusBadGateway, strings.Repeat("x", 1200))
		ctx := WithScope(c.Request.Context(), Scope{WorkspaceID: 3, Unrestricted: tc.owner})
		c.Request = c.Request.WithContext(ctx)
		err := svc.testTypeSafeAccountConnection(c, &Account{Platform: PlatformTypeSafe, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "test"}}, "")
		require.Error(t, err)
		_, msg := parseTestSSEOutput(rec.Body.String())
		require.Equal(t, "API returned 502: "+strings.Repeat("x", tc.want), msg)
	}
}

func TestVendorSavedUpstreamURLs(t *testing.T) {
	vendor := WithScope(t.Context(), Scope{WorkspaceID: 3})
	owner := WithScope(t.Context(), Scope{Unrestricted: true})
	for _, tc := range []struct{ creds, extra map[string]any }{
		{map[string]any{"base_url": "http://127.0.0.1"}, nil},
		{map[string]any{"api_base_urls": map[string]any{"responses": "https://100.64.0.1"}}, nil},
		{nil, map[string]any{"custom_base_url": "http://10.1.1.1"}},
	} {
		input := &CreateAccountInput{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: tc.creds}
		_, err := buildAccountForCreate(vendor, input, tc.extra)
		require.ErrorContains(t, err, "public")
		_, err = buildAccountForCreate(owner, input, tc.extra)
		require.NoError(t, err)
		_, err = (&adminServiceImpl{}).BulkUpdateAccounts(vendor, &BulkUpdateAccountsInput{Credentials: tc.creds, Extra: tc.extra})
		require.ErrorContains(t, err, "public")
	}
	_, err := (&adminServiceImpl{}).CreateProxy(vendor, &CreateProxyInput{Host: "127.0.0.1"})
	require.ErrorContains(t, err, "public")
	require.NoError(t, ValidateVendorProxyHost(owner, "127.0.0.1"))
	require.NoError(t, ValidateVendorProxyHost(vendor, "192.0.2.1"))
}

func TestAntigravityForwardAppliesOperatorURLPolicy(t *testing.T) {
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.Enabled = true
	cfg.Security.URLAllowlist.UpstreamHosts = []string{"allowed.test"}
	svc := AntigravityGatewayService{settingService: &SettingService{cfg: cfg}}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	a := &Account{Credentials: map[string]any{"base_url": "https://elsewhere.test", "api_key": "test"}}
	_, err := svc.ForwardUpstream(t.Context(), c, a, nil)
	require.ErrorContains(t, err, "invalid base_url")
}

func TestVendorContentPreviewUsesOneBudgetAcrossEvents(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(WithScope(t.Context(), Scope{WorkspaceID: 2}), http.MethodGet, "/", nil)
	s := &AccountTestService{}
	for range 3 {
		s.sendEvent(c, TestEvent{Type: "content", Text: strings.Repeat("x", 320)})
	}
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	message, _ := parseTestSSEOutput(rec.Body.String())
	require.Len(t, message, 512)
	require.Contains(t, rec.Body.String(), "test_complete")
}

func TestVendorUpdateAndPatchRejectPrivateEndpoints(t *testing.T) {
	ctx := WithScope(t.Context(), VendorScope(3, WorkspacePermissions{}))
	repo := &upstreamBillingProbeAdminRepo{&upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{17: {ID: 17, WorkspaceID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}}}}
	svc := &adminServiceImpl{accountRepo: repo}
	_, err := svc.UpdateAccount(ctx, 17, &UpdateAccountInput{Credentials: map[string]any{"base_url": "http://10.1.2.3"}})
	require.ErrorContains(t, err, "public")
	_, err = svc.PatchAccount(ctx, 17, &PatchAccountInput{ExtraPatch: map[string]any{"custom_base_url": "http://100.64.0.1"}})
	require.ErrorContains(t, err, "public")

	proxies := &updatingProxyRepoStub{proxyRepoStub: &proxyRepoStub{}, proxy: &Proxy{ID: 15, WorkspaceID: 3, Host: "192.0.2.1"}}
	svc.proxyRepo = proxies
	_, err = svc.UpdateProxy(ctx, 15, &UpdateProxyInput{Host: "127.0.0.1"})
	require.ErrorContains(t, err, "public")
	require.Zero(t, proxies.updateCalls)
}

func TestGrokRealtimeAccountNetworkPolicy(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	for _, tc := range []struct {
		id   int64
		host string
	}{{1, "169.254.169.254"}, {2, "127.0.0.1"}, {2, "100.100.100.200"}} {
		account := &Account{WorkspaceID: tc.id, Platform: PlatformGrok, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://" + tc.host}}
		_, err := svc.OpenGrokRealtime(t.Context(), account, "test", "test")
		require.ErrorIs(t, err, netguard.ErrBlocked)
		require.ErrorIs(t, svc.ProbeGrokRealtime(t.Context(), account, "test", "test"), netguard.ErrBlocked)
	}
}

func TestVendorStreamErrorSharesPreviewBudget(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(WithScope(t.Context(), Scope{WorkspaceID: 2}), http.MethodGet, "/", nil)
	stream := "data: " + `{"type":"content_block_delta","delta":{"type":"text_delta","text":"seen"}}` + "\n\n" +
		"data: " + `{"type":"error","error":{"message":"` + strings.Repeat("x", 900) + `"}}` + "\n\n"
	err := (&AccountTestService{}).processClaudeStream(c, strings.NewReader(stream))
	require.Error(t, err)
	content, message := parseTestSSEOutput(rec.Body.String())
	require.Equal(t, "seen", content)
	require.Equal(t, strings.Repeat("x", 508), message)
}

func TestVendorVideoStatusSharesErrorPreviewBudget(t *testing.T) {
	ctx := WithScope(t.Context(), Scope{WorkspaceID: 2})
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
	progress := strings.Repeat("~", 900)
	svc := &AccountTestService{httpUpstream: &queuedHTTPUpstreamStub{responses: []*http.Response{
		newJSONResponse(http.StatusAccepted, `{"request_id":"vid_1"}`),
		newJSONResponse(http.StatusOK, `{"status":"failed","progress":"`+progress+`"}`),
	}}}
	account := &Account{Platform: PlatformGrok, Type: AccountTypeAPIKey, WorkspaceID: 2}
	err := svc.testGrokVideoGeneration(c, ctx, account, "test", "video", "test", AccountTestOptions{})
	require.ErrorContains(t, err, "Grok video failed")
	require.Contains(t, rec.Body.String(), "status=failed")
	require.LessOrEqual(t, strings.Count(rec.Body.String(), "~"), 512)
}

func TestVendorMediaPreviewIncludesMimeType(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(WithScope(t.Context(), Scope{WorkspaceID: 2}), http.MethodGet, "/", nil)
	svc := &AccountTestService{}
	svc.sendEvent(c, TestEvent{Type: "image", ImageURL: "https://image.test/i", MimeType: "image/" + strings.Repeat("x", 510)})
	svc.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	require.NotContains(t, rec.Body.String(), "mime_type")
	require.Contains(t, rec.Body.String(), "test_complete")
}

func TestAntigravityErrorBodyPreviewByViewer(t *testing.T) {
	for _, owner := range []bool{false, true} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		ctx := WithScope(t.Context(), Scope{WorkspaceID: 2, Unrestricted: owner})
		c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
		svc := newAntigravityOAuthTestService(&queuedHTTPUpstreamStub{responses: []*http.Response{
			newJSONResponse(http.StatusBadRequest, strings.Repeat("~", 70<<10)),
		}})
		account, err := svc.accountRepo.GetByID(t.Context(), 91)
		require.NoError(t, err)
		err = svc.testAntigravityAccountConnection(c, account, "", "")
		require.Error(t, err)
		n := strings.Count(rec.Body.String(), "~")
		if owner {
			require.Equal(t, 65536, n)
		} else {
			require.Positive(t, n)
			require.LessOrEqual(t, n, 512)
		}
	}
}

func TestVendorCodexUsageProbeUsesPublicTransport(t *testing.T) {
	for _, policy := range []netguard.Policy{netguard.PublicOnly, netguard.MetadataOnly} {
		client, err := httpclient.GetClient(httpclient.Options{NetworkPolicy: policy, Timeout: 15 * time.Second, ResponseHeaderTimeout: 10 * time.Second})
		require.NoError(t, err)
		previous := client.Transport
		t.Cleanup(func() { client.Transport = previous })
		client.Transport = scopedUsageRoundTripper(func(*http.Request) (*http.Response, error) {
			if policy == netguard.PublicOnly {
				return nil, netguard.ErrBlocked
			}
			return newJSONResponse(http.StatusOK, "{}"), nil
		})
	}
	account := &Account{WorkspaceID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "test"}}
	_, err := (&AccountUsageService{}).probeOpenAICodexSnapshot(t.Context(), account)
	require.ErrorIs(t, err, netguard.ErrBlocked)
}

func TestVendorBackgroundQuotaPropagatesAccountPolicy(t *testing.T) {
	account := &Account{ID: 19, WorkspaceID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "test", "chatgpt_account_id": "test"}}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	var policy netguard.Policy
	factory := func(string) (*req.Client, error) {
		return req.C().WrapRoundTripFunc(func(req.RoundTripper) req.RoundTripFunc {
			return func(r *req.Request) (*req.Response, error) {
				policy = UpstreamNetworkPolicy(r.Context())
				return nil, netguard.ErrBlocked
			}
		}), nil
	}
	svc := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, nil, nil), factory, nil)
	_, err := svc.QueryUsage(t.Context(), account.ID)
	require.Error(t, err)
	require.Equal(t, netguard.PublicOnly, policy)
}

func TestBatchImageClientUsesAccountNetworkPolicy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"name":"batches/test","state":"JOB_STATE_RUNNING"}`))
	}))
	t.Cleanup(server.Close)
	provider := NewGeminiAPIBatchImageProvider(NewGeminiBatchHTTPClient(server.URL, nil))
	account := &Account{WorkspaceID: 1, Platform: PlatformGemini, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "test"}}
	name := "batches/test"
	job := &BatchImageJob{ProviderJobName: &name}
	_, err := provider.Get(t.Context(), job, account)
	require.NoError(t, err)
	account.WorkspaceID = 2
	_, err = provider.Get(t.Context(), job, account)
	require.Error(t, err)
}

func TestImageDownloadRejectsMetadataProxy(t *testing.T) {
	proxyURL := &url.URL{Scheme: "http", Host: "100.100.100.200"}
	client := newImageDownloadHTTPClient(http.ProxyURL(proxyURL))
	router, ok := client.Transport.(*imageDownloadTransport)
	require.True(t, ok)
	transport, ok := router.proxied.(*http.Transport)
	require.True(t, ok)
	transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		t.Error("metadata proxy reached socket dial")
		return nil, netguard.ErrBlocked
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://192.0.2.1/image", nil)
	require.NoError(t, err)
	_, err = client.Do(request)
	require.ErrorIs(t, err, netguard.ErrBlocked)
}

func TestOpenAIUpstreamPropagatesLoadedWorkspace(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "https://relay.invalid/", nil)
	up := &httpUpstreamRecorder{resp: newJSONResponse(http.StatusOK, "{}")}
	s := &OpenAIGatewayService{httpUpstream: up}
	resp, err := s.doOpenAIUpstream(req, "", &Account{ID: 47, WorkspaceID: 1})
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	id, ok := netguard.WorkspaceIDFromContext(up.lastReq.Context(), 47)
	require.True(t, ok)
	require.EqualValues(t, 1, id)
}

func TestResponsesForwardPropagatesLoadedWorkspace(t *testing.T) {
	up := &httpUpstreamRecorder{resp: newJSONResponse(http.StatusOK, `{"id":"resp_test","model":"gpt-5.6-sol","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)}
	s := newOpenAIImageGenerationControlTestService(up)
	c, _ := newOpenAIImageGenerationControlTestContext(true, "codex_cli_rs/0.144.1")
	account := newOpenAIImageGenerationControlTestAccount()
	account.WorkspaceID = 1
	account.Extra = map[string]any{"openai_passthrough": true}
	_, err := s.Forward(t.Context(), c, account, []byte(`{"model":"gpt-5.6-sol","input":"hi","stream":false}`))
	require.NoError(t, err)
	id, ok := netguard.WorkspaceIDFromContext(up.lastReq.Context(), account.ID)
	require.True(t, ok)
	require.EqualValues(t, 1, id)
}

func TestLoadedAndUnknownWorkspaceNetworkPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		account Account
		want    netguard.Policy
	}{
		{"missing", Account{ID: 7}, netguard.PublicOnly},
		{"legacy owner", Account{ID: 7, LegacyWorkspaceKnown: true}, netguard.MetadataOnly},
		{"owner", Account{ID: 7, WorkspaceID: 1}, netguard.MetadataOnly},
		{"vendor", Account{ID: 7, WorkspaceID: 9}, netguard.PublicOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withAccountNetworkPolicy(t.Context(), &tc.account)
			_, confirmed := netguard.WorkspaceIDFromContext(ctx, tc.account.ID)
			require.Equal(t, tc.account.WorkspaceID > 0 || tc.account.LegacyWorkspaceKnown, confirmed)
			require.Equal(t, tc.want, accountNetworkPolicy(&tc.account))
			require.Equal(t, tc.want, UpstreamNetworkPolicy(ctx))
			require.Equal(t, tc.want, netguard.FromContext(ctx), "auxiliary clients must enforce ownership")
			require.Equal(t, tc.want == netguard.PublicOnly, tc.want.BlocksHost("100.64.10.20"))
			require.True(t, tc.want.BlocksHost("100.100.100.200"))
		})
	}
}
