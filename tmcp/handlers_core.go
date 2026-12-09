package tmcp

import (
	"context"
	"encoding/json"
)

func (t *Transport) handleInitialize(_ context.Context, req Request) Response {
	return successResponse(req.ID, InitializeResult{
		ProtocolVersion: LegacyProtocolVersion,
		ServerInfo:      t.serverInfo,
		Capabilities: ServerCapabilities{
			Tools:       map[string]bool{capabilityListChanged: false},
			Resources:   map[string]bool{"subscribe": false, capabilityListChanged: false},
			Prompts:     map[string]bool{capabilityListChanged: false},
			Logging:     map[string]any{},
			Completions: map[string]any{},
		},
	})
}

func (t *Transport) handleDiscover(_ context.Context, req Request) Response {
	capabilities := map[string]any{
		"tools":     map[string]any{},
		"resources": map[string]any{},
		"prompts":   map[string]any{},
	}
	t.mu.RLock()
	if t.completions != nil {
		capabilities["completions"] = map[string]any{}
	}
	t.mu.RUnlock()

	return successResponse(req.ID, map[string]any{
		"supportedVersions": []string{ProtocolVersion},
		"capabilities":      capabilities,
	})
}

func (t *Transport) handleNoop(_ context.Context, req Request) Response {
	return successResponse(req.ID, struct{}{})
}

func (t *Transport) handleSetLogLevel(_ context.Context, req Request) Response {
	var p struct {
		Level string `json:"level"`
	}
	_ = json.Unmarshal(req.Params, &p) //nolint:errcheck // invalid params yields empty struct; validated implicitly below
	if p.Level != "" {
		t.mu.Lock()
		t.logLevel = p.Level
		t.mu.Unlock()
	}
	return successResponse(req.ID, struct{}{})
}

func (t *Transport) handleCompletionComplete(ctx context.Context, req Request) Response {
	var p struct {
		Ref struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"ref"`
		Argument struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"argument"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return errorResponse(req.ID, CodeInvalidParams, "Invalid parameters")
	}

	t.mu.RLock()
	resolver := t.completions
	t.mu.RUnlock()

	values := make([]string, 0)
	if resolver != nil {
		if vals, err := resolver(ctx, p.Ref.Type, p.Ref.Name, p.Argument.Name, p.Argument.Value); err == nil && vals != nil {
			values = vals
		}
	}

	total := len(values)
	hasMore := total > 100
	if hasMore {
		values = values[:100]
	}

	return successResponse(req.ID, map[string]any{
		"completion": map[string]any{
			"values":  values,
			"total":   total,
			"hasMore": hasMore,
		},
	})
}
