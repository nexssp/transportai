package tmcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nexssp/kernel/action"

	"github.com/nexssp/transportai/tmcp"
)

const (
	protocolVersionMeta    = "io.modelcontextprotocol/protocolVersion"
	clientInfoMeta         = "io.modelcontextprotocol/clientInfo"
	clientCapabilitiesMeta = "io.modelcontextprotocol/clientCapabilities"
	serverInfoMeta         = "io.modelcontextprotocol/serverInfo"
)

func modernParams(fields map[string]any, version string, clientInfo ...map[string]any) map[string]any {
	params := make(map[string]any, len(fields)+1)
	maps.Copy(params, fields)
	metadata := map[string]any{
		protocolVersionMeta:    version,
		clientCapabilitiesMeta: map[string]any{},
	}
	if len(clientInfo) > 0 {
		metadata[clientInfoMeta] = clientInfo[0]
	}
	params["_meta"] = metadata
	return params
}

func TestModernDiscoveryAndToolResults(t *testing.T) {
	t.Parallel()

	server := newTestServer(t, "modern", addAction())
	client := newTestClient(t, server)

	discovery := client.Call("server/discover", modernParams(nil, tmcp.ProtocolVersion), "discover-1")
	if discovery.Error != nil {
		t.Fatalf("server/discover error: %+v", discovery.Error)
	}
	var discoverResult struct {
		ResultType        string         `json:"resultType"`
		SupportedVersions []string       `json:"supportedVersions"`
		Capabilities      map[string]any `json:"capabilities"`
		Meta              map[string]any `json:"_meta"`
		TTLMS             int            `json:"ttlMs"`
		CacheScope        string         `json:"cacheScope"`
	}
	discovery.BindResult(t, &discoverResult)
	if discoverResult.ResultType != "complete" || len(discoverResult.SupportedVersions) != 1 || discoverResult.SupportedVersions[0] != tmcp.ProtocolVersion {
		t.Fatalf("unexpected modern discovery result: %+v", discoverResult)
	}
	if _, ok := discoverResult.Capabilities["tools"]; !ok {
		t.Fatalf("discovery did not advertise tools: %+v", discoverResult.Capabilities)
	}
	if discoverResult.TTLMS != 0 || discoverResult.CacheScope != "public" {
		t.Fatalf("unexpected discovery cache hints: %+v", discoverResult)
	}
	if _, ok := discoverResult.Meta[serverInfoMeta]; !ok {
		t.Fatalf("discovery omitted server identity: %+v", discoverResult.Meta)
	}

	toolList := client.Call("tools/list", modernParams(nil, tmcp.ProtocolVersion), "tools-1")
	if toolList.Error != nil {
		t.Fatalf("tools/list error: %+v", toolList.Error)
	}
	var listResult struct {
		ResultType string `json:"resultType"`
		Tools      []struct {
			Name string `json:"name"`
		} `json:"tools"`
		TTLMS      int    `json:"ttlMs"`
		CacheScope string `json:"cacheScope"`
	}
	toolList.BindResult(t, &listResult)
	if listResult.ResultType != "complete" || len(listResult.Tools) != 1 || listResult.Tools[0].Name != "math.add" {
		t.Fatalf("unexpected modern tools/list result: %+v", listResult)
	}
	if listResult.TTLMS != 0 || listResult.CacheScope != "public" {
		t.Fatalf("unexpected tools/list cache hints: %+v", listResult)
	}

	toolCall := client.Call("tools/call", modernParams(map[string]any{
		"name":      "math.add",
		"arguments": map[string]any{"a": 2, "b": 3},
	}, tmcp.ProtocolVersion), "call-1")
	if toolCall.Error != nil {
		t.Fatalf("tools/call error: %+v", toolCall.Error)
	}
	var callResult struct {
		ResultType        string         `json:"resultType"`
		StructuredContent map[string]int `json:"structuredContent"`
	}
	toolCall.BindResult(t, &callResult)
	if callResult.ResultType != "complete" || callResult.StructuredContent["sum"] != 5 {
		t.Fatalf("unexpected structured tool result: %+v", callResult)
	}
}

