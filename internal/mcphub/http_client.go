package mcphub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
	"gemini-gravity/internal/protocol"
)

const (
	maxHTTPJSONBodyBytes = 16 * 1024 * 1024 // 16 MiB cap for direct JSON responses
	remoteHandshakeLimit = 15 * time.Second
)

type httpStatusError struct {
	Code int
	Msg  string
}

func (e *httpStatusError) Error() string {
	if e.Msg != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Code, e.Msg)
	}
	return fmt.Sprintf("HTTP %d (%s)", e.Code, http.StatusText(e.Code))
}

type jsonRPCRespFlex struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func idMatches(raw json.RawMessage, target int64) bool {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return false
	}
	want := strconv.FormatInt(target, 10)
	return s == want || s == `"`+want+`"`
}

func isNullOrEmptyID(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "" || s == "null"
}

func validateRemoteURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("empty remote MCP URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid remote MCP URL: %s", policy.SanitizeText(err.Error()))
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported remote MCP URL scheme %q (expected http or https)", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("remote MCP URL missing host")
	}
	return u, nil
}

// startRemoteClient connects to a remote MCP server via Streamable HTTP (2025-03-26+)
// or Legacy HTTP+SSE (2024-11-05), auto-negotiating when cfg.Type is omitted.
func startRemoteClient(name string, cfg config.MCPServerConfig) (DownstreamClient, string, error) {
	targetURL, err := validateRemoteURL(cfg.EffectiveURL())
	if err != nil {
		return nil, "", fmt.Errorf("server %q: %w", name, err)
	}
	headers := cfg.ResolvedHeaders()
	headerKeys := make([]string, 0, len(headers))
	for k := range headers {
		headerKeys = append(headerKeys, k)
	}

	ctx, cancel := context.WithTimeout(context.Background(), remoteHandshakeLimit)
	defer cancel()

	mode := strings.ToLower(strings.TrimSpace(cfg.Type))
	switch mode {
	case "sse":
		c, sseErr := startLegacySSEClient(ctx, name, targetURL, headers, buildHTTPClient(cfg, headerKeys))
		if sseErr != nil {
			return nil, "", sseErr
		}
		return c, "remote-sse", nil
	case "http", "streamable-http", "streamable_http":
		c, httpErr := startStreamableHTTPClient(ctx, name, targetURL.String(), headers, buildHTTPClient(cfg, headerKeys))
		if httpErr != nil {
			return nil, "", httpErr
		}
		return c, "remote-http", nil
	default:
		// Auto-negotiate per MCP transport specification: try Streamable HTTP POST initialize first,
		// falling back to Legacy HTTP+SSE GET handshake on HTTP 400 / 404 / 405.
		c, httpErr := startStreamableHTTPClient(ctx, name, targetURL.String(), headers, buildHTTPClient(cfg, headerKeys))
		if httpErr == nil {
			return c, "remote-http", nil
		}
		var stErr *httpStatusError
		if errors.As(httpErr, &stErr) && (stErr.Code == http.StatusBadRequest || stErr.Code == http.StatusNotFound || stErr.Code == http.StatusMethodNotAllowed) {
			sseClient, sseErr := startLegacySSEClient(ctx, name, targetURL, headers, buildHTTPClient(cfg, headerKeys))
			if sseErr == nil {
				return sseClient, "remote-sse", nil
			}
		}
		return nil, "", httpErr
	}
}

