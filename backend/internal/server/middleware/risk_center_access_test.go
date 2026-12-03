package middleware

import "testing"

func TestRiskCenterVendorDenied(t *testing.T) {
	scope := VendorScope{WorkspaceID: 7, Perms: allPermsOn()}
	for _, r := range []struct{ method, path string }{
		{"GET", "/config"}, {"PUT", "/config"}, {"GET", "/overview"}, {"GET", "/penalties"},
		{"POST", "/penalties/:id/lift"}, {"GET", "/events"}, {"GET", "/users/:id/profile"}, {"POST", "/users/:id/reset-strikes"},
	} {
		if vendorRouteAllowed(newFullPathContext(r.method, "/api/v1/admin/risk-center"+r.path), scope) {
			t.Errorf("vendor allowed: %s %s", r.method, r.path)
		}
	}
}
