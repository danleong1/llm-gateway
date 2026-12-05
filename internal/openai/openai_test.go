package openai

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestParseRequestToolShapes(t *testing.T) {
	r, err := ParseRequest([]byte(`{
		"model": "m",
		"parallel_tool_calls": false,
		"tools": [{"type": "function", "function": {"name": "get_weather", "description": "Weather now",
			"parameters": {"type": "object", "properties": {"city": {"type": "string"}}}}}],
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "Weather in "}, {"type": "text", "text": "Paris?"}]},
			{"role": "assistant", "content": null, "tool_calls": [
				{"id": "call_1", "type": "function", "function": {"name": "get_weather", "arguments": "{\"city\":\"Paris\"}"}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": "18C"}
		]}`))
	if err != nil {
		t.Fatal(err)
	}
	wantTools := []Tool{{Type: "function", Function: FunctionDefinition{
		Name: "get_weather", Description: "Weather now",
		Parameters: json.RawMessage(`{"type": "object", "properties": {"city": {"type": "string"}}}`),
	}}}
	if !reflect.DeepEqual(r.Tools, wantTools) {
		t.Errorf("tools = %+v", r.Tools)
	}
	if r.ParallelToolCalls == nil || *r.ParallelToolCalls {
		t.Errorf("parallel_tool_calls = %v", r.ParallelToolCalls)
	}
	if got := r.Messages[0].Text(); got != "Weather in Paris?" {
		t.Errorf("text parts = %q", got)
	}
	assistant := r.Messages[1]
	if assistant.Text() != "" {
		t.Errorf("null content should read as empty text, got %q", assistant.Text())
	}
	wantCalls := []ToolCall{{ID: "call_1", Type: "function", Function: FunctionCall{Name: "get_weather", Arguments: `{"city":"Paris"}`}}}
	if !reflect.DeepEqual(assistant.ToolCalls, wantCalls) {
		t.Errorf("tool_calls = %+v", assistant.ToolCalls)
	}
	if tool := r.Messages[2]; tool.ToolCallID != "call_1" || tool.Text() != "18C" {
		t.Errorf("tool message = %+v", tool)
	}
	if _, ok := r.Raw["tools"]; !ok {
		t.Error("tools must stay in Raw for pass-through adapters")
	}
}

// Tool definitions, assistant tool-call arguments and tool_call_id are all
// sent to the model, so they count towards the prompt like message text.
func TestEstimatePromptTokensCountsTools(t *testing.T) {
	schema := `{"type":"object","properties":{"q":{"type":"string","description":"` + strings.Repeat("x", 4000) + `"}}}`
	arguments := `{"q":"` + strings.Repeat("y", 400) + `"}`
	r, err := ParseRequest(fmt.Appendf(nil, `{
		"model": "m",
		"tools": [{"type": "function", "function": {"name": "lookup", "description": "Look it up", "parameters": %s}}],
		"messages": [
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": null, "tool_calls": [
				{"id": "call_1", "type": "function", "function": {"name": "lookup", "arguments": %q}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": "ok"}
		]}`, schema, arguments))
	if err != nil {
		t.Fatal(err)
	}
	want := 3 +
		4 + len("hi")/4 +
		4 + (len("call_1")+len("lookup")+len(arguments))/4 +
		4 + (len("call_1")+len("ok"))/4 +
		(len("lookup")+len("Look it up")+len(schema))/4
	if got := r.EstimatePromptTokens(); got != want {
		t.Errorf("estimate = %d, want %d", got, want)
	}
}

func TestDecodeToolChoice(t *testing.T) {
	cases := []struct {
		raw     string
		want    ToolChoice
		wantErr bool
	}{
		{raw: ``, want: ToolChoice{}},
		{raw: `null`, want: ToolChoice{}},
		{raw: `"none"`, want: ToolChoice{Mode: "none"}},
		{raw: `"auto"`, want: ToolChoice{Mode: "auto"}},
		{raw: `"required"`, want: ToolChoice{Mode: "required"}},
		{raw: `{"type":"function","function":{"name":"get_weather"}}`, want: ToolChoice{Mode: "function", FunctionName: "get_weather"}},
		{raw: `"any"`, wantErr: true},
		{raw: `{"type":"function","function":{}}`, wantErr: true},
		{raw: `{"type":"allowed_tools"}`, wantErr: true},
		{raw: `42`, wantErr: true},
	}
	for _, c := range cases {
		r := &Request{ChatRequest: ChatRequest{ToolChoice: json.RawMessage(c.raw)}}
		got, err := r.DecodeToolChoice()
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.raw, err, c.wantErr)
			continue
		}
		if got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.raw, got, c.want)
		}
	}
}

func TestMarshalAssistantMessage(t *testing.T) {
	text := "Checking."
	cases := []struct {
		name string
		msg  AssistantMessage
		want string
	}{
		{"text only", AssistantMessage{Role: "assistant", Content: &text}, `{"role":"assistant","content":"Checking."}`},
		{"tool calls only", AssistantMessage{Role: "assistant", ToolCalls: []ToolCall{
			{ID: "toolu_1", Type: "function", Function: FunctionCall{Name: "f", Arguments: `{}`}},
		}}, `{"role":"assistant","content":null,"tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"f","arguments":"{}"}}]}`},
	}
	for _, c := range cases {
		got, err := json.Marshal(c.msg)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

func TestMarshalToolCallDelta(t *testing.T) {
	cases := []struct {
		name  string
		delta Delta
		want  string
	}{
		{"first fragment", Delta{ToolCalls: []ToolCallDelta{{Index: 0, ID: "toolu_1", Type: "function", Function: FunctionCall{Name: "f"}}}},
			`{"tool_calls":[{"index":0,"id":"toolu_1","type":"function","function":{"name":"f","arguments":""}}]}`},
		{"later fragment", Delta{ToolCalls: []ToolCallDelta{{Index: 1, Function: FunctionCall{Arguments: `{"a":`}}}},
			`{"tool_calls":[{"index":1,"function":{"arguments":"{\"a\":"}}]}`},
		{"text", Delta{Content: "hi"}, `{"content":"hi"}`},
	}
	for _, c := range cases {
		got, err := json.Marshal(c.delta)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}
