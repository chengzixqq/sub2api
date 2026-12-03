//go:build unit

package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestRiskNoteSanitizesBeforeValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{name: "removes NUL and trims", body: `{"note":"\u0000  审\u0000核  \u0000"}`, want: "审核"},
		{name: "rejects empty after cleaning", body: `{"note":" \u0000\t "}`},
		{name: "accepts 500 cleaned characters", body: `{"note":"\u0000` + strings.Repeat("界", 500) + `"}`, want: strings.Repeat("界", 500)},
		{name: "rejects 501 cleaned characters", body: `{"note":"\u0000` + strings.Repeat("界", 501) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			note, ok := riskNote(c)
			require.Equal(t, tc.want, note)
			require.Equal(t, tc.want != "", ok)
			if !ok {
				require.Equal(t, http.StatusBadRequest, w.Code)
			}
		})
	}
}
