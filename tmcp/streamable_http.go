package tmcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxStreamableRequestBytes = 1 << 20

// WithAllowedOrigins adds exact origins accepted by the modern HTTP endpoint.
// By default, only matching loopback origins are accepted; requests without Origin are
// unaffected. Origins must be serialized as an http(s) scheme and host, without a path.
func (t *Transport) WithAllowedOrigins(origins ...string) (*Transport, error) {
	normalized := make([]string, len(origins))
	for i, origin := range origins {
		value, _, err := normalizeOrigin(origin)
		if err != nil {
			return nil, fmt.Errorf("invalid allowed origin %q: %w", origin, err)
		}
		normalized[i] = value
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	for _, origin := range normalized {
		t.allowedOrigins[origin] = struct{}{}
	}
	return t, nil
}

func normalizeOrigin(origin string) (string, *url.URL, error) {
	parsed, err := url.Parse(origin)
	if err != nil {
		return "", nil, err
	}
	if parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil || parsed.Opaque != "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(origin, "#") {
		return "", nil, errors.New("expected scheme://host with no path, query, or fragment")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", nil, errors.New("scheme must be http or https")
	}

	hostname := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	host := hostname
	if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	if port != "" {
		host = net.JoinHostPort(hostname, port)
	}
	return scheme + "://" + host, parsed, nil
}

func (t *Transport) serveStreamableHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !t.originAllowed(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	if !acceptsStreamableContentTypes(r.Header.Values("Accept")) {
		http.Error(w, "Accept must include application/json and text/event-stream", http.StatusNotAcceptable)
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}

	rawRequest, ok := decodeStreamableBody(w, r)
	if !ok {
		return
	}
	req, notification, err := parseStreamableRequest(rawRequest)
	if err != nil {
		writeRPCResponse(w, http.StatusBadRequest, errorResponse(nil, CodeInvalidRequest, "Invalid Request"))
		return
	}
	if notification {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	metadata, present, err := requestMetadataFrom(req)
	if err != nil || !present {
		message := "request is missing required MCP metadata"
		if err != nil {
			message = err.Error()
		}
		writeRPCResponse(w, http.StatusBadRequest, errorResponse(req.ID, CodeInvalidParams, message))
		return
	}
	if validateErr := validateStreamableHeaders(r, req, metadata); validateErr != nil {
		writeRPCResponse(w, http.StatusBadRequest, errorResponse(req.ID, CodeHeaderMismatch, validateErr.Error()))
		return
	}

	response := t.dispatchModern(r.Context(), req, metadata)
	status := http.StatusOK
	if response.Error != nil {
		switch response.Error.Code {
		case CodeUnsupportedProtocolVersion:
			status = http.StatusBadRequest
		case CodeMethodNotFound:
			status = http.StatusNotFound
		}
	}
	writeRPCResponse(w, status, response)
}

func decodeStreamableBody(w http.ResponseWriter, r *http.Request) (json.RawMessage, bool) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxStreamableRequestBytes))
	var rawRequest json.RawMessage
	if decodeErr := decoder.Decode(&rawRequest); decodeErr != nil {
		if maxBytesError, ok := errors.AsType[*http.MaxBytesError](decodeErr); ok && maxBytesError != nil {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return nil, false
		}
		writeRPCResponse(w, http.StatusBadRequest, errorResponse(nil, CodeParseError, "Malformed JSON payload"))
		return nil, false
	}

	var extra any
	if decodeErr := decoder.Decode(&extra); !errors.Is(decodeErr, io.EOF) {
		if maxBytesError, ok := errors.AsType[*http.MaxBytesError](decodeErr); ok && maxBytesError != nil {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return nil, false
		}
		writeRPCResponse(w, http.StatusBadRequest, errorResponse(nil, CodeInvalidRequest, "Expected a single JSON-RPC message"))
		return nil, false
	}
	return rawRequest, true
}

func parseStreamableRequest(rawRequest json.RawMessage) (Request, bool, error) {
	requestDecoder := json.NewDecoder(bytes.NewReader(rawRequest))
	requestDecoder.UseNumber()
	var req Request
	if decodeErr := requestDecoder.Decode(&req); decodeErr != nil {
		return Request{}, false, decodeErr
	}
	var envelope struct {
		ID json.RawMessage `json:"id"`
	}
	if unmarshalErr := json.Unmarshal(rawRequest, &envelope); unmarshalErr != nil {
		return Request{}, false, unmarshalErr
	}
	idPresent := len(envelope.ID) > 0
	idIsNull := idPresent && bytes.Equal(bytes.TrimSpace(envelope.ID), []byte("null"))
	if req.JSONRPC != jsonRPCVersion || req.Method == "" || idIsNull || (idPresent && !validRequestID(req.ID)) {
		return Request{}, false, errors.New("invalid JSON-RPC request")
	}
	return req, !idPresent, nil
}

