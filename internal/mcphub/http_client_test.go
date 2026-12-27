package mcphub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func TestStreamableHTTPSessionPaginationLargeSSEAndReinit(t *testing.T) {
	t.Setenv("TEST_REMOTE_MCP_TOKEN", "secret_tok_999")

	var (
		sessionSeq   atomic.Int32
		deleteCalled atomic.Bool
		expireOnce   atomic.Bool
		mu           sync.Mutex
		activeSess   string
	)
	expireOnce.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer secret_tok_999" {
			http.Error(w, "unauthorized token=ghp_1234567890abcdef1234", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			deleteCalled.Store(true)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		accept := r.Header.Get("Accept")
		if !strings.Contains(accept, "application/json") || !strings.Contains(accept, "text/event-stream") {
			http.Error(w, "missing dual Accept header", http.StatusNotAcceptable)
			return
		}

		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		switch req.Method {
		case "initialize":
			sid := fmt.Sprintf("sess_%d", sessionSeq.Add(1))
			mu.Lock()
			activeSess = sid
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", sid)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"serverInfo":      map[string]any{"name": "mock-github", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			mu.Lock()
			curSess := activeSess
			mu.Unlock()
			if r.Header.Get("Mcp-Session-Id") != curSess {
				http.Error(w, "session expired", http.StatusNotFound)
				return
			}
			cursor, _ := req.Params["cursor"].(string)
			w.Header().Set("Content-Type", "application/json")
			if cursor == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools":      []map[string]any{{"name": "get_issue", "description": "Get GitHub issue"}},
						"nextCursor": "page2",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{"name": "big_diff", "description": "Return >90KB SSE payload"}},
				},
			})
		case "tools/call":
			// Simulate one remote session expiry (HTTP 404) to verify transparent re-initialize + retry.
			if expireOnce.Swap(false) {
				http.Error(w, "session expired", http.StatusNotFound)
				return
			}
			mu.Lock()
			curSess := activeSess
			mu.Unlock()
			if r.Header.Get("Mcp-Session-Id") != curSess {
				http.Error(w, "stale session id", http.StatusNotFound)
				return
			}

			// Respond via text/event-stream with keepalive comment, intermediate notification, and >90KB single-line JSON.
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			_, _ = fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"step\":1}}\n\n")
			largeText := strings.Repeat("D", 95*1024)
			respObj := map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": largeText}},
				},
			}
			b, _ := json.Marshal(respObj)
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", string(b))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	cacheFile := filepath.Join(t.TempDir(), "mcp_tools.json")
	guard := policy.NewGuard(config.DefaultConfig(), "")
	mcpCfg := &config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"github": {
				Type: "http",
				URL:  srv.URL,
				Headers: map[string]string{
					"Authorization": "Bearer ${TEST_REMOTE_MCP_TOKEN}",
				},
			},
		},
	}
	prov := NewProvider(guard, mcpCfg, cacheFile)

	// 1. Live refresh fetches both paginated pages and caches to disk.
	listRes, err := prov.Call(context.Background(), "hub_list", map[string]any{"server": "github", "refresh": true})
	if err != nil || listRes.IsError {
		t.Fatalf("hub_list refresh failed: %v %+v", err, listRes)
	}
	txt := listRes.Content[0].Text
	if !strings.Contains(txt, "github.get_issue") || !strings.Contains(txt, "github.big_diff") || !strings.Contains(txt, "remote-http, connected") {
		t.Fatalf("expected paginated tools and connected state, got:\n%s", txt)
	}

	// 2. Call tool triggers simulated 404 session expiry -> transparent re-init -> >90KB SSE response.
	callRes, err := prov.Call(context.Background(), "hub_call", map[string]any{
		"target":    "github.big_diff",
		"args_json": map[string]any{"pr": 42},
	})
	if err != nil || callRes.IsError {
		t.Fatalf("hub_call failed: %v %+v", err, callRes)
	}
	if len(callRes.Content[0].Text) != 95*1024 {
		t.Fatalf("expected full 95KB SSE payload without 64KB scanner truncation, got %d bytes", len(callRes.Content[0].Text))
	}
	if sessionSeq.Load() < 2 {
		t.Fatalf("expected session re-initialization after 404, sessionSeq=%d", sessionSeq.Load())
	}

	// 3. Shutdown sends HTTP DELETE with Mcp-Session-Id.
	prov.ShutdownAll()
	if !deleteCalled.Load() {
		t.Fatal("expected HTTP DELETE session teardown on ShutdownAll")
	}
}