func TestModernStructuredContentPreservesIntegerPrecision(t *testing.T) {
	const want int64 = 1<<53 + 1
	t.Setenv(tmcp.HTTPBearerTokenEnv, testHTTPBearerToken)
	largeNumber := action.New("number.large", func(_ context.Context, _ struct{}) (int64, error) {
		return want, nil
	}).Build()
	server := httptest.NewServer(newTestServer(t, "precision", largeNumber).Handler())
	defer server.Close()
	request := modernHTTPRequest(t, server.URL+"/mcp", "tools/call", tmcp.ProtocolVersion, map[string]any{
		"name":      "number.large",
		"arguments": map[string]any{},
	})
	request.Header.Set("Mcp-Name", "number.large")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("send large-integer tool request: %v", err)
	}
	defer response.Body.Close()
	var rpcResponse struct {
		Error  *tmcp.RPCError `json:"error"`
		Result struct {
			StructuredContent int64 `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.NewDecoder(response.Body).Decode(&rpcResponse); err != nil {
		t.Fatalf("decode large-integer tool response: %v", err)
	}
	if rpcResponse.Error != nil {
		t.Fatalf("tools/call error: %+v", rpcResponse.Error)
	}
	if rpcResponse.Result.StructuredContent != want {
		t.Fatalf("structuredContent = %d, want %d", rpcResponse.Result.StructuredContent, want)
	}
}

func modernHTTPRequest(t *testing.T, endpoint, method, version string, params map[string]any, clientInfo ...map[string]any) *http.Request {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  method,
		"params":  modernParams(params, version, clientInfo...),
	})
	if err != nil {
		t.Fatalf("marshal modern MCP request: %v", err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("build modern MCP request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+testHTTPBearerToken)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Mcp-Protocol-Version", version)
	request.Header.Set("Mcp-Method", method)
	return request
}

func setRequestID(t *testing.T, request *http.Request, id string) {
	t.Helper()
	body, err := io.ReadAll(request.Body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	if err := request.Body.Close(); err != nil {
		t.Fatalf("close request body: %v", err)
	}
	updated := strings.Replace(string(body), `"id":7`, `"id":`+id, 1)
	if updated == string(body) {
		t.Fatal("request ID field was not found")
	}
	request.Body = io.NopCloser(bytes.NewBufferString(updated))
	request.ContentLength = int64(len(updated))
}

func TestModernStreamableHTTP(t *testing.T) {
	t.Setenv(tmcp.HTTPBearerTokenEnv, testHTTPBearerToken)
	server := httptest.NewServer(tmcp.New("http-modern", "1.0.0").Handler())
	defer server.Close()

	response, err := server.Client().Do(modernHTTPRequest(t, server.URL+"/mcp", "server/discover", tmcp.ProtocolVersion, nil))
	if err != nil {
		t.Fatalf("send modern MCP request: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	if got := response.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	var rpcResponse tmcp.Response
	if err := json.NewDecoder(response.Body).Decode(&rpcResponse); err != nil {
		t.Fatalf("decode MCP response: %v", err)
	}
	if rpcResponse.Error != nil {
		t.Fatalf("unexpected MCP error: %+v", rpcResponse.Error)
	}
	var result map[string]any
	encoded, err := json.Marshal(rpcResponse.Result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if result["resultType"] != "complete" {
		t.Fatalf("resultType = %v, want complete", result["resultType"])
	}
}

func TestModernStreamableHTTPValidation(t *testing.T) {
	t.Setenv(tmcp.HTTPBearerTokenEnv, testHTTPBearerToken)
	server := httptest.NewServer(newTestServer(t, "http-validation", addAction()).Handler())
	defer server.Close()

	tests := []struct {
		name        string
		method      string
		version     string
		wantStatus  int
		wantCode    int
		headerName  string
		missingMeta bool
	}{
		{name: "method header mismatch", method: "tools/list", version: tmcp.ProtocolVersion, wantStatus: http.StatusBadRequest, wantCode: tmcp.CodeHeaderMismatch},
		{name: "unsupported protocol", method: "server/discover", version: "2025-11-25", wantStatus: http.StatusBadRequest, wantCode: tmcp.CodeUnsupportedProtocolVersion},
		{name: "missing request metadata", method: "server/discover", version: tmcp.ProtocolVersion, wantStatus: http.StatusBadRequest, wantCode: tmcp.CodeInvalidParams, missingMeta: true},
		{name: "missing Mcp-Name", method: "tools/call", version: tmcp.ProtocolVersion, wantStatus: http.StatusBadRequest, wantCode: tmcp.CodeHeaderMismatch},
		{name: "mismatched Mcp-Name", method: "tools/call", version: tmcp.ProtocolVersion, wantStatus: http.StatusBadRequest, wantCode: tmcp.CodeHeaderMismatch, headerName: "other.tool"},
		{name: "matching Mcp-Name", method: "tools/call", version: tmcp.ProtocolVersion, wantStatus: http.StatusOK, headerName: "math.add"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			params := map[string]any(nil)
			if test.method == "tools/call" {
				params = map[string]any{"name": "math.add", "arguments": map[string]any{}}
			}
			request := modernHTTPRequest(t, server.URL+"/mcp", test.method, test.version, params)
			if test.missingMeta {
				body := `{"jsonrpc":"2.0","id":7,"method":"server/discover","params":{}}`
				request.Body = io.NopCloser(strings.NewReader(body))
				request.ContentLength = int64(len(body))
			}
			if test.name == "method header mismatch" {
				request.Header.Set("Mcp-Method", "prompts/list")
			}
			if test.headerName != "" {
				request.Header.Set("Mcp-Name", test.headerName)
			}
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatalf("send request: %v", err)
			}
			defer response.Body.Close()
			if response.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantStatus)
			}
			var rpcResponse tmcp.Response
			if err := json.NewDecoder(response.Body).Decode(&rpcResponse); err != nil {
				t.Fatalf("decode error response: %v", err)
			}
			if test.wantCode == 0 {
				if rpcResponse.Error != nil {
					t.Fatalf("unexpected error response: %+v", rpcResponse.Error)
				}
				return
			}
			if rpcResponse.Error == nil || rpcResponse.Error.Code != test.wantCode {
				t.Fatalf("error = %+v, want code %d", rpcResponse.Error, test.wantCode)
			}
		})
	}

	request := modernHTTPRequest(t, server.URL+"/mcp", "server/discover", tmcp.ProtocolVersion, nil)
	request.Header.Set("Accept", "application/json")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("send request with incomplete Accept header: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNotAcceptable {
		t.Fatalf("incomplete Accept header status = %d, want %d", response.StatusCode, http.StatusNotAcceptable)
	}

	request = modernHTTPRequest(t, server.URL+"/mcp", "server/discover", tmcp.ProtocolVersion, nil)
	request.Header.Set("Origin", "https://attacker.example")
	response, err = server.Client().Do(request)
	if err != nil {
		t.Fatalf("send disallowed-origin request: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed Origin status = %d, want %d", response.StatusCode, http.StatusForbidden)
	}
}

func TestModernStreamableHTTPExplicitOriginAllowlist(t *testing.T) {
	t.Setenv(tmcp.HTTPBearerTokenEnv, testHTTPBearerToken)
	transport, err := tmcp.New("http-origin", "1.0.0").WithAllowedOrigins("https://client.example")
	if err != nil {
		t.Fatalf("configure allowed origin: %v", err)
	}
	server := httptest.NewServer(transport.Handler())
	defer server.Close()

	request := modernHTTPRequest(t, server.URL+"/mcp", "server/discover", tmcp.ProtocolVersion, nil)
	request.Header.Set("Origin", "HTTPS://CLIENT.EXAMPLE:443")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("send allowlisted-origin request: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("allowlisted Origin status = %d, want %d", response.StatusCode, http.StatusOK)
	}
}

func TestModernStreamableHTTPPreservesLargeRequestID(t *testing.T) {
	t.Setenv(tmcp.HTTPBearerTokenEnv, testHTTPBearerToken)
	server := httptest.NewServer(tmcp.New("http-large-id", "1.0.0").Handler())
	defer server.Close()

	request := modernHTTPRequest(t, server.URL+"/mcp", "server/discover", tmcp.ProtocolVersion, nil)
	setRequestID(t, request, "9007199254740993")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("send request with large ID: %v", err)
	}
	defer response.Body.Close()
	var rpcResponse struct {
		ID    json.RawMessage `json:"id"`
		Error *tmcp.RPCError  `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&rpcResponse); err != nil {
		t.Fatalf("decode response with large ID: %v", err)
	}
	if rpcResponse.Error != nil {
		t.Fatalf("server/discover error: %+v", rpcResponse.Error)
	}
	if got, want := strings.TrimSpace(string(rpcResponse.ID)), "9007199254740993"; got != want {
		t.Fatalf("response ID = %s, want %s", got, want)
	}
}

