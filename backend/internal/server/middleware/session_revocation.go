package middleware

import (
	"errors"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func abortRevocationError(c *gin.Context, err error) {
	if errors.Is(err, service.ErrTokenRevoked) {
		AbortWithError(c, http.StatusUnauthorized, "TOKEN_REVOKED", "Token has been revoked")
		return
	}
	AbortWithError(c, http.StatusServiceUnavailable, "SESSION_REVOCATION_UNAVAILABLE", "Session revocation status is temporarily unavailable")
}
