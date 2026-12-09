package tmcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/nexssp/transportai/tmcp"
)

func TestConcurrentRegistration(t *testing.T) {
	t.Parallel()

	srv := tmcp.New("concurrent", "1.0.0")

	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()

			uri := fmt.Sprintf("resource://%d", n)

			srv.RegisterResource(tmcp.Resource{URI: uri, Name: uri})
			srv.RegisterTemplate(tmcp.ResourceTemplate{
				URITemplate: fmt.Sprintf("templates://%d", n),
				Name:        fmt.Sprintf("T%d", n),
			})
			srv.RegisterPrompt(tmcp.PromptTemplate{
				Name: fmt.Sprintf("prompt-%d", n),
			})
			srv.SetCompletionResolver(func(context.Context, string, string, string, string) ([]string, error) {
				return nil, nil
			})
		}(i)
	}

	wg.Wait()
}

func TestConcurrentHTTPRequests(t *testing.T) {
	t.Setenv(tmcp.HTTPBearerTokenEnv, testHTTPBearerToken)

	srv := newTestServer(t, "http-concurrent", addAction())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	const workers = 20
	var wg sync.WaitGroup
	wg.Add(workers)

	for i := range workers {
		go func(n int) {
			defer wg.Done()

			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      n,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "math.add",
					"arguments": map[string]any{
						"a": n,
						"b": 1,
					},
				},
			})

			req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/mcp/message", bytes.NewReader(payload))
			if reqErr != nil {
				t.Errorf("request %d build failed: %v", n, reqErr)
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testHTTPBearerToken)

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("request %d failed: %v", n, err)
				return
			}
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Errorf("request %d: expected 200, got %d", n, resp.StatusCode)
			}
		}(i)
	}

	wg.Wait()
}

func TestConcurrentTemplateListAndRegistration(t *testing.T) {
	t.Setenv(tmcp.HTTPBearerTokenEnv, testHTTPBearerToken)
	srv := newTestServer(t, "template-concurrent")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	const workers, iterations = 8, 20
	var wg sync.WaitGroup
	wg.Add(workers)
	for worker := range workers {
		go func() {
			defer wg.Done()
			for iteration := range iterations {
				srv.RegisterTemplate(tmcp.ResourceTemplate{
					URITemplate: fmt.Sprintf("templates://%d/%d", worker, iteration),
				})
				payload, err := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      iteration,
					"method":  "resources/templates/list",
				})
				if err != nil {
					t.Errorf("marshal request: %v", err)
					return
				}
				request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/mcp/message", bytes.NewReader(payload))
				if err != nil {
					t.Errorf("build request: %v", err)
					return
				}
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Authorization", "Bearer "+testHTTPBearerToken)
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Errorf("send request: %v", err)
					return
				}
				_, readErr := io.Copy(io.Discard, response.Body)
				closeErr := response.Body.Close()
				if readErr != nil || closeErr != nil {
					t.Errorf("consume response: read=%v close=%v", readErr, closeErr)
					return
				}
				if response.StatusCode != http.StatusOK {
					t.Errorf("status = %d, want %d", response.StatusCode, http.StatusOK)
					return
				}
			}
		}()
	}
	wg.Wait()
}
