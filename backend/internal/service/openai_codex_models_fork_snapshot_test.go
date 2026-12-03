package service

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

// Pin the complete encoded manifest, including field ordering and null values.
func TestCodexModelsManifestForkSnapshot(t *testing.T) {
	body, err := BuildCodexModelsManifest([]string{
		"gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6.1-terra",
		"openai/gpt-6.1-sol", "gpt-6-astra", "gpt-5.6-sol", "custom-model",
		"claude-opus-5-5", "kimi-k3.1", "deepseek-v4-pro", "grok-4",
	})
	require.NoError(t, err)
	require.Equal(t, "4e189d31c4e2413406fea27c0a506d3ad996c971c77698af7594e0892d75566e", fmt.Sprintf("%x", sha256.Sum256(body)))
}

// Compare the cached overlay against encoding/json's existing merge behavior.
func TestCodexMetadataOverlayMatchesJSON(t *testing.T) {
	for _, metadata := range [][]byte{
		openai.CodexGPT61SolMetadata, openai.CodexGPT61TerraMetadata,
		openai.CodexGPT62SolMetadata, openai.CodexGPT62AstraMetadata,
	} {
		cached, err := parseCodexDescriptorMetadata(metadata)
		require.NoError(t, err)
		require.NotContains(t, cached.messages, "mode")
		require.NotContains(t, cached.messages, "limit")
		for _, modelID := range []string{"gpt-6.1-sol", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.2-astra", "custom-model"} {
			base := newConfiguredCodexModelDescriptor(modelID)
			base.officialMetadata = nil
			base.officialFields = nil
			want := newConfiguredCodexModelDescriptor(modelID)
			want.officialMetadata = nil
			want.officialFields = nil
			require.NoError(t, json.Unmarshal(metadata, &want))
			cached.apply(&base)
			require.Equal(t, want, base)
		}
	}
}

func TestCodexMetadataOverlayRejectsMalformedJSON(t *testing.T) {
	_, err := parseCodexDescriptorMetadata([]byte(`{"slug":`))
	require.Error(t, err)
}
