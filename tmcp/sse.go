package tmcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/nexssp/kernel/action"
	"github.com/nexssp/transport/thttp"
)

func (t *Transport) Handler() http.Handler {
	return t.httpHandler(t.unprotectedHandler())
}

func (t *Transport) unprotectedHandler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /mcp", t.serveStreamableHTTP)
	mux.HandleFunc("GET /mcp/sse", t.serveSSE)
	mux.HandleFunc("POST /mcp/message", t.serveHTTPMessage)

	return mux
}

// HTTPRoutes returns transport actions for any router that understands
// thttp.RawHandler bindings.
func (t *Transport) HTTPRoutes() []action.AnyAction {
	streamableHandler := t.httpHandler(http.HandlerFunc(t.serveStreamableHTTP))
	sseHandler := t.httpHandler(http.HandlerFunc(t.serveSSE))
	messageHandler := t.httpHandler(http.HandlerFunc(t.serveHTTPMessage))
	return []action.AnyAction{
		action.New[any, any]("mcp.endpoint", nil).
			Description("MCP Streamable HTTP Endpoint").
			Route(thttp.RawHandler(http.MethodPost, "/mcp", streamableHandler.ServeHTTP)).
			Build(),

		action.New[any, any]("mcp.sse", nil).
			Description("Legacy MCP HTTP+SSE Transport").
			Route(thttp.RawHandler(http.MethodGet, "/mcp/sse", sseHandler.ServeHTTP)).
			Build(),

		action.New[any, any]("mcp.message", nil).
			Description("MCP Message Endpoint").
			Route(thttp.RawHandler(http.MethodPost, "/mcp/message", messageHandler.ServeHTTP)).
			Build(),
	}
}

func (t *Transport) serveSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	sessionID := strconv.FormatInt(time.Now().UnixNano(), 10)
	ch := make(chan Response, 16)

	t.mu.Lock()
	t.sessions[sessionID] = ch
	t.mu.Unlock()

	defer func() {
		t.mu.Lock()
		if current, ok := t.sessions[sessionID]; ok && current == ch {
			delete(t.sessions, sessionID)
		}
		t.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	fmt.Fprintf(w, "event: endpoint\ndata: /mcp/message?sessionId=%s\n\n", sessionID)
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return

		case resp, open := <-ch:
			if !open {
				return
			}

			data, err := json.Marshal(resp)
			if err != nil {
				continue
			}

			fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
			flusher.Flush()
		}
	}
}

func (t *Transport) serveHTTPMessage(w http.ResponseWriter, r *http.Request) {
	sessionID := r.URL.Query().Get("sessionId")

	var req Request
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(errorResponse(nil, CodeParseError, "Malformed JSON payload")) //nolint:errcheck // response write failure is terminal
		return
	}

	resp := t.dispatch(r.Context(), req)

	// No SSE session: answer over plain HTTP.
	if sessionID == "" {
		if req.ID != nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp) //nolint:errcheck // response write failure is terminal
			return
		}

		w.WriteHeader(http.StatusAccepted)
		return
	}

	t.mu.RLock()
	ch, ok := t.sessions[sessionID]
	t.mu.RUnlock()

	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"unknown or expired session"}`)) //nolint:errcheck // response write failure is terminal
		return
	}

	// Notifications do not produce responses.
	if req.ID != nil {
		select {
		case ch <- resp:
		case <-r.Context().Done():
			return
		case <-time.After(5 * time.Second):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = w.Write([]byte(`{"error":"session delivery timeout"}`)) //nolint:errcheck // response write failure is terminal
			return
		}
	}

	w.WriteHeader(http.StatusAccepted)
}
