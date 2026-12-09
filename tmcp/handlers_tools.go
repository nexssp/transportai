package tmcp

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/nexssp/kernel/action"
	"github.com/nexssp/kernel/xerr"
)

func (t *Transport) handleToolsList(_ context.Context, req Request) Response {
	t.mu.RLock()
	defer t.mu.RUnlock()

	tools := make([]ToolDescriptor, 0, len(t.actions))
	for name, act := range t.actions {
		meta := act.Describe()
		schema := inputSchemaForAction(act)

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
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })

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

func inputSchemaForAction(act action.AnyAction) any {
	schema := any(map[string]any{jsonSchemaKeyType: jsonSchemaTypeObject, jsonSchemaPropertiesKey: map[string]any{}})
	for _, binding := range act.GetBindings() {
		toolBinding, ok := binding.(ToolBinding)
		if ok && toolBinding.InputSchema != nil {
			return toolBinding.InputSchema
		}
	}
	if typed, ok := act.(action.TypedPayload); ok {
		if reqPayload := typed.ReqPayload(); reqPayload != nil {
			return BuildInputSchema(reqPayload)
		}
	}
	return schema
}
