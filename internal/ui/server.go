package ui

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"gemini-gravity/internal/bridge"
	"gemini-gravity/internal/config"
	"gemini-gravity/internal/mcp"
	"gemini-gravity/internal/protocol"
)

//go:embed dashboard.html
var dashboardHTML []byte

const cookieName = "ggrav_ui_token"

// Backend abstracts either an in-process *bridge.Router (zero socket hop inside launchd daemon)
// or an out-of-process *bridge.Client.
type Backend interface {
	mcp.Backend
	Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error)
}

type routerBackend struct {
	router *bridge.Router
}

func (rb *routerBackend) ListTools(_ context.Context) ([]protocol.ToolSpec, error) {
	return rb.router.ListTools(), nil
}

func (rb *routerBackend) CallTool(ctx context.Context, name string, args map[string]any) (*protocol.ToolResult, error) {
	return rb.router.CallTool(ctx, name, args), nil
}

func (rb *routerBackend) Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	resp := rb.router.DispatchRPC(ctx, protocol.RPCRequest{ID: "ui", Method: method, Params: params})
	if resp.Error != "" {
		return nil, fmt.Errorf("%s", resp.Error)
	}
	return json.Marshal(resp.Result)
}

// Server hosts the loopback-only local visual console (ggrav ui) and SSE live audit stream on 127.0.0.1.
type Server struct {
	paths   config.Paths
	backend Backend

	tokMu        sync.RWMutex
	token        string
	tokenFile    string
	tokenModTime time.Time
}

// GenerateToken creates a 128-bit CSPRNG hex session token.
func GenerateToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// LoadOrCreateToken reads a persistent 0600 local UI session token from disk or creates one atomically.
func LoadOrCreateToken(tokenFile string, rotate bool) (string, error) {
	if tokenFile != "" && !rotate {
		if raw, err := os.ReadFile(tokenFile); err == nil {
			tok := strings.TrimSpace(string(raw))
			if len(tok) >= 24 {
				_ = os.Chmod(tokenFile, 0o600)
				return tok, nil
			}
		}
	}
	tok, err := GenerateToken()
	if err != nil {
		return "", err
	}
	if tokenFile != "" {
		if err := os.MkdirAll(filepath.Dir(tokenFile), 0o700); err != nil {
			return "", err
		}
		tmp := tokenFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(tok+"\n"), 0o600); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, tokenFile); err != nil {
			return "", err
		}
	}
	return tok, nil
}

func NewServer(paths config.Paths, client *bridge.Client, token string) (*Server, error) {
	return newServerWithBackend(paths, client, token, "")
}

// NewRouterServer binds the local UI server directly to an in-process *bridge.Router inside runDaemon.
func NewRouterServer(paths config.Paths, router *bridge.Router, token string) (*Server, error) {
	return newServerWithBackend(paths, &routerBackend{router: router}, token, paths.UITokenFile)
}

func newServerWithBackend(paths config.Paths, backend Backend, token string, tokenFile string) (*Server, error) {
	if strings.TrimSpace(token) == "" {
		tok, err := GenerateToken()
		if err != nil {
			return nil, err
		}
		token = tok
	}
	s := &Server{
		paths:     paths,
		backend:   backend,
		token:     token,
		tokenFile: tokenFile,
	}
	if tokenFile != "" {
		if fi, err := os.Stat(tokenFile); err == nil {
			s.tokenModTime = fi.ModTime()
		}
	}
	return s, nil
}

func (s *Server) currentToken() string {
	if s.tokenFile != "" {
		if fi, err := os.Stat(s.tokenFile); err == nil {
			s.tokMu.RLock()
			same := fi.ModTime().Equal(s.tokenModTime)
			s.tokMu.RUnlock()
			if !same {
				if raw, rErr := os.ReadFile(s.tokenFile); rErr == nil {
					if next := strings.TrimSpace(string(raw)); len(next) >= 24 {
						s.tokMu.Lock()
						s.token = next
						s.tokenModTime = fi.ModTime()
						s.tokMu.Unlock()
					}
				}
			}
		}
	}
	s.tokMu.RLock()
	defer s.tokMu.RUnlock()
	return s.token
}