func listPaginatedTools(ctx context.Context, reqFn func(context.Context, string, any) (json.RawMessage, error)) ([]DownstreamTool, error) {
	const maxPages = 10
	var all []DownstreamTool
	seenCursors := make(map[string]bool, maxPages)
	cursor := ""

	for page := 0; page < maxPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := reqFn(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Tools      []DownstreamTool `json:"tools"`
			NextCursor string           `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, err
		}
		all = append(all, parsed.Tools...)
		next := strings.TrimSpace(parsed.NextCursor)
		if next == "" || seenCursors[next] {
			break
		}
		seenCursors[next] = true
		cursor = next
	}
	return all, nil
}

// streamableHTTPClient implements the MCP Streamable HTTP transport (single POST endpoint returning JSON or SSE).
type streamableHTTPClient struct {
	name     string
	endpoint string
	headers  map[string]string
	hc       *http.Client

	mu        sync.RWMutex
	sessionID string
	protoVer  string

	reinitMu sync.Mutex
	seq      atomic.Int64
	closed   atomic.Bool
}

func startStreamableHTTPClient(ctx context.Context, name, endpoint string, headers map[string]string, hc *http.Client) (*streamableHTTPClient, error) {
	c := &streamableHTTPClient{
		name:     name,
		endpoint: endpoint,
		headers:  headers,
		hc:       hc,
	}
	if err := c.initialize(ctx); err != nil {
		return nil, fmt.Errorf("mcp streamable-http initialize %q failed: %w", name, err)
	}
	return c, nil
}

func (c *streamableHTTPClient) initialize(ctx context.Context) error {
	c.mu.Lock()
	c.sessionID = ""
	c.protoVer = ""
	c.mu.Unlock()

	id := c.seq.Add(1)
	raw, err := c.postRPC(ctx, id, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "gemini-gravity-hub", "version": protocol.Version},
	}, false, false)
	if err != nil {
		return err
	}

	negotiatedVer := "2025-03-26"
	var initRes struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &initRes) == nil && strings.TrimSpace(initRes.ProtocolVersion) != "" {
		negotiatedVer = strings.TrimSpace(initRes.ProtocolVersion)
	}
	c.mu.Lock()
	c.protoVer = negotiatedVer
	c.mu.Unlock()

	// Send notifications/initialized (ignore harmless non-fatal errors on stateless endpoints).
	_, _ = c.postRPC(ctx, 0, "notifications/initialized", map[string]any{}, true, false)
	return nil
}

func (c *streamableHTTPClient) reinitialize(ctx context.Context, staleSession string) error {
	c.reinitMu.Lock()
	defer c.reinitMu.Unlock()

	c.mu.RLock()
	cur := c.sessionID
	c.mu.RUnlock()
	if cur != "" && cur != staleSession {
		// Another concurrent request already refreshed the session.
		return nil
	}
	initCtx, cancel := context.WithTimeout(ctx, remoteHandshakeLimit)
	defer cancel()
	return c.initialize(initCtx)
}

func (c *streamableHTTPClient) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.closed.Load() {
		return nil, fmt.Errorf("downstream remote mcp %q is closed", c.name)
	}
	id := c.seq.Add(1)
	return c.postRPC(ctx, id, method, params, false, true)
}

func (c *streamableHTTPClient) postRPC(ctx context.Context, id int64, method string, params any, isNotify bool, allowReinit bool) (json.RawMessage, error) {
	bodyObj := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		bodyObj["params"] = params
	}
	if !isNotify {
		bodyObj["id"] = id
	}
	payload, err := json.Marshal(bodyObj)
	if err != nil {
		return nil, err
	}

	c.mu.RLock()
	sessID := c.sessionID
	pVer := c.protoVer
	c.mu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("%s", policy.SanitizeText(err.Error()))
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if method != "initialize" {
		if sessID != "" {
			req.Header.Set("Mcp-Session-Id", sessID)
		}
		if pVer != "" {
			req.Header.Set("MCP-Protocol-Version", pVer)
		}
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s", policy.SanitizeText(err.Error()))
	}
	defer resp.Body.Close()

	// Transparent session recovery when remote server expired Mcp-Session-Id (HTTP 404 / 410).
	if (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone) && sessID != "" && allowReinit && method != "initialize" {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if reErr := c.reinitialize(ctx, sessID); reErr == nil {
			return c.postRPC(ctx, id, method, params, isNotify, false)
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		cleanMsg := policy.SanitizeText(strings.TrimSpace(string(errBytes)))
		return nil, &httpStatusError{Code: resp.StatusCode, Msg: cleanMsg}
	}

	if newSess := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); newSess != "" {
		c.mu.Lock()
		c.sessionID = newSess
		c.mu.Unlock()
	}

	if isNotify || resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, nil
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return decodeSSEResponse(resp.Body, id)
	}
	return decodeJSONResponse(resp.Body, id)
}

func decodeSSEResponse(body io.Reader, id int64) (json.RawMessage, error) {
	sr := newSSEReader(body)
	for {
		ev, err := sr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("remote SSE stream closed before receiving response for id=%d", id)
			}
			return nil, err
		}
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			continue
		}
		res, matched, rpcErr := matchRPCFrame([]byte(data), id)
		if rpcErr != nil {
			return nil, rpcErr
		}
		if matched {
			return res, nil
		}
	}
}

func decodeJSONResponse(body io.Reader, id int64) (json.RawMessage, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxHTTPJSONBodyBytes))
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty JSON-RPC response body")
	}
	res, matched, rpcErr := matchRPCFrame(trimmed, id)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if matched {
		return res, nil
	}
	return nil, fmt.Errorf("JSON-RPC response did not match request id=%d", id)
}

func matchRPCFrame(data []byte, id int64) (json.RawMessage, bool, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	if trimmed[0] == '[' {
		var batch []jsonRPCRespFlex
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return nil, false, fmt.Errorf("invalid JSON-RPC batch response: %v", err)
		}
		for _, item := range batch {
			if idMatches(item.ID, id) || (item.Error != nil && isNullOrEmptyID(item.ID)) {
				if item.Error != nil {
					return nil, true, fmt.Errorf("mcp error %d: %s", item.Error.Code, policy.SanitizeText(item.Error.Message))
				}
				return item.Result, true, nil
			}
		}
		return nil, false, nil
	}
	var single jsonRPCRespFlex
	if err := json.Unmarshal(trimmed, &single); err != nil {
		return nil, false, nil
	}
	if idMatches(single.ID, id) || (single.Error != nil && isNullOrEmptyID(single.ID)) {
		if single.Error != nil {
			return nil, true, fmt.Errorf("mcp error %d: %s", single.Error.Code, policy.SanitizeText(single.Error.Message))
		}
		return single.Result, true, nil
	}
	return nil, false, nil
}

func (c *streamableHTTPClient) ListTools(ctx context.Context) ([]DownstreamTool, error) {
	return listPaginatedTools(ctx, c.request)
}

func (c *streamableHTTPClient) CallTool(ctx context.Context, toolName string, args map[string]any) (*protocol.ToolResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := c.request(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	})
	if err != nil {
		return nil, err
	}
	var res protocol.ToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return protocol.TextResult(string(raw), nil), nil
	}
	return &res, nil
}

func (c *streamableHTTPClient) Alive() bool {
	return !c.closed.Load()
}

func (c *streamableHTTPClient) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.mu.RLock()
	sessID := c.sessionID
	pVer := c.protoVer
	c.mu.RUnlock()

	if sessID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.endpoint, nil)
		if err == nil {
			for k, v := range c.headers {
				req.Header.Set(k, v)
			}
			req.Header.Set("Mcp-Session-Id", sessID)
			if pVer != "" {
				req.Header.Set("MCP-Protocol-Version", pVer)
			}
			if resp, doErr := c.hc.Do(req); doErr == nil && resp != nil {
				_ = resp.Body.Close()
			}
		}
		cancel()
	}
	c.hc.CloseIdleConnections()
	return nil
}

// legacySSEClient implements the 2024-11-05 MCP HTTP+SSE transport (persistent GET stream + POST message URL).
type legacySSEClient struct {
	name      string
	baseURL   *url.URL
	headers   map[string]string
	hc        *http.Client
	streamCtx context.Context
	cancel    context.CancelFunc
	streamRes *http.Response

	epOnce  sync.Once
	epReady chan struct{}
	postURL string

	pendMu  sync.Mutex
	pending map[int64]chan jsonRPCRespFlex
	seq     atomic.Int64
	closed  atomic.Bool
}

func startLegacySSEClient(ctx context.Context, name string, baseURL *url.URL, headers map[string]string, hc *http.Client) (*legacySSEClient, error) {
	streamCtx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, baseURL.String(), nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%s", policy.SanitizeText(err.Error()))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := hc.Do(req)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("mcp sse connect %q failed: %s", name, policy.SanitizeText(err.Error()))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		_ = resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("mcp sse connect %q failed: HTTP %d: %s", name, resp.StatusCode, policy.SanitizeText(strings.TrimSpace(string(errBytes))))
	}

	c := &legacySSEClient{
		name:      name,
		baseURL:   baseURL,
		headers:   headers,
		hc:        hc,
		streamCtx: streamCtx,
		cancel:    cancel,
		streamRes: resp,
		epReady:   make(chan struct{}),
		pending:   make(map[int64]chan jsonRPCRespFlex),
	}
	go c.readSSELoop()

	select {
	case <-c.epReady:
		if c.postURL == "" {
			_ = c.Close()
			return nil, fmt.Errorf("mcp sse %q closed before announcing message endpoint", name)
		}
	case <-ctx.Done():
		_ = c.Close()
		return nil, fmt.Errorf("mcp sse %q timed out waiting for endpoint event: %w", name, ctx.Err())
	}

	_, err = c.request(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "gemini-gravity-hub", "version": protocol.Version},
	})
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("mcp sse initialize %q failed: %w", name, err)
	}
	_ = c.notify(ctx, "notifications/initialized", map[string]any{})
	return c, nil
}

func (c *legacySSEClient) readSSELoop() {
	defer func() {
		c.closed.Store(true)
		_ = c.streamRes.Body.Close()
		c.epOnce.Do(func() { close(c.epReady) })
		c.pendMu.Lock()
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.pendMu.Unlock()
	}()

	sr := newSSEReader(c.streamRes.Body)
	for {
		ev, err := sr.Next()
		if err != nil {
			return
		}
		switch ev.Event {
		case "endpoint":
			rawEP := strings.TrimSpace(ev.Data)
			if rawEP != "" {
				if ref, pErr := url.Parse(rawEP); pErr == nil {
					resolved := c.baseURL.ResolveReference(ref)
					if resolved.Scheme == "http" || resolved.Scheme == "https" {
						c.postURL = resolved.String()
					}
				}
			}
			c.epOnce.Do(func() { close(c.epReady) })
		case "message", "":
			data := strings.TrimSpace(ev.Data)
			if data == "" {
				continue
			}
			var resp jsonRPCRespFlex
			if json.Unmarshal([]byte(data), &resp) != nil {
				continue
			}
			c.pendMu.Lock()
			for id, ch := range c.pending {
				if idMatches(resp.ID, id) {
					delete(c.pending, id)
					ch <- resp
					break
				}
			}
			c.pendMu.Unlock()
		}
	}
}

func (c *legacySSEClient) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.closed.Load() {
		return nil, fmt.Errorf("downstream sse mcp %q is closed", c.name)
	}
	id := c.seq.Add(1)
	ch := make(chan jsonRPCRespFlex, 1)
	c.pendMu.Lock()
	c.pending[id] = ch
	c.pendMu.Unlock()

	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.postURL, bytes.NewReader(payload))
	if err != nil {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return nil, fmt.Errorf("%s", policy.SanitizeText(err.Error()))
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.hc.Do(req)
	if err != nil {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return nil, fmt.Errorf("%s", policy.SanitizeText(err.Error()))
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxHTTPJSONBodyBytes))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, policy.SanitizeText(strings.TrimSpace(string(respBody))))
	}

	// Some hybrid SSE servers return the JSON-RPC response directly on POST instead of pushing over GET SSE.
	if res, matched, rpcErr := matchRPCFrame(respBody, id); matched || rpcErr != nil {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		if rpcErr != nil {
			return nil, rpcErr
		}
		return res, nil
	}

	select {
	case rpcResp, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("downstream sse mcp %q disconnected", c.name)
		}
		if rpcResp.Error != nil {
			return nil, fmt.Errorf("mcp error %d: %s", rpcResp.Error.Code, policy.SanitizeText(rpcResp.Error.Message))
		}
		return rpcResp.Result, nil
	case <-ctx.Done():
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *legacySSEClient) notify(ctx context.Context, method string, params any) error {
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.postURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func (c *legacySSEClient) ListTools(ctx context.Context) ([]DownstreamTool, error) {
	return listPaginatedTools(ctx, c.request)
}

func (c *legacySSEClient) CallTool(ctx context.Context, toolName string, args map[string]any) (*protocol.ToolResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := c.request(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	})
	if err != nil {
		return nil, err
	}
	var res protocol.ToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return protocol.TextResult(string(raw), nil), nil
	}
	return &res, nil
}

func (c *legacySSEClient) Alive() bool {
	return !c.closed.Load()
}

func (c *legacySSEClient) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.cancel()
	if c.streamRes != nil && c.streamRes.Body != nil {
		_ = c.streamRes.Body.Close()
	}
	c.hc.CloseIdleConnections()
	return nil
}