func validateStreamableHeaders(r *http.Request, req Request, metadata requestMetadata) error {
	versionHeader, ok := singleHeader(r, "Mcp-Protocol-Version")
	if !ok {
		return errors.New("missing or duplicate MCP-Protocol-Version header")
	}
	methodHeader, ok := singleHeader(r, "Mcp-Method")
	if !ok || methodHeader != req.Method {
		return errors.New("Mcp-Method header does not match request method")
	}
	if metadata.protocolVersion != versionHeader {
		return errors.New("MCP-Protocol-Version header does not match request metadata")
	}
	if metadata.protocolVersion == "" {
		return errors.New("MCP-Protocol-Version header cannot be matched to request metadata")
	}

	name, namePresent := requestName(req)
	nameHeader, nameHeaderPresent := singleHeader(r, "Mcp-Name")
	if namePresent {
		if !nameHeaderPresent {
			return errors.New("missing Mcp-Name header")
		}
		decoded, err := decodeMCPHeaderValue(nameHeader)
		if err != nil || decoded != name {
			return errors.New("Mcp-Name header does not match request parameter")
		}
	} else if nameHeaderPresent {
		return errors.New("Mcp-Name header has no matching request parameter")
	}
	return nil
}

func acceptsStreamableContentTypes(headers []string) bool {
	accepted := make(map[string]bool, 2)
	for _, header := range headers {
		for value := range strings.SplitSeq(header, ",") {
			mediaType, parameters, err := mime.ParseMediaType(strings.TrimSpace(value))
			if err != nil {
				continue
			}
			quality := 1.0
			if rawQuality, ok := parameters["q"]; ok {
				quality, err = strconv.ParseFloat(rawQuality, 64)
				if err != nil || quality <= 0 || quality > 1 {
					continue
				}
			}
			if quality > 0 {
				accepted[strings.ToLower(mediaType)] = true
			}
		}
	}
	return accepted["application/json"] && accepted["text/event-stream"]
}

func singleHeader(r *http.Request, name string) (string, bool) {
	values := r.Header.Values(name)
	if len(values) != 1 || values[0] == "" {
		return "", false
	}
	return values[0], true
}

func requestName(req Request) (string, bool) {
	var params map[string]json.RawMessage
	if len(req.Params) == 0 || json.Unmarshal(req.Params, &params) != nil || params == nil {
		return "", false
	}
	var field string
	switch req.Method {
	case "tools/call", "prompts/get":
		field = "name"
	case methodResourcesRead:
		field = "uri"
	default:
		return "", false
	}
	var value string
	raw, ok := params[field]
	if !ok || string(raw) == "null" || json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func decodeMCPHeaderValue(value string) (string, error) {
	const prefix = "=?base64?"
	if strings.HasPrefix(value, prefix) && strings.HasSuffix(value, "?=") {
		encoded := strings.TrimSuffix(strings.TrimPrefix(value, prefix), "?=")
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || !utf8.Valid(decoded) {
			return "", errors.New("invalid Base64-encoded MCP header value")
		}
		return string(decoded), nil
	}
	if strings.TrimSpace(value) != value {
		return "", errors.New("MCP header value has unencoded surrounding whitespace")
	}
	for _, char := range value {
		if char != '\t' && (char < 0x20 || char > 0x7e) {
			return "", errors.New("MCP header value contains unsafe characters")
		}
	}
	return value, nil
}

func (t *Transport) originAllowed(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	origin := origins[0]
	normalized, parsed, err := normalizeOrigin(origin)
	if err != nil {
		return false
	}
	t.mu.RLock()
	_, explicitlyAllowed := t.allowedOrigins[normalized]
	t.mu.RUnlock()
	if explicitlyAllowed {
		return true
	}

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	requestOrigin, _, err := normalizeOrigin(scheme + "://" + r.Host)
	if err != nil || normalized != requestOrigin {
		return false
	}
	return isLoopbackHost(parsed.Hostname())
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeRPCResponse(w http.ResponseWriter, status int, response Response) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(response) //nolint:errcheck // response write failure is terminal
}