func (s *Server) Token() string { return s.currentToken() }

// Handler builds the HTTP mux with strict token & CSRF origin protection.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/status", s.requireUIAuth(s.handleStatus))
	mux.HandleFunc("/api/logs", s.requireUIAuth(s.handleLogs))
	mux.HandleFunc("/api/events", s.requireUIAuth(s.handleSSE))
	mux.HandleFunc("/api/snapshots", s.requireUIAuth(s.handleSnapshots))
	mux.HandleFunc("/api/snapshots/diff", s.requireUIAuth(s.handleSnapshotDiff))
	mux.HandleFunc("/api/revert", s.requireUIAuth(s.handleRevert))
	mux.HandleFunc("/api/roots", s.requireUIAuth(s.handleRoots))
	mux.HandleFunc("/api/setup", s.requireUIAuth(s.handleSetup))
	mux.HandleFunc("/api/checkpoint", s.requireUIAuth(s.handleCheckpoint))
	mux.HandleFunc("/api/mcp/servers", s.requireUIAuth(s.handleMCPServers))
	mux.HandleFunc("/api/hub/refresh", s.requireUIAuth(s.handleHubRefresh))
	return mux
}

// Listen binds strictly to 127.0.0.1:<port> so the console is never exposed on LAN/WAN interfaces.
func (s *Server) Listen(port int) (net.Listener, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, err
	}
	return ln, nil
}

func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	httpSrv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()
	err := httpSrv.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func (s *Server) constantTimeMatch(candidate string) bool {
	tok := s.currentToken()
	if len(candidate) != len(tok) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(tok)) == 1
}

func (s *Server) extractBearerOrQuery(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if q := strings.TrimSpace(r.URL.Query().Get("token")); q != "" {
		return q
	}
	return ""
}

func (s *Server) isAuthenticatedUI(r *http.Request) bool {
	if tok := s.extractBearerOrQuery(r); tok != "" && s.constantTimeMatch(tok) {
		return true
	}
	c, err := r.Cookie(cookieName)
	if err == nil && s.constantTimeMatch(c.Value) {
		// On state-mutating cookie requests, verify same-host Origin if present.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if orig := r.Header.Get("Origin"); orig != "" {
				expected1 := "http://" + r.Host
				expected2 := "https://" + r.Host
				if orig != expected1 && orig != expected2 {
					return false
				}
			}
		}
		return true
	}
	return false
}

