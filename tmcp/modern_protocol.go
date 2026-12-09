package tmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
)

const (
	metaProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	metaClientInfo         = "io.modelcontextprotocol/clientInfo"
	metaClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo         = "io.modelcontextprotocol/serverInfo"
)

type requestMetadata struct {
	protocolVersion    string
	clientCapabilities json.RawMessage
	clientInfo         json.RawMessage
}

func requestMetadataFrom(req Request) (requestMetadata, bool, error) {
	if len(req.Params) == 0 {
		return requestMetadata{}, false, nil
	}
	var params map[string]json.RawMessage
	trimmedParams := bytes.TrimSpace(req.Params)
	if len(trimmedParams) == 0 || trimmedParams[0] != '{' {
		return requestMetadata{}, false, nil
	}
	if err := json.Unmarshal(trimmedParams, &params); err != nil {
		return requestMetadata{}, true, errors.New("request params must be an object")
	}
	rawMeta, present := params["_meta"]
	if !present {
		return requestMetadata{}, false, nil
	}
	metadata := requestMetadata{}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rawMeta, &fields); err != nil || fields == nil {
		return metadata, true, errors.New("request _meta must be an object")
	}
	if err := json.Unmarshal(fields[metaProtocolVersion], &metadata.protocolVersion); err != nil || metadata.protocolVersion == "" {
		return metadata, true, errors.New("request _meta is missing a valid protocol version")
	}
	metadata.clientCapabilities, present = fields[metaClientCapabilities]
	if !present || !isJSONObject(metadata.clientCapabilities) {
		return metadata, true, errors.New("request _meta is missing valid client capabilities")
	}
	metadata.clientInfo = fields[metaClientInfo]
	if len(metadata.clientInfo) > 0 && !isValidClientInfo(metadata.clientInfo) {
		return metadata, true, errors.New("request client info must contain string name and version fields")
	}
	return metadata, true, nil
}

func isValidClientInfo(value json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(value, &fields); err != nil || fields == nil {
		return false
	}
	for _, name := range []string{"name", "version"} {
		raw, ok := fields[name]
		trimmed := bytes.TrimSpace(raw)
		if !ok || len(trimmed) == 0 || trimmed[0] != '"' {
			return false
		}
	}
	return true
}

func isJSONObject(value json.RawMessage) bool {
	var object map[string]json.RawMessage
	return len(value) > 0 && json.Unmarshal(value, &object) == nil && object != nil
}

func (t *Transport) dispatchModern(ctx context.Context, req Request, metadata requestMetadata) Response {
	if req.JSONRPC != jsonRPCVersion || req.Method == "" || !validRequestID(req.ID) {
		return errorResponse(req.ID, CodeInvalidRequest, "Invalid Request")
	}
	if metadata.protocolVersion != ProtocolVersion {
		return errorResponseWithData(req.ID, CodeUnsupportedProtocolVersion, "Unsupported protocol version", map[string]any{
			"supported": []string{ProtocolVersion},
			"requested": metadata.protocolVersion,
		})
	}
	if isLegacyOnlyMethod(req.Method) {
		return errorResponse(req.ID, CodeMethodNotFound, "Method not found")
	}
	handler, ok := t.routes[req.Method]
	if !ok {
		return errorResponse(req.ID, CodeMethodNotFound, "Method not found")
	}
	return t.decorateModernResponse(req, handler(ctx, req))
}

func (t *Transport) decorateModernResponse(req Request, response Response) Response {
	if response.Error != nil {
		return response
	}
	encoded, err := json.Marshal(response.Result)
	if err != nil {
		return errorResponse(req.ID, CodeInternalError, "Unable to encode result")
	}
	var result map[string]json.RawMessage
	if decodeErr := json.Unmarshal(encoded, &result); decodeErr != nil {
		return errorResponse(req.ID, CodeInternalError, "Unable to encode result")
	}
	if result == nil {
		result = make(map[string]json.RawMessage)
	}
	metadata := make(map[string]json.RawMessage)
	if rawMetadata, ok := result["_meta"]; ok {
		if decodeErr := json.Unmarshal(rawMetadata, &metadata); decodeErr != nil || metadata == nil {
			metadata = make(map[string]json.RawMessage)
		}
	}
	serverInfo, err := json.Marshal(t.serverInfo)
	if err != nil {
		return errorResponse(req.ID, CodeInternalError, "Unable to encode result")
	}
	metadata[metaServerInfo] = serverInfo
	encodedMetadata, err := json.Marshal(metadata)
	if err != nil {
		return errorResponse(req.ID, CodeInternalError, "Unable to encode result")
	}
	result["_meta"] = encodedMetadata
	result["resultType"] = json.RawMessage(`"complete"`)
	if isCacheableMethod(req.Method) {
		result["ttlMs"] = json.RawMessage("0")
		result["cacheScope"] = json.RawMessage(`"public"`)
		if req.Method == methodResourcesRead {
			result["cacheScope"] = json.RawMessage(`"private"`)
		}
	}
	response.Result = result
	return response
}

func isCacheableMethod(method string) bool {
	switch method {
	case "server/discover", "tools/list", "prompts/list", "resources/list", "resources/templates/list", methodResourcesRead:
		return true
	default:
		return false
	}
}

func isLegacyOnlyMethod(method string) bool {
	switch method {
	case "initialize", "notifications/initialized", "ping", "logging/setLevel":
		return true
	default:
		return false
	}
}

func validRequestID(id any) bool {
	switch value := id.(type) {
	case string:
		return true
	case int:
		return true
	case int8, int16, int32, int64:
		return true
	case uint, uint8, uint16, uint32, uint64:
		return true
	case float64:
		return !math.IsNaN(value) && !math.IsInf(value, 0)
	case json.Number:
		number := value.String()
		if number == "" {
			return false
		}
		first := number[0]
		return (first == '-' || first >= '0' && first <= '9') && json.Valid([]byte(number))
	default:
		return false
	}
}
