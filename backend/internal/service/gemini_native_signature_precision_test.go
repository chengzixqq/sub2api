//go:build unit

package service

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/stretchr/testify/require"
)

func TestCleanGeminiNativeThoughtSignatures_ProtocolOnlyPreservesUserArgsAndLargeNumbers(t *testing.T) {
	// Request containing:
	// 1) Large integers (e.g. 9007199254740993 which is > 2^53 and rounds in float64)
	// 2) User functionCall args containing a thoughtSignature key (must NOT be replaced!)
	// 3) Protocol thoughtSignature on a part (must be replaced with dummy signature)
	// 4) Arbitrary metadata fields
	input := []byte(`{
		"contents": [
			{
				"role": "user",
				"parts": [
					{"text": "check large number", "number": 9007199254740993}
				]
			},
			{
				"role": "model",
				"parts": [
					{
						"text": "thinking",
						"thought": true,
						"thoughtSignature": "original_model_thought_sig"
					},
					{
						"functionCall": {
							"name": "submit_evidence",
							"args": {
								"thoughtSignature": "user_payload_signature_keep_me",
								"amount": 9007199254740993,
								"nested": {
									"thoughtSignature": "deep_user_arg_signature"
								}
							}
						},
						"thoughtSignature": "protocol_tool_call_signature"
					}
				]
			}
		],
		"metadata": {
			"requestId": 9007199254740993,
			"thoughtSignature": "metadata_signature_keep_me"
		}
	}`)

	cleaned := CleanGeminiNativeThoughtSignatures(input)

	// Verify large numbers are preserved exactly without float64 precision loss
	cleanedStr := string(cleaned)
	require.Contains(t, cleanedStr, "9007199254740993")
	require.NotContains(t, cleanedStr, "9007199254740992")

	// Verify protocol thoughtSignatures are replaced with DummyThoughtSignature
	require.NotContains(t, cleanedStr, "original_model_thought_sig")
	require.NotContains(t, cleanedStr, "protocol_tool_call_signature")
	require.Contains(t, cleanedStr, antigravity.DummyThoughtSignature)

	// Verify user functionCall args thoughtSignatures are strictly preserved
	require.Contains(t, cleanedStr, `"thoughtSignature":"user_payload_signature_keep_me"`)
	require.Contains(t, cleanedStr, `"thoughtSignature":"deep_user_arg_signature"`)

	// Verify metadata thoughtSignature is strictly preserved
	require.Contains(t, cleanedStr, `"thoughtSignature":"metadata_signature_keep_me"`)

	// Parse using json.Decoder with UseNumber() to verify structural correctness
	var parsed map[string]any
	dec := json.NewDecoder(bytes.NewReader(cleaned))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&parsed))
}

func TestGeminiRequestTransformsRejectTrailingJSON(t *testing.T) {
	const valid = `{"contents":[{"parts":[{"thoughtSignature":"original"}]}]}`
	for _, suffix := range []string{` trailing`, `{"extra":1}`} {
		t.Run(suffix, func(t *testing.T) {
			body := []byte(valid + suffix)
			require.Equal(t, body, CleanGeminiNativeThoughtSignatures(body))
			_, err := injectIdentityPatchToGeminiRequest(body)
			require.Error(t, err)
			_, err = cleanGeminiRequest(body)
			require.Error(t, err)
		})
	}
}
