package service

import (
	"context"
	"io"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/netguard"
	"github.com/gin-gonic/gin"
)

// Scheduled probes have no viewer scope. Limit their persisted previews
// according to account ownership. Interactive probes use the viewer scope.
func limitedAccountTestPreview(ctx context.Context) bool {
	if scope, ok := ScopeFromContext(ctx); ok {
		return scope.IsVendor()
	}
	return netguard.FromContext(ctx) == netguard.PublicOnly
}

const (
	accountTestBodyLimit        = 64 << 10
	accountTestImageBodyLimit   = 64 << 20
	accountTestVideoBodyLimit   = 64 << 20
	accountTestTTSBodyLimit     = 4 << 20
	accountTestCompactBodyLimit = 2 << 20
	vendorPreviewLimit          = 512
	previewBytesKey             = "account_test_preview_bytes"
)

func readAccountTestBody(r io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, accountTestBodyLimit))
}

func readAccountTestImageBody(r io.Reader) ([]byte, error) {
	return readUpstreamResponseBodyLimited(r, accountTestImageBodyLimit)
}

func readAccountTestVideoBody(r io.Reader) ([]byte, error) {
	return readUpstreamResponseBodyLimited(r, accountTestVideoBodyLimit)
}

func readAccountTestTTSBody(r io.Reader) ([]byte, error) {
	return readUpstreamResponseBodyLimited(r, accountTestTTSBodyLimit)
}

func readAccountTestCompactBody(r io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, accountTestCompactBodyLimit))
}

func remainingAccountTestPreview(c *gin.Context) int {
	return max(0, vendorPreviewLimit-c.GetInt(previewBytesKey))
}

func accountTestEcho(c *gin.Context, body []byte) string {
	if c.Request != nil && limitedAccountTestPreview(c.Request.Context()) {
		return strings.ToValidUTF8(string(body[:min(len(body), remainingAccountTestPreview(c))]), "")
	}
	return string(body)
}

// Content events may arrive in many chunks. Apply a single preview budget to
// the response. Partial media URLs cannot be played, so omit oversized media.
func limitAccountTestEvent(c *gin.Context, event *TestEvent) bool {
	if event.localNote || c.Request == nil || !limitedAccountTestPreview(c.Request.Context()) {
		return true
	}
	left := remainingAccountTestPreview(c)
	var value *string
	switch event.Type {
	case "status":
		if !event.upstreamStatus {
			return true
		}
		fallthrough
	case "content":
		if left == 0 {
			return false
		}
		event.Text = strings.ToValidUTF8(event.Text[:min(len(event.Text), left)], "")
		value = &event.Text
	case "image":
		value = &event.ImageURL
	case "audio":
		value = &event.AudioURL
	case "video":
		value = &event.VideoURL
	default:
		return true
	}
	size := len(*value) + len(event.MimeType)
	if size > left {
		return false
	}
	c.Set(previewBytesKey, vendorPreviewLimit-left+size)
	return true
}