func TestModernStreamableHTTPRejectsNullRequestID(t *testing.T) {
	t.Setenv(tmcp.HTTPBearerTokenEnv, testHTTPBearerToken)
	server := httptest.NewServer(tmcp.New("http-null-id", "1.0.0").Handler())
	defer server.Close()

	request := modernHTTPRequest(t, server.URL+"/mcp", "server/discover", tmcp.ProtocolVersion, nil)
	setRequestID(t, request, "null")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("send request with null ID: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusBadRequest)
	}
	var rpcResponse tmcp.Response
	if err := json.NewDecoder(response.Body).Decode(&rpcResponse); err != nil {
		t.Fatalf("decode invalid-request response: %v", err)
	}
	if rpcResponse.Error == nil || rpcResponse.Error.Code != tmcp.CodeInvalidRequest {
		t.Fatalf("error = %+v, want invalid request", rpcResponse.Error)
	}
}

func TestModernStreamableHTTPPreservesFractionalRequestID(t *testing.T) {
	t.Setenv(tmcp.HTTPBearerTokenEnv, testHTTPBearerToken)
	server := httptest.NewServer(tmcp.New("http-fractional-id", "1.0.0").Handler())
	defer server.Close()

	request := modernHTTPRequest(t, server.URL+"/mcp", "server/discover", tmcp.ProtocolVersion, nil)
	setRequestID(t, request, "1.25")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("send request with fractional ID: %v", err)
	}
	defer response.Body.Close()
	var rpcResponse struct {
		ID    json.RawMessage `json:"id"`
		Error *tmcp.RPCError  `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&rpcResponse); err != nil {
		t.Fatalf("decode response with fractional ID: %v", err)
	}
	if rpcResponse.Error != nil {
		t.Fatalf("server/discover error: %+v", rpcResponse.Error)
	}
	if got, want := strings.TrimSpace(string(rpcResponse.ID)), "1.25"; got != want {
		t.Fatalf("response ID = %s, want %s", got, want)
	}
}

func TestModernStreamableHTTPRejectsIncompleteClientInfo(t *testing.T) {
	t.Setenv(tmcp.HTTPBearerTokenEnv, testHTTPBearerToken)
	server := httptest.NewServer(tmcp.New("http-client-info", "1.0.0").Handler())
	defer server.Close()

	request := modernHTTPRequest(t, server.URL+"/mcp", "server/discover", tmcp.ProtocolVersion, nil, map[string]any{"name": "ExampleClient"})
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("send request with incomplete clientInfo: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusBadRequest)
	}
	var rpcResponse tmcp.Response
	if err := json.NewDecoder(response.Body).Decode(&rpcResponse); err != nil {
		t.Fatalf("decode invalid clientInfo response: %v", err)
	}
	if rpcResponse.Error == nil || rpcResponse.Error.Code != tmcp.CodeInvalidParams {
		t.Fatalf("error = %+v, want invalid params", rpcResponse.Error)
	}
}

func TestModernStreamableHTTPNotificationAccepted(t *testing.T) {
	t.Setenv(tmcp.HTTPBearerTokenEnv, testHTTPBearerToken)
	server := httptest.NewServer(tmcp.New("http-notification", "1.0.0").Handler())
	defer server.Close()

	body := `{"jsonrpc":"2.0","method":"notifications/custom"}`
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build notification request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+testHTTPBearerToken)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("send notification: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusAccepted)
	}
	if body, err := io.ReadAll(response.Body); err != nil || len(body) != 0 {
		t.Fatalf("notification response body = %q, err = %v; want empty", body, err)
	}
}

func TestModernStreamableHTTPRejectsInvalidAllowedOrigins(t *testing.T) {
	for _, origin := range []string{"", "null", "ftp://client.example", "https://client.example/path", "https://user@client.example"} {
		t.Run(origin, func(t *testing.T) {
			if _, err := tmcp.New("http-invalid-origin", "1.0.0").WithAllowedOrigins(origin); err == nil {
				t.Fatalf("WithAllowedOrigins(%q) succeeded; want validation error", origin)
			}
		})
	}
}