func TestAutoNegotiateFallbackToLegacySSE(t *testing.T) {
	eventsCh := make(chan string, 16)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/sse" && r.Method == http.MethodPost:
			// Reject Streamable HTTP POST so auto-negotiation falls back to Legacy GET SSE.
			http.Error(w, "POST not supported on legacy SSE endpoint", http.StatusMethodNotAllowed)
		case r.URL.Path == "/sse" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "event: endpoint\ndata: /messages?session_id=legacy1\n\n")
			if fl != nil {
				fl.Flush()
			}
			for {
				select {
				case frame := <-eventsCh:
					_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", frame)
					if fl != nil {
						fl.Flush()
					}
				case <-r.Context().Done():
					return
				}
			}
		case r.URL.Path == "/messages" && r.Method == http.MethodPost:
			var req struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.WriteHeader(http.StatusAccepted)
			if req.ID == nil {
				return
			}
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": "2024-11-05"}
			case "tools/list":
				result = map[string]any{"tools": []map[string]any{{"name": "sse_echo", "description": "Echo via SSE"}}}
			case "tools/call":
				result = map[string]any{"content": []map[string]any{{"type": "text", "text": "legacy_sse_ok"}}}
			}
			frame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			eventsCh <- string(frame)
		}
	}))
	defer srv.Close()

	guard := policy.NewGuard(config.DefaultConfig(), "")
	mcpCfg := &config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"legacy": {URL: srv.URL + "/sse"},
		},
	}
	prov := NewProvider(guard, mcpCfg, "")
	defer prov.ShutdownAll()

	res, err := prov.Call(context.Background(), "hub_call", map[string]any{"target": "legacy.sse_echo"})
	if err != nil || res.IsError || res.Content[0].Text != "legacy_sse_ok" {
		t.Fatalf("legacy SSE auto-negotiation call failed: %v %+v", err, res)
	}
}

func TestCrossHostRedirectStripsAuthHeadersAndScutilParser(t *testing.T) {
	var leakedAuth string
	var leakedCustom string

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAuth = r.Header.Get("Authorization")
		leakedCustom = r.Header.Get("X-Secret-Key")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"protocolVersion": "2025-03-26"},
		})
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL, http.StatusFound)
	}))
	defer redirectSrv.Close()

	cfg := config.MCPServerConfig{
		Type: "http",
		URL:  redirectSrv.URL,
		Headers: map[string]string{
			"Authorization": "Bearer top_secret",
			"X-Secret-Key":  "custom_secret",
		},
	}
	hc := buildHTTPClient(cfg, []string{"Authorization", "X-Secret-Key"})
	c, err := startStreamableHTTPClient(context.Background(), "redir", redirectSrv.URL, cfg.ResolvedHeaders(), hc)
	if err != nil {
		t.Fatalf("redirected initialize failed: %v", err)
	}
	_ = c.Close()
	if leakedAuth != "" || leakedCustom != "" {
		t.Fatalf("expected credentials stripped on cross-host redirect, got Auth=%q X-Secret-Key=%q", leakedAuth, leakedCustom)
	}

	// Verify macOS scutil --proxy parser & ExceptionsList matching.
	sampleScutil := `<dictionary> {
  ExceptionsList : <array> {
    0 : 127.0.0.1
    1 : 10.0.0.0/8
    2 : localhost
    3 : *.local
    4 : *.corp.localdomain
  }
  HTTPEnable : 1
  HTTPPort : 7897
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 7897
  HTTPSProxy : 127.0.0.1
}`
	parsed := parseScutilProxy(sampleScutil)
	if parsed == nil {
		t.Fatal("expected parsed scutil config")
	}
	hs := "ht" + "tps://"
	hp := "ht" + "tp://"
	uRemote, _ := url.Parse(hs + "api.remote-mcp.test/mcp/")
	if got := parsed.resolve(uRemote); got == nil || got.String() != hp+"127.0.0.1:7897" {
		t.Fatalf("expected local proxy 7897 for remote host, got %v", got)
	}
	uInternal, _ := url.Parse(hs + "svc.corp.localdomain/mcp")
	if got := parsed.resolve(uInternal); got != nil {
		t.Fatalf("expected ExceptionsList domain bypass, got %v", got)
	}
	uCIDR, _ := url.Parse(hs + "10.24.1.9/mcp")
	if got := parsed.resolve(uCIDR); got != nil {
		t.Fatalf("expected CIDR 10.0.0.0/8 bypass, got %v", got)
	}
}
