package server

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"workbuddy2api/internal/upstream"
)

func TestAnthropicRequestSystemMessagesPreserveTranscript(t *testing.T) {
	raw := `{
		"model":"glm-5.2","max_tokens":100,
		"metadata":{"user_id":"fixture"},
		"messages":[
			{"role":"system","content":"initial"},
			{"role":"user","content":"hello"},
			{"role":"assistant","content":[{"type":"tool_use","id":"call-a","name":"lookup","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-a","content":"answer"}]},
			{"role":"system","content":[{"type":"text","text":"first"},{"type":"text","text":"second"}]},
			{"role":"user","content":"continue"}
		]
	}`
	b, _, _, err := anthropicToChat([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
		}
		Metadata map[string]any
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	var roles []string
	for _, msg := range doc.Messages {
		roles = append(roles, msg.Role)
	}
	if !reflect.DeepEqual(roles, []string{"system", "user", "assistant", "tool", "system", "user"}) {
		t.Fatalf("message roles: %v", roles)
	}
	if string(doc.Messages[0].Content) != `"initial"` || doc.Messages[3].ToolCallID != "call-a" {
		t.Fatalf("system content or tool association lost: %s", b)
	}
	var parts []struct{ Text string }
	if err := json.Unmarshal(doc.Messages[4].Content, &parts); err != nil || len(parts) != 2 || parts[0].Text != "first" || parts[1].Text != "second" {
		t.Fatalf("unexpected system parts: %s", doc.Messages[4].Content)
	}
	if doc.Metadata["user_id"] != "fixture" {
		t.Fatal("metadata lost")
	}
}

func TestAnthropicRequestRejectsInvalidSystemPlacementAndBlocks(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`"system":[{"type":"image","source":{"type":"url","url":"https://example.invalid/i"}}],"messages":[{"role":"user","content":"hi"}]`, "system"},
		{`"messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"tool_use","id":"a","name":"f","input":{}}]}]`, "unsupported content block"},
		{`"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"f","input":{}},{"type":"tool_use","id":"b","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"one"}]},{"role":"system","content":"mid-tool"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"b","content":"two"}]}]`, "interrupts a tool call"},
	} {
		_, _, _, err := anthropicToChat([]byte(`{"model":"m","max_tokens":100,` + tc.body + "}"))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("error=%v, want %q", err, tc.want)
		}
	}
}

func TestAnthropicRequestThinkingDisabledStaysOff(t *testing.T) {
	for _, tc := range []struct {
		model     string
		workBuddy bool
	}{{" DeepSeek-v4-flash ", true}, {"glm-5.2", false}, {"raccoon/deepseek-v4-flash", false}, {"codearts/deepseek-v4-flash", false}} {
		t.Run(tc.model, func(t *testing.T) {
			raw := `{"model":"` + tc.model + `","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}`
			if tc.workBuddy {
				raw += `,"output_config":{"effort":"high"}`
			}
			b, _, _, err := anthropicToChat([]byte(raw + "}"))
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := json.Unmarshal(b, &doc); err != nil {
				t.Fatal(err)
			}
			if !tc.workBuddy {
				if _, present := doc["thinking"]; present {
					t.Fatalf("WorkBuddy thinking option leaked: %s", b)
				}
				return
			}
			client := upstream.New()
			client.ReasoningSummaryAuto = true
			wire, err := client.PrepareChatBody(doc)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(wire), `"thinking":{"type":"disabled"}`) ||
				strings.Contains(string(wire), `"reasoning_effort"`) ||
				strings.Contains(string(wire), `"reasoning_summary"`) {
				t.Fatalf("outbound request enabled thinking: %s", wire)
			}
		})
	}
}

func TestAnthropicRequestRejectsMalformedToolFields(t *testing.T) {
	for _, tc := range []struct{ fields, want string }{
		{`"tools":null`, "tools"},
		{`"tools":{}`, "tools"},
		{`"tools":[null]`, "tools[0]"},
		{`"tools":[{"name":"f","type":123,"input_schema":{}}]`, "tools[0].type"},
		{`"tools":[{"name":"f","strict":"true","input_schema":{}}]`, "tools[0].strict"},
		{`"tools":[{"name":"f","strict":null,"input_schema":{}}]`, "tools[0].strict"},
		{`"tools":[{"name":"f","description":{},"input_schema":{}}]`, "tools[0].description"},
		{`"tool_choice":null`, "tool_choice"},
		{`"tool_choice":"none"`, "tool_choice"},
		{`"tool_choice":{"type":[]}`, "tool_choice.type"},
		{`"tool_choice":{"type":"none","disable_parallel_tool_use":1}`, "tool_choice.disable_parallel_tool_use"},
		{`"tool_choice":{"type":"auto","name":"f"}`, "tool_choice.name"},
		{`"tool_choice":{"type":"tool","name":"missing"}`, "tool_choice.name"},
	} {
		body := `{"model":"m","max_tokens":100,"messages":[{"role":"user","content":"hi"}],` + tc.fields + "}"
		_, _, _, err := anthropicToChat([]byte(body))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error=%v, want %q", tc.fields, err, tc.want)
		}
	}
}

func TestAnthropicRequestNamedToolAndStrictCompatibility(t *testing.T) {
	raw := `{"model":"m","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"custom","name":"f","strict":true,"input_schema":{"type":"object","additionalProperties":false}}],"tool_choice":{"type":"tool","name":"f","disable_parallel_tool_use":true}}`
	b, _, _, err := anthropicToChatWithPolicy([]byte(raw), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"tool_choice":{"function":{"name":"f"},"type":"function"}`, `"parallel_tool_calls":false`, `"additionalProperties":false`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s in %s", want, b)
		}
	}
	if strings.Contains(string(b), `"strict"`) {
		t.Fatalf("strict tool was not downgraded: %s", b)
	}
	if _, _, _, err := anthropicToChatWithPolicy([]byte(raw), false); err == nil || !strings.Contains(err.Error(), "anthropic_strict_downgrade") {
		t.Fatalf("strict policy not applied: %v", err)
	}
}
