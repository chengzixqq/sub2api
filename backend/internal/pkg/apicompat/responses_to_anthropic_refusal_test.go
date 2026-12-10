package apicompat

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResponsesToAnthropic_PreservesRefusalText(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		texts   []string
	}{
		{
			name:    "refusal only",
			content: `[{"type":"refusal","refusal":"I cannot help."}]`,
			texts:   []string{"I cannot help."},
		},
		{
			name:    "mixed content keeps order",
			content: `[{"type":"output_text","text":"Explanation. "},{"type":"refusal","refusal":"I cannot help."},{"type":"output_text","text":" Try a safe topic."}]`,
			texts:   []string{"Explanation. ", "I cannot help.", " Try a safe topic."},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var response ResponsesResponse
			require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_refusal","status":"completed","output":[{"type":"message","content":`+tc.content+`}]}`), &response))

			converted := ResponsesToAnthropic(&response, "client-model")
			require.Len(t, converted.Content, len(tc.texts))
			for i, text := range tc.texts {
				require.Equal(t, "text", converted.Content[i].Type)
				require.Equal(t, text, converted.Content[i].Text)
			}
			require.NotNil(t, converted.StopReason)
			require.Equal(t, "end_turn", *converted.StopReason)
		})
	}
}

func TestResponsesEventToAnthropicEvents_PreservesRefusalText(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []string
		text   string
	}{
		{
			name: "delta and done tails are emitted once",
			events: []string{
				`{"type":"response.refusal.delta","delta":"I cannot "}`,
				`{"type":"response.refusal.done","refusal":"I cannot help."}`,
				`{"type":"response.content_part.done","part":{"type":"refusal","refusal":"I cannot help."}}`,
				`{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"refusal","refusal":"I cannot help."}]}}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "I cannot help.",
		},
		{
			name:   "refusal done only",
			events: []string{`{"type":"response.refusal.done","refusal":"I cannot help."}`},
			text:   "I cannot help.",
		},
		{
			name:   "refusal content part done only",
			events: []string{`{"type":"response.content_part.done","part":{"type":"refusal","refusal":"I cannot help."}}`},
			text:   "I cannot help.",
		},
		{
			name:   "refusal message item done only",
			events: []string{`{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"refusal","refusal":"I cannot help."}]}}`},
			text:   "I cannot help.",
		},
		{
			name: "mixed message item done keeps content order",
			events: []string{
				`{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"Explanation. "},{"type":"refusal","refusal":"I cannot help."}]}}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Explanation. "},{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "Explanation. I cannot help.",
		},
		{
			name: "terminal refusal tail follows stable item identity",
			events: []string{
				`{"type":"response.refusal.delta","output_index":1,"item_id":"msg_1","delta":"I cannot "}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_1","content":[{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "I cannot help.",
		},
		{
			name: "message item identifies previously unnamed refusal",
			events: []string{
				`{"type":"response.refusal.delta","delta":"I cannot "}`,
				`{"type":"response.output_item.done","item":{"type":"message","id":"msg_1","content":[{"type":"refusal","refusal":"I cannot help."}]}}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_1","content":[{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "I cannot help.",
		},
		{
			name: "done frame inherits delta item identity",
			events: []string{
				`{"type":"response.refusal.delta","item_id":"msg_1","delta":"I cannot "}`,
				`{"type":"response.refusal.done","refusal":"I cannot help."}`,
			},
			text: "I cannot help.",
		},
		{
			name: "terminal refusal tail uses matching unnamed indices",
			events: []string{
				`{"type":"response.refusal.delta","delta":"I cannot "}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "I cannot help.",
		},
		{
			name: "terminal message identifies refusal at matching indices",
			events: []string{
				`{"type":"response.refusal.delta","delta":"I cannot "}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_1","content":[{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "I cannot help.",
		},
		{
			name: "terminal identity matches unnamed nonzero output index",
			events: []string{
				`{"type":"response.refusal.delta","output_index":1,"delta":"I cannot "}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning"},{"type":"message","id":"msg_1","content":[{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "I cannot help.",
		},
		{
			name: "refusal frames inherit announced message identity",
			events: []string{
				`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1"}}`,
				`{"type":"response.refusal.delta","output_index":1,"delta":"I cannot "}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_1","content":[{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "I cannot help.",
		},
		{
			name: "terminal refusal tail matches a unique unnamed prefix after index shift",
			events: []string{
				`{"type":"response.refusal.delta","output_index":1,"delta":"I cannot "}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_1","content":[{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "I cannot help.",
		},
		{
			name: "terminal unnamed refusal tail matches a unique shifted prefix",
			events: []string{
				`{"type":"response.refusal.delta","output_index":1,"delta":"I cannot "}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "I cannot help.",
		},
		{
			name: "shifted prefix with two possible terminal refusals stays unreconciled",
			events: []string{
				`{"type":"response.refusal.delta","output_index":2,"delta":"I cannot "}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_1","content":[{"type":"refusal","refusal":"I cannot help."}]},{"type":"message","id":"msg_2","content":[{"type":"refusal","refusal":"I cannot comply."}]}]}}`,
			},
			text: "I cannot ",
		},
		{
			name: "shifted prefix with two possible streamed refusals stays unreconciled",
			events: []string{
				`{"type":"response.refusal.delta","output_index":1,"delta":"I cannot "}`,
				`{"type":"response.refusal.delta","output_index":2,"delta":"I cannot help"}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_1","content":[{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "I cannot I cannot help",
		},
		{
			name: "terminal identity alone cannot repeat unnamed refusal",
			events: []string{
				`{"type":"response.refusal.delta","output_index":1,"delta":"I cannot help."}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_1","content":[{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "I cannot help.",
		},
		{
			name: "distinct identified refusal parts are recovered",
			events: []string{
				`{"type":"response.refusal.done","item_id":"msg_1","refusal":"I cannot help."}`,
				`{"type":"response.refusal.done","item_id":"msg_1","content_index":1,"refusal":" Please choose a safe topic."}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_1","content":[{"type":"refusal","refusal":"I cannot help."},{"type":"refusal","refusal":" Please choose a safe topic."}]}]}}`,
			},
			text: "I cannot help. Please choose a safe topic.",
		},
		{
			name: "mixed streamed text and refusal",
			events: []string{
				`{"type":"response.output_text.delta","delta":"Explanation. "}`,
				`{"type":"response.output_text.done","text":"Explanation. "}`,
				`{"type":"response.refusal.delta","content_index":1,"delta":"I cannot "}`,
				`{"type":"response.refusal.delta","content_index":1,"delta":"help."}`,
				`{"type":"response.refusal.done","content_index":1,"refusal":"I cannot help."}`,
			},
			text: "Explanation. I cannot help.",
		},
		{
			name: "text does not suppress refusal done recovery",
			events: []string{
				`{"type":"response.output_text.delta","delta":"Explanation. "}`,
				`{"type":"response.refusal.done","content_index":1,"refusal":"I cannot help."}`,
			},
			text: "Explanation. I cannot help.",
		},
		{
			name: "text does not suppress terminal refusal recovery",
			events: []string{
				`{"type":"response.output_text.delta","delta":"Explanation. "}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Explanation. "},{"type":"refusal","refusal":"I cannot help."}]}]}}`,
			},
			text: "Explanation. I cannot help.",
		},
		{
			name: "late refusal frames keep message stopped",
			events: []string{
				`{"type":"response.refusal.delta","delta":"I cannot help."}`,
				`{"type":"response.completed","response":{"status":"completed"}}`,
				`{"type":"response.refusal.delta","delta":"late delta"}`,
				`{"type":"response.refusal.done","refusal":"late done"}`,
			},
			text: "I cannot help.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := NewResponsesEventToAnthropicState()
			events := ResponsesEventToAnthropicEvents(responsesCreated(), state)
			for _, raw := range tc.events {
				event := decodeResponsesEvent(t, raw)
				events = append(events, ResponsesEventToAnthropicEvents(&event, state)...)
			}
			events = append(events, FinalizeResponsesAnthropicStream(state)...)

			require.Equal(t, tc.text, collectAnthropicText(events))
			requireAnthropicBlockLifecycle(t, events)
			require.Equal(t, "message_stop", events[len(events)-1].Type)
			for _, event := range events {
				_, err := ResponsesAnthropicEventToSSE(event)
				require.NoError(t, err)
			}
		})
	}
}

func TestResponsesEventToAnthropicEvents_RecoversRefusalOnEveryTerminalFrame(t *testing.T) {
	for _, terminal := range []string{"response.completed", "response.done", "response.incomplete", "response.failed"} {
		t.Run(terminal, func(t *testing.T) {
			event := decodeResponsesEvent(t, fmt.Sprintf(`{"type":%q,"response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Explanation. "},{"type":"refusal","refusal":"I cannot help."}]}]}}`, terminal))
			events := feedResponsesEvents(responsesCreated(), &event)

			require.Equal(t, "Explanation. I cannot help.", collectAnthropicText(events))
			requireAnthropicBlockLifecycle(t, events)
			require.Equal(t, "message_stop", events[len(events)-1].Type)
		})
	}
}
