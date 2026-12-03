package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"reflect"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

// codexDescriptorMetadata keeps the decoded overlay and the official fields
// that the local descriptor does not yet model.
type codexDescriptorMetadata struct {
	fields   map[string]json.RawMessage
	messages map[string]json.RawMessage
	updates  []codexDescriptorField
}

type codexDescriptorField struct {
	index []int
	value reflect.Value
}

func parseCodexDescriptorMetadata(data []byte) (*codexDescriptorMetadata, error) {
	parsed, err := openai.ParseCodexMetadata(data)
	if err != nil {
		return nil, err
	}
	return prepareCodexDescriptorMetadata(parsed)
}

func prepareCodexDescriptorMetadata(parsed *openai.CodexMetadata) (*codexDescriptorMetadata, error) {
	metadata := &codexDescriptorMetadata{fields: parsed.Fields, messages: parsed.Messages}
	var err error
	metadata.updates, err = codexDescriptorUpdates(reflect.TypeOf(configuredCodexModelDescriptor{}), metadata.fields, nil, metadata.messages)
	if err != nil {
		return nil, err
	}
	return metadata, nil
}

// Build the field updates once so a descriptor can retain defaults for fields
// absent from the official snapshot, as json.Unmarshal into it would.
func codexDescriptorUpdates(descriptorType reflect.Type, fields map[string]json.RawMessage, prefix []int, messages map[string]json.RawMessage) ([]codexDescriptorField, error) {
	var updates []codexDescriptorField
	for i := 0; i < descriptorType.NumField(); i++ {
		field := descriptorType.Field(i)
		if !field.IsExported() {
			continue
		}
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		raw, exists := fields[name]
		if !exists {
			continue
		}
		index := append(append([]int(nil), prefix...), i)
		if field.Type.Kind() == reflect.Struct {
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				continue
			}
			var nested map[string]json.RawMessage
			if name == "model_messages" {
				nested = messages
			} else {
				if err := json.Unmarshal(raw, &nested); err != nil {
					return nil, fmt.Errorf("decode Codex metadata field %s: %w", name, err)
				}
			}
			children, err := codexDescriptorUpdates(field.Type, nested, index, nil)
			if err != nil {
				return nil, err
			}
			updates = append(updates, children...)
			continue
		}
		// Unmarshalling null into a non-pointer scalar leaves its value intact.
		kind := field.Type.Kind()
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && kind != reflect.Pointer && kind != reflect.Interface && kind != reflect.Slice && kind != reflect.Map {
			continue
		}
		value := reflect.New(field.Type)
		if err := json.Unmarshal(raw, value.Interface()); err != nil {
			return nil, fmt.Errorf("decode Codex metadata field %s: %w", name, err)
		}
		updates = append(updates, codexDescriptorField{index: index, value: value.Elem()})
	}
	return updates, nil
}

// Each caller receives independent slices, maps and pointers, matching a fresh
// JSON decode and allowing downstream capability adjustments to mutate them.
func cloneCodexMetadataValue(value reflect.Value) reflect.Value {
	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		copy := reflect.New(value.Type()).Elem()
		copy.Set(cloneCodexMetadataValue(value.Elem()))
		return copy
	case reflect.Pointer:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		copy := reflect.New(value.Type().Elem())
		copy.Elem().Set(cloneCodexMetadataValue(value.Elem()))
		return copy
	case reflect.Slice:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		copy := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		for i := 0; i < value.Len(); i++ {
			copy.Index(i).Set(cloneCodexMetadataValue(value.Index(i)))
		}
		return copy
	case reflect.Map:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		copy := reflect.MakeMapWithSize(value.Type(), value.Len())
		iter := value.MapRange()
		for iter.Next() {
			copy.SetMapIndex(iter.Key(), cloneCodexMetadataValue(iter.Value()))
		}
		return copy
	case reflect.Struct:
		copy := reflect.New(value.Type()).Elem()
		for i := 0; i < value.NumField(); i++ {
			copy.Field(i).Set(cloneCodexMetadataValue(value.Field(i)))
		}
		return copy
	default:
		return value
	}
}

func (metadata *codexDescriptorMetadata) apply(descriptor *configuredCodexModelDescriptor) {
	target := reflect.ValueOf(descriptor).Elem()
	for _, update := range metadata.updates {
		target.FieldByIndex(update.index).Set(cloneCodexMetadataValue(update.value))
	}
}

func mustPrepareCodexDescriptorMetadata(name string, parsed *openai.CodexMetadata) *codexDescriptorMetadata {
	metadata, err := prepareCodexDescriptorMetadata(parsed)
	if err != nil {
		log.Fatalf("invalid embedded Codex metadata %s: %v", name, err)
	}
	return metadata
}

var (
	codexGPT61SolMetadata   = mustPrepareCodexDescriptorMetadata("gpt-6.1-sol", openai.CodexGPT61SolParsed)
	codexGPT61TerraMetadata = mustPrepareCodexDescriptorMetadata("gpt-6.1-terra", openai.CodexGPT61TerraParsed)
	codexGPT62SolMetadata   = mustPrepareCodexDescriptorMetadata("gpt-6.2-sol", openai.CodexGPT62SolParsed)
	codexGPT62AstraMetadata = mustPrepareCodexDescriptorMetadata("gpt-6.2-astra", openai.CodexGPT62AstraParsed)
)