func (s *Server) requireUIAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Reject DNS rebinding attempts where Host is not localhost / 127.0.0.1.
		hostOnly := r.Host
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			hostOnly = h
		}
		if hostOnly != "" && hostOnly != "127.0.0.1" && hostOnly != "localhost" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden host header"})
			return
		}
		if !s.isAuthenticatedUI(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized: launch via 'ggrav ui' with valid session token"})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if qTok := strings.TrimSpace(r.URL.Query().Get("token")); qTok != "" {
		if !s.constantTimeMatch(qTok) {
			http.Error(w, "Invalid session token", http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     cookieName,
			Value:    s.currentToken(),
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	if !s.isAuthenticatedUI(r) {
		http.Error(w, "Unauthorized — run 'ggrav ui' in Terminal to open an authenticated session.", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(dashboardHTML)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(bridge.WithInternalUIContext(r.Context()), 3*time.Second)
	defer cancel()

	var daemonSt map[string]any
	if raw, err := s.backend.Call(ctx, "status", nil); err == nil {
		_ = json.Unmarshal(raw, &daemonSt)
	}
	var roots []string
	if daemonSt != nil {
		if dr, ok := daemonSt["allowed_roots"].([]any); ok {
			for _, v := range dr {
				if rs, ok := v.(string); ok {
					roots = append(roots, rs)
				}
			}
		}
	}
	if len(roots) == 0 {
		if cfg, _ := config.ReadConfigReadOnly(s.paths); cfg != nil {
			roots = cfg.AllowedRoots
		}
	}
	var hubOverview string
	if res, err := s.backend.CallTool(ctx, "hub_list", map[string]any{}); err == nil && len(res.Content) > 0 {
		hubOverview = res.Content[0].Text
	}
	shortRoots := make([]string, 0, len(roots))
	for _, rt := range roots {
		shortRoots = append(shortRoots, config.TildePath(rt))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"daemon":        daemonSt,
		"allowed_roots": shortRoots,
		"hub_overview":  hubOverview,
	})
}

func (s *Server) fetchLogsRPC(ctx context.Context, params map[string]any) ([]map[string]any, int64, error) {
	raw, err := s.backend.Call(ctx, "logs", params)
	if err != nil {
		return nil, 0, err
	}
	var resp struct {
		Entries    []map[string]any `json:"entries"`
		NextOffset int64            `json:"next_offset"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, 0, err
	}
	return resp.Entries, resp.NextOffset, nil
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		if n, err := strconv.Atoi(lStr); err == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	entries, _, err := s.fetchLogsRPC(ctx, map[string]any{"limit": limit})
	if err != nil {
		entries, _ = ReadRecentAuditEntries(s.paths.AuditLogFile, limit)
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher.Flush()

	initCtx, initCancel := context.WithTimeout(r.Context(), 2*time.Second)
	_, offset, initErr := s.fetchLogsRPC(initCtx, map[string]any{"limit": 1})
	initCancel()
	if initErr != nil {
		if fi, err := os.Stat(s.paths.AuditLogFile); err == nil {
			offset = fi.Size()
		}
	}

	ticker := time.NewTicker(350 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			pCtx, pCancel := context.WithTimeout(r.Context(), 2*time.Second)
			entries, nextOff, err := s.fetchLogsRPC(pCtx, map[string]any{"offset": offset})
			pCancel()
			if err != nil {
				continue
			}
			offset = nextOff
			if len(entries) == 0 {
				continue
			}
			for _, e := range entries {
				b, mErr := json.Marshal(e)
				if mErr == nil {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", string(b))
				}
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(bridge.WithInternalUIContext(r.Context()), 3*time.Second)
	defer cancel()
	res, err := s.backend.CallTool(ctx, "undo_patch", map[string]any{"limit": 30})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var snaps any = []any{}
	if res.Meta != nil && res.Meta["snapshots"] != nil {
		snaps = res.Meta["snapshots"]
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshots": snaps})
}

func (s *Server) handleSnapshotDiff(w http.ResponseWriter, r *http.Request) {
	snapID := strings.TrimSpace(r.URL.Query().Get("id"))
	if snapID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id query parameter is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	raw, err := s.backend.Call(ctx, "snapshots/diff", map[string]any{"snapshot_id": snapID})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if r.Method == http.MethodGet {
		raw, err := s.backend.Call(ctx, "setup/inspect", nil)
		if err != nil {
			cfg, _ := config.ReadConfigReadOnly(s.paths)
			var roots []string
			if cfg != nil {
				roots = cfg.AllowedRoots
			}
			writeJSON(w, http.StatusOK, map[string]any{"setup": config.InspectSetupEnvironment(s.paths, roots)})
			return
		}
		var out any
		_ = json.Unmarshal(raw, &out)
		writeJSON(w, http.StatusOK, out)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET or POST required"})
		return
	}
	var params map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&params); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
		return
	}
	act, _ := params["action"].(string)
	var rpcMethod string
	switch act {
	case "allow_roots":
		rpcMethod = "roots/allow"
	case "import_mcp":
		rpcMethod = "setup/import_mcp"
	case "reveal_skill", "copy_stdio":
		rpcMethod = "setup/action"
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown setup action"})
		return
	}
	raw, err := s.backend.Call(ctx, rpcMethod, params)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRevert(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	var body struct {
		SnapshotID string `json:"snapshot_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&body); err != nil || strings.TrimSpace(body.SnapshotID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "snapshot_id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	res, err := s.backend.CallTool(bridge.WithInternalUIContext(ctx), "undo_patch", map[string]any{"snapshot_id": body.SnapshotID})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	msg := ""
	if len(res.Content) > 0 {
		msg = res.Content[0].Text
	}
	if res.IsError {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": msg})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": strings.Split(msg, "\n")[0]})
}

func (s *Server) handleRoots(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	var body struct {
		AllowedRoots []string `json:"allowed_roots"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
		return
	}
	cleaned := make([]string, 0, len(body.AllowedRoots))
	seen := make(map[string]bool)
	for _, rt := range body.AllowedRoots {
		t := strings.TrimSpace(rt)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		cleaned = append(cleaned, t)
	}
	if len(cleaned) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "at least one allowed_root is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if _, err := s.backend.Call(ctx, "roots/set", map[string]any{"allowed_roots": cleaned}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"allowed_roots": cleaned})
}

func (s *Server) handleCheckpoint(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if r.Method == http.MethodGet {
		raw, err := s.backend.Call(ctx, "checkpoint/get", nil)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		var st any
		_ = json.Unmarshal(raw, &st)
		writeJSON(w, http.StatusOK, st)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET or POST required"})
		return
	}
	var body struct {
		Clear     bool `json:"clear"`
		ResetTurn bool `json:"reset_turn"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body)
	if body.Clear {
		if _, err := s.backend.Call(ctx, "checkpoint/clear", nil); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
	}
	if body.ResetTurn {
		if _, err := s.backend.Call(ctx, "turn/reset", nil); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
	}
	raw, _ := s.backend.Call(ctx, "checkpoint/get", nil)
	var st any
	_ = json.Unmarshal(raw, &st)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleMCPServers(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if r.Method == http.MethodGet {
		raw, err := s.backend.Call(ctx, "mcp/list", nil)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		var out any
		_ = json.Unmarshal(raw, &out)
		writeJSON(w, http.StatusOK, out)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET or POST required"})
		return
	}
	var params map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&params); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
		return
	}
	raw, err := s.backend.Call(ctx, "mcp/mutate", params)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleHubRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	ctx, cancel := context.WithTimeout(bridge.WithInternalUIContext(r.Context()), 25*time.Second)
	defer cancel()
	res, err := s.backend.CallTool(ctx, "hub_list", map[string]any{"refresh": true})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	txt := ""
	if len(res.Content) > 0 {
		txt = res.Content[0].Text
	}
	writeJSON(w, http.StatusOK, map[string]any{"overview": txt})
}

// ReadRecentAuditEntries reads up to limit trailing JSONL audit objects from auditFile.
func ReadRecentAuditEntries(auditFile string, limit int) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 50
	}
	f, err := os.Open(auditFile)
	if err != nil {
		if os.IsNotExist(err) {
			return []map[string]any{}, nil
		}
		return nil, err
	}
	defer f.Close()

	// Seek near tail (up to last 512 KiB) so reading stays O(1) even on a 10 MiB log file.
	if fi, stErr := f.Stat(); stErr == nil && fi.Size() > 512*1024 {
		_, _ = f.Seek(fi.Size()-512*1024, io.SeekStart)
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 2*1024*1024)
	var all []map[string]any
	for sc.Scan() {
		ln := strings.TrimSpace(sc.Text())
		if ln == "" || ln[0] != '{' {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(ln), &obj) == nil {
			all = append(all, obj)
		}
	}
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	return all, nil
}

func writeJSON(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}
