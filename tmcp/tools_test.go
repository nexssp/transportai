package tmcp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nexssp/kernel/action"
	"github.com/nexssp/kernel/xerr"

	"github.com/nexssp/transportai/tmcp"
)

func TestToolsList_Empty(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t, "empty")
	client := newTestClient(t, srv)

	resp := client.Call("tools/list", nil, 1)

	var result struct {
		Tools []any `json:"tools"`
	}

	resp.BindResult(t, &result)

	if result.Tools == nil {
		t.Fatal("expected tools array to be non-nil")
	}
	if len(result.Tools) != 0 {
		t.Fatalf("expected 0 tools, got %d", len(result.Tools))
	}
}

func TestToolsList_WithAction(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t, "tools", addAction())
	client := newTestClient(t, srv)

	resp := client.Call("tools/list", nil, 1)

	var result struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"tools"`
	}

	resp.BindResult(t, &result)

	if len(result.Tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(result.Tools))
	}
	if result.Tools[0].Name != "math.add" {
		t.Fatalf("unexpected tool name: %s", result.Tools[0].Name)
	}
	if result.Tools[0].Description != "Adds two integers" {
		t.Fatalf("unexpected description: %s", result.Tools[0].Description)
	}
}

type testJSONSchemaBinding struct {
	schema map[string]any
}

func (testJSONSchemaBinding) String() string { return "test:json-schema" }

func (binding testJSONSchemaBinding) JSONSchema() map[string]any {
	return binding.schema
}

func TestToolsList_UsesStructuralJSONSchemaBinding(t *testing.T) {
	t.Parallel()

	inputSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"token": map[string]any{"type": "string", "format": "password", "writeOnly": true},
		},
	}
	act := action.New("pipeline.submit", func(_ context.Context, input map[string]any) (map[string]any, error) {
		return input, nil
	}).Route(
		tmcp.Tool("flow.submit"),
		testJSONSchemaBinding{schema: inputSchema},
	).Build()
	srv := newTestServer(t, "structural-schema", act)
	client := newTestClient(t, srv)

	resp := client.Call("tools/list", nil, 1)
	var result struct {
		Tools []struct {
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	resp.BindResult(t, &result)
	if len(result.Tools) != 1 {
		t.Fatalf("listed tools = %d, want one", len(result.Tools))
	}
	if result.Tools[0].InputSchema["type"] != "object" {
		t.Fatalf("inputSchema = %#v, want object root", result.Tools[0].InputSchema)
	}
	properties, ok := result.Tools[0].InputSchema["properties"].(map[string]any)
	if !ok || properties["token"] == nil {
		t.Fatalf("inputSchema properties = %#v, want token", result.Tools[0].InputSchema["properties"])
	}
}

func TestToolsList_ExplicitBindingSchemaPrecedesProvider(t *testing.T) {
	t.Parallel()

	explicit := map[string]any{"type": "object", "properties": map[string]any{"explicit": map[string]any{"type": "boolean"}}}
	arraySchema := map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	act := action.New("pipeline.submit", func(_ context.Context, input map[string]any) (map[string]any, error) {
		return input, nil
	}).Route(
		tmcp.Tool("flow.submit").WithInputSchema(explicit),
		testJSONSchemaBinding{schema: arraySchema},
	).Build()
	srv := newTestServer(t, "explicit-schema", act)
	client := newTestClient(t, srv)

	resp := client.Call("tools/list", nil, 1)
	var result struct {
		Tools []struct {
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	resp.BindResult(t, &result)
	if len(result.Tools) != 1 {
		t.Fatalf("listed tools = %d, want one", len(result.Tools))
	}
	properties, ok := result.Tools[0].InputSchema["properties"].(map[string]any)
	if !ok || properties["explicit"] == nil {
		t.Fatalf("explicit InputSchema was not used: %#v", result.Tools[0].InputSchema)
	}
}

func TestToolsList_RejectsUnsupportedRootInExplicitBindingSchema(t *testing.T) {
	t.Parallel()

	explicit := map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	providerSchema := map[string]any{"type": "object", "properties": map[string]any{}}
	act := action.New("pipeline.items", func(_ context.Context, input any) (any, error) {
		return input, nil
	}).Route(
		tmcp.Tool("flow.items").WithInputSchema(explicit),
		testJSONSchemaBinding{schema: providerSchema},
	).Build()
	srv := newTestServer(t, "explicit-array-root-schema", act)
	client := newTestClient(t, srv)

	resp := client.Call("tools/list", nil, 1)
	if resp.Error == nil {
		t.Fatal("tools/list error = nil, want unsupported explicit-schema error")
	}
	if resp.Error.Code != tmcp.CodeInternalError {
		t.Fatalf("tools/list error code = %d, want %d", resp.Error.Code, tmcp.CodeInternalError)
	}
	if resp.Error.Message != "MCP tool inputSchema must have an object root" {
		t.Fatalf("tools/list error = %q, want object-root validation error", resp.Error.Message)
	}
}

func TestToolsList_SkipsUnsupportedRootWithoutHidingOtherTools(t *testing.T) {
	t.Parallel()

	arrayAction := action.New("pipeline.items", func(_ context.Context, input any) (any, error) {
		return input, nil
	}).Route(
		tmcp.Tool("flow.items"),
		testJSONSchemaBinding{schema: map[string]any{"type": "array", "items": map[string]any{"type": "string"}}},
	).Build()
	validAction := action.New("pipeline.submit", func(_ context.Context, input map[string]any) (map[string]any, error) {
		return input, nil
	}).Route(
		tmcp.Tool("flow.submit"),
		testJSONSchemaBinding{schema: map[string]any{"type": "object", "properties": map[string]any{}}},
	).Build()
	srv := newTestServer(t, "array-root-schema", arrayAction, validAction)
	client := newTestClient(t, srv)

	resp := client.Call("tools/list", nil, 1)
	if resp.Error != nil {
		t.Fatalf("tools/list error = %+v, want valid tools to remain discoverable", resp.Error)
	}
	var result struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	resp.BindResult(t, &result)
	if len(result.Tools) != 1 || result.Tools[0].Name != "flow.submit" {
		t.Fatalf("listed tools = %+v, want only valid sibling flow.submit", result.Tools)
	}
}

func TestToolsList_ReturnsErrorWhenAllSchemasAreUnsupported(t *testing.T) {
	t.Parallel()

	arrayAction := action.New("pipeline.items", func(_ context.Context, input any) (any, error) {
		return input, nil
	}).Route(
		tmcp.Tool("flow.items"),
		testJSONSchemaBinding{schema: map[string]any{"type": "array", "items": map[string]any{"type": "string"}}},
	).Build()
	srv := newTestServer(t, "all-invalid-schemas", arrayAction)
	client := newTestClient(t, srv)

	resp := client.Call("tools/list", nil, 1)
	if resp.Error == nil {
		t.Fatal("tools/list error = nil, want unsupported-schema error")
	}
	if resp.Error.Code != tmcp.CodeInternalError {
		t.Fatalf("tools/list error code = %d, want %d", resp.Error.Code, tmcp.CodeInternalError)
	}
	if resp.Error.Message != "MCP tool inputSchema must have an object root" {
		t.Fatalf("tools/list error = %q, want object-root validation error", resp.Error.Message)
	}
}

func TestToolsList_UsesMCPBindingName(t *testing.T) {
	t.Parallel()

	act := action.New("pipeline.ticket_triage", func(_ context.Context, req AddReq) (AddRes, error) {
		return AddRes{Sum: req.A + req.B}, nil
	}).Route(tmcp.Tool("support.ticket_triage")).Build()
	srv := newTestServer(t, "bound-tool", act)
	client := newTestClient(t, srv)

	list := client.Call("tools/list", nil, 1)
	var result struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	list.BindResult(t, &result)
	if len(result.Tools) != 1 || result.Tools[0].Name != "support.ticket_triage" {
		t.Fatalf("published tools = %+v, want support.ticket_triage", result.Tools)
	}

	call := client.Call("tools/call", map[string]any{
		"name":      "support.ticket_triage",
		"arguments": map[string]any{"a": 19, "b": 23},
	}, 2)
	var toolResult struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	call.BindResult(t, &toolResult)
	if len(toolResult.Content) != 1 || toolResult.Content[0].Text != `{"sum":42}` {
		t.Fatalf("bound tool call content = %+v, want sum 42", toolResult.Content)
	}
}

func TestToolsCall_Success(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t, "tools", addAction())
	client := newTestClient(t, srv)

	resp := client.Call("tools/call", map[string]any{
		"name":      "math.add",
		"arguments": map[string]any{"a": 10, "b": 32},
	}, 1)

	text := toolText(t, resp)

	var sum AddRes
	if err := json.Unmarshal([]byte(text), &sum); err != nil {
		t.Fatalf("invalid tool output JSON: %v\ntext: %s", err, text)
	}
	if sum.Sum != 42 {
		t.Fatalf("expected sum 42, got %d", sum.Sum)
	}
}

func TestToolsCall_MissingTool(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t, "tools")
	client := newTestClient(t, srv)

	resp := client.Call("tools/call", map[string]any{
		"name": "missing.tool",
	}, 1)

	if resp.Error == nil || resp.Error.Code != tmcp.CodeInvalidParams {
		t.Fatalf("expected invalid params for unknown tool, got %+v", resp.Error)
	}
}

func TestToolsCall_ActionErrorIsError(t *testing.T) {
	t.Parallel()

	failing := action.New("db.query", func(_ context.Context, _ struct{}) (string, error) {
		return "", xerr.NotFound("record not found")
	}).Build()

	srv := newTestServer(t, "error", failing)
	client := newTestClient(t, srv)

	resp := client.Call("tools/call", map[string]any{
		"name":      "db.query",
		"arguments": map[string]any{},
	}, 1)

	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}

	resp.BindResult(t, &result)

	if !result.IsError {
		t.Fatal("expected isError to be true")
	}
	if len(result.Content) == 0 || !strings.Contains(result.Content[0].Text, "record not found") {
		t.Fatalf("unexpected error content: %+v", result.Content)
	}
}

func TestToolsCall_PanicIsError(t *testing.T) {
	t.Parallel()

	panicAct := action.New("panic.tool", func(_ context.Context, _ struct{}) (string, error) {
		panic("boom")
	}).Build()

	srv := newTestServer(t, "panic", panicAct)
	client := newTestClient(t, srv)

	resp := client.Call("tools/call", map[string]any{
		"name":      "panic.tool",
		"arguments": map[string]any{},
	}, 1)

	var result struct {
		IsError bool `json:"isError"`
	}

	resp.BindResult(t, &result)

	if !result.IsError {
		t.Fatal("expected panic to become isError tool result")
	}
}

func TestToolsCall_TextMarshaler(t *testing.T) {
	t.Parallel()

	docAct := action.New("doc.get", func(_ context.Context, _ struct{}) (TextDocRes, error) {
		return TextDocRes{Markdown: "# Markdown"}, nil
	}).Build()

	srv := newTestServer(t, "doc", docAct)
	client := newTestClient(t, srv)

	resp := client.Call("tools/call", map[string]any{
		"name":      "doc.get",
		"arguments": map[string]any{},
	}, 1)

	if text := toolText(t, resp); text != "# Markdown" {
		t.Fatalf("expected markdown output, got %q", text)
	}
}
