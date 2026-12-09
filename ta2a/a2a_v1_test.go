package ta2a_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/nexssp/kernel/action"

	"github.com/nexssp/transportai/ta2a"
)

func TestA2A10AgentCardAndLegacyCard(t *testing.T) {
	t.Parallel()

	srv := ta2a.New(":0", nil, ta2a.WithA2APublicBaseURL("https://agents.example.test/gateway"))
	srv.Mount([]action.AnyAction{assistantAction()})
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	status, body := doA2ARequest(t, httpServer.Client(), httpServer.URL, http.MethodGet, "/.well-known/agent-card.json", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("standard Agent Card returned %d: %s", status, body)
	}
	var card a2a.AgentCard
	if err := json.Unmarshal(body, &card); err != nil {
		t.Fatalf("decode standard Agent Card: %v\n%s", err, body)
	}
	if card.Name != "nexss-a2a-agent" || card.Version != "1.0.0" {
		t.Fatalf("unexpected card identity: name=%q version=%q", card.Name, card.Version)
	}
	if !card.Capabilities.Streaming || card.Capabilities.PushNotifications {
		t.Fatalf("unexpected modern capabilities: %+v", card.Capabilities)
	}
	if len(card.SupportedInterfaces) != 2 || card.SupportedInterfaces[0].URL != "https://agents.example.test/gateway/a2a/rest" || card.SupportedInterfaces[1].ProtocolVersion != a2a.Version {
		t.Fatalf("unexpected supported interfaces: %+v", card.SupportedInterfaces)
	}
	if len(card.Skills) != 1 || card.Skills[0].ID != "assistant" {
		t.Fatalf("unexpected standard skills: %+v", card.Skills)
	}

	status, body = doA2ARequest(t, httpServer.Client(), httpServer.URL, http.MethodGet, "/legacy/agent-card.json", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("legacy Agent Card returned %d: %s", status, body)
	}
	var legacy ta2a.AgentCard
	if err := json.Unmarshal(body, &legacy); err != nil {
		t.Fatalf("decode legacy Agent Card: %v", err)
	}
	if legacy.Capabilities["pushNotifications"] != true {
		t.Fatalf("legacy card capability changed: %+v", legacy.Capabilities)
	}

	clientCard, err := ta2a.NewClient(httpServer.URL, ta2a.WithBearerToken(testHTTPBearerToken)).Card(context.Background())
	if err != nil {
		t.Fatalf("legacy client failed to decode modern card: %v", err)
	}
	if clientCard.Name != card.Name || len(clientCard.Skills) != 1 || clientCard.Skills[0] != "assistant" {
		t.Fatalf("legacy client card mismatch: %+v", clientCard)
	}
}

func TestA2A10RESTAndJSONRPC(t *testing.T) {
	t.Parallel()

	srv := ta2a.New(":0", nil)
	srv.Mount([]action.AnyAction{assistantAction()})
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	message := a2aMessage("rest-message", "hello", nil)
	status, body := doA2ARequest(t, httpServer.Client(), httpServer.URL, http.MethodPost, "/a2a/rest/message:send", map[string]any{"message": message}, nil)
	if status != http.StatusOK {
		t.Fatalf("REST message:send returned %d: %s", status, body)
	}
	var restResult a2a.StreamResponse
	if err := json.Unmarshal(body, &restResult); err != nil {
		t.Fatalf("decode REST result: %v\n%s", err, body)
	}
	restTask, ok := restResult.Event.(*a2a.Task)
	if !ok || restTask.Status.State != a2a.TaskStateCompleted || restTask.Status.Message == nil || restTask.Status.Message.Parts[0].Text() != "Hello: hello" {
		t.Fatalf("unexpected REST result: %#v", restResult.Event)
	}

	rpcRequest := map[string]any{
		"jsonrpc": "2.0",
		"id":      "rpc-1",
		"method":  "SendMessage",
		"params":  map[string]any{"message": a2aMessage("rpc-message", "world", nil)},
	}
	status, body = doA2ARequest(t, httpServer.Client(), httpServer.URL, http.MethodPost, "/a2a/rpc", rpcRequest, nil)
	if status != http.StatusOK {
		t.Fatalf("JSON-RPC message/send returned %d: %s", status, body)
	}
	var rpcEnvelope struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(body, &rpcEnvelope); err != nil {
		t.Fatalf("decode JSON-RPC response: %v\n%s", err, body)
	}
	if len(rpcEnvelope.Error) != 0 || len(rpcEnvelope.Result) == 0 {
		t.Fatalf("unexpected JSON-RPC envelope: %s", body)
	}
	var rpcResult a2a.StreamResponse
	if err := json.Unmarshal(rpcEnvelope.Result, &rpcResult); err != nil {
		t.Fatalf("decode JSON-RPC result: %v\n%s", err, rpcEnvelope.Result)
	}
	rpcTask, ok := rpcResult.Event.(*a2a.Task)
	if !ok || rpcTask.Status.State != a2a.TaskStateCompleted {
		t.Fatalf("unexpected JSON-RPC task: %#v", rpcResult.Event)
	}
}

