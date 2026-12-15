package tmcp

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	"github.com/nexssp/kernel/action"
	"github.com/nexssp/kernel/xerr"
)

func (t *Transport) handleToolsList(ctx context.Context, req Request) Response {
	type namedAction struct {
		name string
		act  action.AnyAction
	}

	t.mu.RLock()
	actions := make([]namedAction, 0, len(t.actions))
	for name, act := range t.actions {
		actions = append(actions, namedAction{name: name, act: act})
	}
	t.mu.RUnlock()
	sort.Slice(actions, func(i, j int) bool { return actions[i].name < actions[j].name })

	tools := make([]ToolDescriptor, 0, len(actions))
	firstSchemaError := ""
	for _, item := range actions {
		name, act := item.name, item.act
		meta := act.Describe()
		schema, schemaErr := inputSchemaForAction(act)
		if schemaErr != nil {
			if firstSchemaError == "" {
				firstSchemaError = schemaErr.Error()
			}
			t.logger.WarnContext(ctx, "mcp_tool_schema_skipped", "tool", name, "error", schemaErr)
			continue
		}

		desc := ""
		if meta != nil {
			desc = meta.Description
		}

		for _, b := range act.GetBindings() {
			if tb, ok := b.(ToolBinding); ok {
				if tb.Description != "" {
					desc = tb.Description
				}
			}
		}

		tools = append(tools, ToolDescriptor{
			Name:        name,
			Description: desc,
			InputSchema: schema,
		})
	}

	if len(tools) == 0 && firstSchemaError != "" {
		return errorResponse(req.ID, CodeInternalError, firstSchemaError)
	}
	return successResponse(req.ID, map[string]any{"tools": tools})
}

func (t *Transport) handleToolsCall(ctx context.Context, req Request) Response {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return errorResponse(req.ID, CodeInvalidParams, "Invalid parameters")
	}

	t.mu.RLock()
	act, ok := t.actions[p.Name]
	t.mu.RUnlock()

	if !ok {
		return errorResponse(req.ID, CodeInvalidParams, "Unknown tool: "+p.Name)
	}

	exec, ok := act.(action.Executable)
	if !ok {
		return errorResponse(req.ID, CodeInternalError, "Action is not executable")
	}

	decodeFn := func(target any) error {
		if len(p.Arguments) > 0 && string(p.Arguments) != "null" && string(p.Arguments) != "{}" {
			return json.Unmarshal(p.Arguments, target)
		}
		return nil
	}

	res, err := exec.ExecuteDecoded(ctx, decodeFn)
	if err != nil {
		appErr := xerr.From(err)
		return successResponse(req.ID, ToolCallResult{
			IsError: true,
			Content: []ContentBlock{{Type: contentTypeText, Text: appErr.Error()}},
		})
	}

	return successResponse(req.ID, ToolCallResult{
		Content:           []ContentBlock{{Type: contentTypeText, Text: formatOutput(res)}},
		StructuredContent: res,
	})
}

// jsonSchemaProvider is structural so TMCP does not import Flow or schema packages.
type jsonSchemaProvider interface {
	JSONSchema() map[string]any
}

func inputSchemaForAction(act action.AnyAction) (any, error) {
	var schema any
	bindings := act.GetBindings()
	for _, binding := range bindings {
		toolBinding, ok := binding.(ToolBinding)
		if ok && toolBinding.InputSchema != nil {
			schema = toolBinding.InputSchema
			break
		}
	}
	if schema == nil {
		for _, binding := range bindings {
			provider, ok := binding.(jsonSchemaProvider)
			if !ok {
				continue
			}
			inputSchema := provider.JSONSchema()
			if inputSchema == nil {
				return nil, errors.New("JSON Schema provider returned a nil schema")
			}
			schema = inputSchema
			break
		}
	}
	if schema == nil {
		if typed, ok := act.(action.TypedPayload); ok {
			if reqPayload := typed.ReqPayload(); reqPayload != nil {
				schema = BuildInputSchema(reqPayload)
			}
		}
	}
	if schema == nil {
		schema = map[string]any{jsonSchemaKeyType: jsonSchemaTypeObject, jsonSchemaPropertiesKey: map[string]any{}}
	}
	return validateMCPInputSchema(schema)
}

func validateMCPInputSchema(schema any) (any, error) {
	rootSchema, ok := schema.(map[string]any)
	if !ok {
		return nil, errors.New("MCP tool inputSchema must have an object root")
	}
	if root, ok := rootSchema[jsonSchemaKeyType].(string); !ok || root != jsonSchemaTypeObject {
		return nil, errors.New("MCP tool inputSchema must have an object root")
	}
	return schema, nil
}
