package openai

import (
	"encoding/json"
	"fmt"
	"log"
)

// CodexMetadata contains the official descriptor and its nested model messages.
// Callers must treat the maps and their values as read-only.
type CodexMetadata struct {
	Fields       map[string]json.RawMessage
	Messages     map[string]json.RawMessage
	Instructions string
}

func ParseCodexMetadata(data []byte) (*CodexMetadata, error) {
	metadata := &CodexMetadata{}
	if err := json.Unmarshal(data, &metadata.Fields); err != nil {
		return nil, fmt.Errorf("decode descriptor: %w", err)
	}
	if metadata.Fields == nil {
		return nil, fmt.Errorf("decode descriptor: expected an object")
	}
	if raw := metadata.Fields["model_messages"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &metadata.Messages); err != nil {
			return nil, fmt.Errorf("decode model messages: %w", err)
		}
	}
	if raw := metadata.Messages["instructions_template"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &metadata.Instructions); err != nil {
			return nil, fmt.Errorf("decode instructions template: %w", err)
		}
	}
	return metadata, nil
}

func mustParseCodexMetadata(name string, data []byte) *CodexMetadata {
	metadata, err := ParseCodexMetadata(data)
	if err != nil {
		log.Fatalf("invalid embedded Codex metadata %s: %v", name, err)
	}
	return metadata
}

var (
	CodexGPT62SolParsed   = mustParseCodexMetadata("gpt-6.2-sol", CodexGPT62SolMetadata)
	CodexGPT62AstraParsed = mustParseCodexMetadata("gpt-6.2-astra", CodexGPT62AstraMetadata)
	CodexGPT61SolParsed   = mustParseCodexMetadata("gpt-6.1-sol", CodexGPT61SolMetadata)
	CodexGPT61TerraParsed = mustParseCodexMetadata("gpt-6.1-terra", CodexGPT61TerraMetadata)
)
