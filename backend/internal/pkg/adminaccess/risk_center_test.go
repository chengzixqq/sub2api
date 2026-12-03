package adminaccess

import "testing"

func TestRiskCenterGrants(t *testing.T) {
	for _, tc := range []struct{ method, path, perm string }{
		{"GET", "/config", "risk.read"}, {"GET", "/overview", "risk.read"}, {"GET", "/events", "risk.read"},
		{"GET", "/penalties", "risk.read"}, {"GET", "/users/:id/profile", "risk.read"},
		{"PUT", "/config", "risk.write"}, {"POST", "/penalties/:id/lift", "risk.write"}, {"POST", "/users/:id/reset-strikes", "risk.write"},
	} {
		for _, p := range []string{"risk.read", "risk.write", "users.read"} {
			got := RouteAllowed(Policy{GlobalPermissions: []string{p}}, tc.method, "/api/v1/admin/risk-center"+tc.path)
			if got != (p == tc.perm) {
				t.Errorf("%s %s with %s: %t", tc.method, tc.path, p, got)
			}
		}
	}
}