func TestA2A10StreamingProducesArtifactUpdates(t *testing.T) {
	t.Parallel()

	streamingAction := action.New("streaming", func(ctx context.Context, _ ta2a.Message) (string, error) {
		if err := ta2a.YieldToken(ctx, "first "); err != nil {
			return "", err
		}
		if err := ta2a.YieldToken(ctx, "second"); err != nil {
			return "", err
		}
		return "first second", nil
	}).Route(ta2a.Role("assistant")).Build()
	srv := ta2a.New(":0", nil)
	srv.Mount([]action.AnyAction{streamingAction})
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	status, body := doA2ARequest(t, httpServer.Client(), httpServer.URL, http.MethodPost, "/a2a/rest/message:stream", map[string]any{"message": a2aMessage("stream-message", "hello", nil)}, map[string]string{"Accept": "text/event-stream"})
	if status != http.StatusOK {
		t.Fatalf("REST message:stream returned %d: %s", status, body)
	}
	if !strings.Contains(string(body), "artifactUpdate") || !strings.Contains(string(body), "TASK_STATE_COMPLETED") {
		t.Fatalf("stream omitted artifact updates or completion: %s", body)
	}
}

func TestA2A10TaskOwnershipUsesResolvedIdentity(t *testing.T) {
	t.Parallel()

	srv := ta2a.New(":0", nil, ta2a.WithA2AIdentityResolver(func(_ context.Context, r *http.Request) (string, error) {
		return r.Header.Get("X-Test-User"), nil
	}))
	srv.Mount([]action.AnyAction{assistantAction()})
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	status, body := doA2ARequest(t, httpServer.Client(), httpServer.URL, http.MethodPost, "/a2a/rest/message:send", map[string]any{"message": a2aMessage("owned-message", "private", nil)}, map[string]string{"X-Test-User": "alice"})
	if status != http.StatusOK {
		t.Fatalf("message:send returned %d: %s", status, body)
	}
	var result a2a.StreamResponse
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	task, ok := result.Event.(*a2a.Task)
	if !ok {
		t.Fatalf("expected task result, got %T", result.Event)
	}

	path := "/a2a/rest/tasks/" + string(task.ID)
	status, body = doA2ARequest(t, httpServer.Client(), httpServer.URL, http.MethodGet, path, nil, map[string]string{"X-Test-User": "bob"})
	if status != http.StatusNotFound {
		t.Fatalf("other identity must not read task: got %d: %s", status, body)
	}
	status, body = doA2ARequest(t, httpServer.Client(), httpServer.URL, http.MethodGet, path, nil, map[string]string{"X-Test-User": "alice"})
	if status != http.StatusOK {
		t.Fatalf("task owner could not read task: got %d: %s", status, body)
	}
}

func TestA2A10CancelStopsActiveAction(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	canceled := make(chan struct{})
	blockingAction := action.New("blocking", func(ctx context.Context, _ ta2a.Message) (string, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return "", ctx.Err()
	}).Route(ta2a.Role("assistant")).Build()
	srv := ta2a.New(":0", nil)
	srv.Mount([]action.AnyAction{blockingAction})
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	request := map[string]any{
		"message":       a2aMessage("blocking-message", "start", nil),
		"configuration": map[string]any{"returnImmediately": true},
	}
	status, body := doA2ARequest(t, httpServer.Client(), httpServer.URL, http.MethodPost, "/a2a/rest/message:send", request, nil)
	if status != http.StatusOK {
		t.Fatalf("returnImmediately send returned %d: %s", status, body)
	}
	var result a2a.StreamResponse
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	task, ok := result.Event.(*a2a.Task)
	if !ok {
		t.Fatalf("expected early task, got %T", result.Event)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("action did not start")
	}

	cancelPath := "/a2a/rest/tasks/" + string(task.ID) + ":cancel"
	status, body = doA2ARequest(t, httpServer.Client(), httpServer.URL, http.MethodPost, cancelPath, map[string]any{}, nil)
	if status != http.StatusOK {
		t.Fatalf("task cancellation returned %d: %s", status, body)
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("task cancellation did not cancel the action context")
	}
}

func a2aMessage(messageID, text string, metadata map[string]any) map[string]any {
	message := map[string]any{
		"messageId": messageID,
		"role":      "ROLE_USER",
		"parts":     []map[string]string{{"text": text}},
	}
	if metadata != nil {
		message["metadata"] = metadata
	}
	return message
}

func doA2ARequest(t *testing.T, client *http.Client, baseURL, method, path string, payload any, headers map[string]string) (statusCode int, responseBody []byte) {
	t.Helper()
	var body io.Reader = http.NoBody
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = strings.NewReader(string(encoded))
	}
	request, err := http.NewRequestWithContext(context.Background(), method, baseURL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+testHTTPBearerToken)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("A2a-Version", string(a2a.Version))
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	responseBody, err = io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, responseBody
}
