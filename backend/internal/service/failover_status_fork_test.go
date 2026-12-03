package service

import "testing"

func TestFailoverStatusConsistency(t *testing.T) {
	checks := map[string]func(int) bool{
		"gateway":     (&GatewayService{}).shouldFailoverUpstreamError,
		"gemini":      (&GeminiMessagesCompatService{}).shouldFailoverGeminiUpstreamError,
		"antigravity": (&AntigravityGatewayService{}).shouldFailoverUpstreamError,
	}
	for _, tc := range []struct {
		status int
		want   bool
	}{
		{400, false}, {401, true}, {403, true}, {404, false},
		{429, true}, {499, false}, {500, true}, {529, true}, {599, true},
	} {
		for name, check := range checks {
			if got := check(tc.status); got != tc.want {
				t.Errorf("%s status %d: got %t, want %t", name, tc.status, got, tc.want)
			}
		}
	}
}
