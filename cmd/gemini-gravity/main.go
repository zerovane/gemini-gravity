package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"gemini-gravity/internal/bridge"
	"gemini-gravity/internal/config"
	"gemini-gravity/internal/mcp"
	"gemini-gravity/internal/protocol"
	"gemini-gravity/internal/ui"
)

type localBackend struct {
	router *bridge.Router
}

func (l *localBackend) ListTools(_ context.Context) ([]protocol.ToolSpec, error) {
	return l.router.ListTools(), nil
}

func (l *localBackend) CallTool(ctx context.Context, name string, args map[string]any) (*protocol.ToolResult, error) {
	return l.router.CallTool(ctx, name, args), nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1][0] != '-' {
		switch os.Args[1] {
		case "daemon":
			runDaemon()
			return
		case "call":
			runCall(os.Args[2:])
			return
		case "tools":
			runTools()
			return
		case "status":
			runControl("status")
			return
		case "reload":
			runControl("reload")
			return
		case "doctor":
			runDoctor()
			return
		case "setup", "init":
			runSetup(os.Args[2:])
			return
		case "allow":
			runAllow(os.Args[2:])
			return
		case "ui":
			runUI(os.Args[2:])
			return
		case "logs":
			runLogs(os.Args[2:])
			return
		case "uninstall":
			purge := len(os.Args) > 2 && os.Args[2] == "--purge"
			runUninstall(purge)
			return
		case "version":
			fmt.Printf("%s %s\n", mcp.ServerName, protocol.Version)
			return
		default:
			fmt.Fprintf(os.Stderr, "unknown subcommand %q\nusage: gemini-gravity [--transport stdio] | setup | allow <dir...> | ui [--port N] [--no-open] [--foreground] [--rotate-token] | logs [-n N] [-f] | call <tool> [json|--stdin] | tools | status | reload | doctor | daemon | uninstall [--purge] | version\n", os.Args[1])
			os.Exit(2)
		}
	}

	transport := flag.String("transport", "stdio", "MCP transport (stdio)")
	direct := flag.Bool("direct", false, "Run tools in-process instead of bridging to host daemon")
	flag.Parse()

	if *transport != "stdio" {
		fmt.Fprintf(os.Stderr, "unsupported MCP server transport %q (expected stdio)\n", *transport)
		os.Exit(2)
	}

	runStdio(*direct)
}

func runDaemon() {
	paths := config.ResolvePaths()
	cfg, err := config.LoadOrInitConfig(paths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config failed: %v\n", err)
		os.Exit(1)
	}
	mcpCfg, err := config.LoadOrInitMCPConfig(paths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load mcp.json failed: %v\n", err)
		os.Exit(1)
	}

	router := bridge.NewRouter(paths, cfg, mcpCfg)
	daemon := bridge.NewDaemon(router, paths.SocketPath)
	daemon.SetFallbackDir(paths.FallbackDir)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.UIEnabled {
		tok, tokErr := ui.LoadOrCreateToken(paths.UITokenFile, false)
		if tokErr == nil {
			uiSrv, uiErr := ui.NewRouterServer(paths, router, tok)
			if uiErr == nil {
				uiLn, lnErr := uiSrv.Listen(cfg.UIPort)
				if lnErr != nil {
					uiLn, lnErr = uiSrv.Listen(0)
				}
				if lnErr == nil {
					uiURL := "htt" + "p://" + uiLn.Addr().String()
					router.SetUIAccess(uiURL, func(rotate bool) (string, error) {
						return ui.LoadOrCreateToken(paths.UITokenFile, rotate)
					})
					fmt.Fprintf(os.Stderr, "[gemini-gravity] resident local console listening on %s\n", uiURL)
					go func() {
						_ = uiSrv.Serve(ctx, uiLn)
					}()
				} else {
					fmt.Fprintf(os.Stderr, "[gemini-gravity] warning: resident console bind failed: %v\n", lnErr)
				}
			}
		}
	}

	fmt.Fprintf(os.Stderr, "[gemini-gravity] host-bridge listening on %s (fallback: %s)\n", paths.SocketPath, paths.FallbackDir)
	if err := daemon.Serve(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "daemon error: %v\n", err)
		os.Exit(1)
	}
}

func runStdio(direct bool) {
	paths := config.ResolvePaths()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var backend mcp.Backend
	if direct {
		cfg, err := config.LoadOrInitConfig(paths)
		if err != nil {
			fmt.Fprintf(os.Stderr, "load config failed: %v\n", err)
			os.Exit(1)
		}
		mcpCfg, err := config.LoadOrInitMCPConfig(paths)
		if err != nil {
			fmt.Fprintf(os.Stderr, "load mcp.json failed: %v\n", err)
			os.Exit(1)
		}
		router := bridge.NewRouter(paths, cfg, mcpCfg)
		defer router.Shutdown()
		backend = &localBackend{router: router}
	} else {
		client := bridge.NewClientWithFallback(paths.SocketPath, paths.FallbackDir)
		defer client.Close()
		backend = client
	}

	srv := mcp.NewStdioServer(backend, os.Stdin, os.Stdout)
	if err := srv.Serve(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "stdio server error: %v\n", err)
		os.Exit(1)
	}
}

func runCall(rawArgs []string) {
	if len(rawArgs) == 0 {
		fmt.Fprintln(os.Stderr, "usage: ggrav call <tool_name> ['{\"key\":\"val\"}' | --stdin] [--raw] [--timeout 24]")
		os.Exit(2)
	}
	toolName := ""
	jsonArg := ""
	fromStdin := false
	rawOut := false
	timeoutSec := 24

	for i := 0; i < len(rawArgs); i++ {
		a := rawArgs[i]
		switch a {
		case "--stdin":
			fromStdin = true
		case "--raw":
			rawOut = true
		case "--timeout":
			if i+1 < len(rawArgs) {
				i++
				_, _ = fmt.Sscanf(rawArgs[i], "%d", &timeoutSec)
			}
		default:
			if strings.HasPrefix(a, "-") && toolName == "" {
				fmt.Fprintf(os.Stderr, "unknown flag %q\n", a)
				os.Exit(2)
			}
			if toolName == "" {
				toolName = a
			} else if jsonArg == "" {
				jsonArg = a
			}
		}
	}
	if toolName == "" {
		fmt.Fprintln(os.Stderr, "error: tool_name is required")
		os.Exit(2)
	}
	if fromStdin {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read stdin failed: %v\n", err)
			os.Exit(1)
		}
		jsonArg = strings.TrimSpace(string(b))
	}

	parsedArgs := map[string]any{}
	if strings.TrimSpace(jsonArg) != "" {
		if err := json.Unmarshal([]byte(jsonArg), &parsedArgs); err != nil {
			fmt.Fprintf(os.Stderr, "invalid JSON arguments: %v\n", err)
			os.Exit(2)
		}
	}

	if timeoutSec <= 0 {
		timeoutSec = 24
	}
	paths := config.ResolvePaths()
	client := bridge.NewClientWithFallback(paths.SocketPath, paths.FallbackDir)
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	defer cancel()

	res, err := client.CallTool(ctx, toolName, parsedArgs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "call %s failed: %v\n", toolName, err)
		os.Exit(1)
	}

	if rawOut {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		if res.IsError {
			os.Exit(1)
		}
		return
	}

	var out strings.Builder
	for i, c := range res.Content {
		if i > 0 {
			out.WriteByte('\n')
		}
		if c.Type == "text" {
			out.WriteString(c.Text)
		} else {
			b, _ := json.Marshal(c)
			out.Write(b)
		}
	}
	text := out.String()
	if res.IsError {
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		fmt.Fprint(os.Stderr, text)
		os.Exit(1)
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	fmt.Print(text)
}

func runTools() {
	paths := config.ResolvePaths()
	client := bridge.NewClientWithFallback(paths.SocketPath, paths.FallbackDir)
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	tools, err := client.ListTools(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "list tools failed: %v\n", err)
		os.Exit(1)
	}
	for _, t := range tools {
		fmt.Printf("- %-16s %s\n", t.Name, t.Description)
	}
}

func runControl(method string) {
	paths := config.ResolvePaths()
	client := bridge.NewClientWithFallback(paths.SocketPath, paths.FallbackDir)
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	raw, err := client.Call(ctx, method, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s failed: %v\n", method, err)
		os.Exit(1)
	}
	var pretty any
	_ = json.Unmarshal(raw, &pretty)
	b, _ := json.MarshalIndent(pretty, "", "  ")
	fmt.Println(string(b))
}

func runDoctor() {
	paths := config.ResolvePaths()
	envHome, _ := os.UserHomeDir()
	sandboxed := config.IsSandboxedHome(envHome)

	cfg, cfgErr := config.ReadConfigReadOnly(paths)
	mcpCfg, mcpErr := config.ReadMCPConfigReadOnly(paths)

	_, wakeErr := os.Lstat(filepath.Join(paths.FallbackDir, "wake.fifo"))
	report := map[string]any{
		"version":        protocol.Version,
		"home_dir":       paths.HomeDir,
		"socket_path":    paths.SocketPath,
		"fallback_dir":   paths.FallbackDir,
		"fallback_ready": wakeErr == nil,
		"config_ok":      cfgErr == nil,
		"mcp_config_ok":  mcpErr == nil,
		"daemon_running": false,
	}
	if sandboxed {
		report["sandboxed_client"] = true
	}
	if cfg != nil {
		report["allowed_roots"] = cfg.AllowedRoots
	}
	if mcpCfg != nil {
		report["downstream_mcps"] = len(mcpCfg.MCPServers)
	}

	client := bridge.NewClientWithFallback(paths.SocketPath, paths.FallbackDir)
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if raw, err := client.Call(ctx, "status", nil); err == nil {
		var st map[string]any
		_ = json.Unmarshal(raw, &st)
		report["daemon_running"] = true
		report["daemon_status"] = st
		if cfg == nil {
			if roots, ok := st["allowed_roots"]; ok {
				report["allowed_roots"] = roots
				report["config_ok"] = true
			}
		}
		if mcpCfg == nil {
			if hub, ok := st["mcp_hub"].(map[string]any); ok {
				if cnt, hasCnt := hub["configured_servers"]; hasCnt {
					report["downstream_mcps"] = cnt
					report["mcp_config_ok"] = true
				}
			}
		}
	}

	b, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(b))
}

func runUninstall(purge bool) {
	paths := config.ResolvePaths()
	home := config.RealUserHomeDir()
	plistPath := filepath.Join(home, "Library", "LaunchAgents", "com.gemini-gravity.daemon.plist")
	binPath := filepath.Join(home, ".local", "bin", "gemini-gravity")
	shortBin := filepath.Join(home, ".local", "bin", "ggrav")

	uid := os.Getuid()
	_ = exec.Command("/bin/launchctl", "bootout", fmt.Sprintf("gui/%d/com.gemini-gravity.daemon", uid)).Run()
	_ = os.Remove(plistPath)
	_ = os.Remove(paths.SocketPath)
	if paths.FallbackDir != "" {
		_ = os.RemoveAll(paths.FallbackDir)
	}
	_ = os.Remove(binPath)
	_ = os.Remove(shortBin)

	if purge {
		_ = os.RemoveAll(paths.HomeDir)
		fmt.Printf("Uninstalled gemini-gravity and purged %s.\n", paths.HomeDir)
	} else {
		fmt.Printf("Uninstalled gemini-gravity daemon & binaries (kept %s; pass --purge to remove).\n", paths.HomeDir)
	}
}

func runUI(rawArgs []string) {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	port := fs.Int("port", 0, "Optional custom localhost port (default attaches to resident daemon UI)")
	noOpen := fs.Bool("no-open", false, "Do not automatically open browser")
	token := fs.String("token", "", "Optional fixed Bearer token for standalone foreground mode")
	foreground := fs.Bool("foreground", false, "Run standalone UI server in foreground instead of using resident daemon")
	rotateToken := fs.Bool("rotate-token", false, "Rotate the persistent 0600 local console session token")
	_ = fs.Parse(rawArgs)

	paths := config.ResolvePaths()
	client := bridge.NewClientWithFallback(paths.SocketPath, paths.FallbackDir)
	defer client.Close()

	if !*foreground && *port == 0 && *token == "" {
		sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
		raw, err := client.Call(sctx, "ui/open", map[string]any{
			"open":   !*noOpen,
			"rotate": *rotateToken,
		})
		scancel()
		if err == nil {
			var info map[string]any
			_ = json.Unmarshal(raw, &info)
			consoleURL, _ := info["console_url"].(string)
			tok, _ := info["token"].(string)
			if consoleURL != "" && tok != "" {
				fmt.Printf("gemini-gravity v%s Resident Local Console (24/7 launchd)\n", protocol.Version)
				fmt.Printf("  Console URL : %s\n", consoleURL)
				fmt.Println("  Hosted by background daemon — terminal window does not need to stay open.")
				return
			}
		}
	}

	if *rotateToken {
		if _, err := ui.LoadOrCreateToken(paths.UITokenFile, true); err != nil {
			fmt.Fprintf(os.Stderr, "rotate ui token failed: %v\n", err)
			os.Exit(1)
		}
	}

	effTok := *token
	if effTok == "" {
		effTok, _ = ui.LoadOrCreateToken(paths.UITokenFile, false)
	}
	srv, err := ui.NewServer(paths, client, effTok)
	if err != nil {
		fmt.Fprintf(os.Stderr, "init ui server failed: %v\n", err)
		os.Exit(1)
	}
	ln, err := srv.Listen(*port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen 127.0.0.1:%d failed: %v\n", *port, err)
		os.Exit(1)
	}
	addr := ln.Addr().String()
	consoleURL := fmt.Sprintf("http://%s/?token=%s", addr, srv.Token())

	fmt.Printf("gemini-gravity v%s Local Console (foreground)\n", protocol.Version)
	fmt.Printf("  Console URL : %s\n", consoleURL)
	fmt.Println("  Press Ctrl+C to stop the foreground console.")

	if !*noOpen {
		_ = exec.Command("/usr/bin/open", consoleURL).Start()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := srv.Serve(ctx, ln); err != nil {
		fmt.Fprintf(os.Stderr, "ui server error: %v\n", err)
		os.Exit(1)
	}
}

func runAllow(rawArgs []string) {
	if len(rawArgs) == 0 {
		fmt.Fprintln(os.Stderr, "usage: ggrav allow <dir> [dir2...]  (e.g. ggrav allow ~/Developer .)")
		os.Exit(2)
	}
	resolvedArgs := make([]string, 0, len(rawArgs))
	for _, a := range rawArgs {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if abs, err := filepath.Abs(config.ExpandHome(a)); err == nil {
			resolvedArgs = append(resolvedArgs, abs)
		} else {
			resolvedArgs = append(resolvedArgs, a)
		}
	}
	paths := config.ResolvePaths()
	client := bridge.NewClientWithFallback(paths.SocketPath, paths.FallbackDir)
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	raw, err := client.Call(ctx, "roots/allow", map[string]any{"dirs": resolvedArgs})
	cancel()
	if err == nil {
		var resp struct {
			ShortRoots []string `json:"short_allowed_roots"`
			Added      []string `json:"added"`
		}
		_ = json.Unmarshal(raw, &resp)
		if len(resp.Added) > 0 {
			fmt.Printf("✓ Granted workspace access (live hot-reloaded): %s\n", strings.Join(resp.Added, ", "))
		} else {
			fmt.Println("✓ Directory already covered by allowed_roots.")
		}
		fmt.Printf("  Active allowed_roots (%d): %s\n", len(resp.ShortRoots), strings.Join(resp.ShortRoots, ", "))
		return
	}

	roots, added, mErr := config.MergeAllowedRoots(paths, resolvedArgs)
	if mErr != nil {
		fmt.Fprintf(os.Stderr, "allow directory failed: %v\n", mErr)
		os.Exit(1)
	}
	shortRoots := make([]string, 0, len(roots))
	for _, r := range roots {
		shortRoots = append(shortRoots, config.TildePath(r))
	}
	if len(added) > 0 {
		fmt.Printf("✓ Saved workspace access to config.json: %s\n", strings.Join(added, ", "))
	} else {
		fmt.Println("✓ Directory already in config.json allowed_roots.")
	}
	fmt.Printf("  Active allowed_roots (%d): %s\n", len(shortRoots), strings.Join(shortRoots, ", "))
}

func runSetup(rawArgs []string) {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	noOpen := fs.Bool("no-open", false, "Do not open Finder or browser console automatically")
	importMCP := fs.String("import-mcp", "", "Optional external MCP source to import (claude_code, cursor, claude_desktop)")
	symlinkMCP := fs.Bool("symlink-mcp", false, "Symlink mcp.json to --import-mcp instead of merging")
	_ = fs.Parse(rawArgs)

	paths := config.ResolvePaths()
	client := bridge.NewClientWithFallback(paths.SocketPath, paths.FallbackDir)
	defer client.Close()

	fetchEnv := func() (config.SetupEnvironment, error) {
		qctx, qcancel := context.WithTimeout(context.Background(), 3*time.Second)
		raw, qErr := client.Call(qctx, "setup/inspect", nil)
		qcancel()
		if qErr == nil {
			var wrap struct {
				Setup config.SetupEnvironment `json:"setup"`
			}
			if json.Unmarshal(raw, &wrap) == nil && wrap.Setup.StdioCommand != "" {
				return wrap.Setup, nil
			}
		}
		cfg, cErr := config.LoadOrInitConfig(paths)
		if cErr != nil {
			return config.SetupEnvironment{}, cErr
		}
		_, _ = config.LoadOrInitMCPConfig(paths)
		return config.InspectSetupEnvironment(paths, cfg.AllowedRoots), nil
	}

	env, err := fetchEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "init config failed: %v\n", err)
		os.Exit(1)
	}
	mode := "merge"
	if *symlinkMCP {
		mode = "symlink"
	}

	chosenSource := strings.TrimSpace(*importMCP)
	if chosenSource == "" && env.CurrentMCPCount == 0 {
		for _, ext := range env.ExternalMCPs {
			if ext.Exists && ext.ServerCount > 0 {
				chosenSource = ext.ID
				break
			}
		}
	}
	if chosenSource != "" {
		ictx, icancel := context.WithTimeout(context.Background(), 5*time.Second)
		raw, iErr := client.Call(ictx, "setup/import_mcp", map[string]any{"source": chosenSource, "mode": mode})
		icancel()
		if iErr == nil {
			var res map[string]any
			_ = json.Unmarshal(raw, &res)
			if sum, _ := res["summary"].(string); sum != "" {
				fmt.Printf("✓ %s\n", sum)
			}
		} else if _, sum, lErr := config.ImportExternalMCP(paths, chosenSource, mode); lErr == nil && sum != "" {
			fmt.Printf("✓ %s\n", sum)
		}
		if refreshed, rErr := fetchEnv(); rErr == nil {
			env = refreshed
		}
	}

	copied := false
	if !*noOpen {
		pb := exec.Command("/usr/bin/pbcopy")
		pb.Stdin = strings.NewReader(env.StdioCommand)
		if pb.Run() == nil {
			copied = true
		}
		_ = exec.Command("/usr/bin/open", "-R", env.SkillPath).Start()
	}

	fmt.Printf("\ngemini-gravity v%s Quick Setup Ready\n", protocol.Version)
	fmt.Printf("  Allowed Folders : %s\n", strings.Join(env.ShortAllowedRoots, ", "))
	fmt.Printf("  Downstream MCPs : %d configured\n\n", env.CurrentMCPCount)
	fmt.Println("Step 1 — In Gemini for macOS -> Settings -> Connectors -> Custom Apps -> Local MCP:")
	fmt.Println("  Name    : gemini-gravity")
	if copied {
		fmt.Printf("  Command : %s  (✓ already copied to your clipboard — just press Cmd+V!)\n\n", env.StdioCommand)
	} else {
		fmt.Printf("  Command : %s\n\n", env.StdioCommand)
	}
	fmt.Println("Step 2 — In Gemini for macOS -> Settings -> Skills:")
	if !*noOpen {
		fmt.Printf("  Drag & drop the highlighted Finder file: %s\n\n", env.ShortSkillPath)
	} else {
		fmt.Printf("  Import file: %s\n\n", env.ShortSkillPath)
	}
	fmt.Println("Step 3 — Paste this first test message in Gemini:")
	fmt.Printf("  %q\n\n", "用 gravity 检查下当前本地工作区连接状态，顺便列出已复用的本机 MCP 工具")

	if !*noOpen {
		sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = client.Call(sctx, "ui/open", map[string]any{"open": true, "rotate": false})
		scancel()
	}
}

func runLogs(rawArgs []string) {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	limit := fs.Int("n", 30, "Number of recent audit entries to display")
	follow := fs.Bool("f", false, "Follow live audit entries")
	_ = fs.Parse(rawArgs)

	paths := config.ResolvePaths()
	client := bridge.NewClientWithFallback(paths.SocketPath, paths.FallbackDir)
	defer client.Close()

	fetchLogs := func(params map[string]any) ([]map[string]any, int64, error) {
		cctx, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer ccancel()
		raw, err := client.Call(cctx, "logs", params)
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

	entries, offset, err := fetchLogs(map[string]any{"limit": *limit})
	if err != nil {
		entries, err = ui.ReadRecentAuditEntries(paths.AuditLogFile, *limit)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read audit log failed: %v\n", err)
			os.Exit(1)
		}
	}
	printAuditRow := func(e map[string]any) {
		ts, _ := e["ts"].(string)
		if len(ts) >= 19 {
			ts = ts[11:19]
		}
		st, _ := e["status"].(string)
		tool, _ := e["tool"].(string)
		lat := int64(0)
		if v, ok := e["latency_ms"].(float64); ok {
			lat = int64(v)
		}
		savedStr := ""
		if sv, ok := e["steps_saved"].(float64); ok && int(sv) > 0 {
			savedStr = fmt.Sprintf(" [-%d steps]", int(sv))
		}
		argsStr, _ := e["args"].(string)
		if errStr, ok := e["error"].(string); ok && errStr != "" {
			argsStr = "[ERR] " + errStr
		}
		if len(argsStr) > 96 {
			argsStr = argsStr[:93] + "..."
		}
		fmt.Printf("%s  %-10s %5dms  %-18s %s\n", ts, strings.ToUpper(st), lat, tool+savedStr, argsStr)
	}

	for _, e := range entries {
		printAuditRow(e)
	}
	if !*follow {
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			newEntries, nextOff, fErr := fetchLogs(map[string]any{"offset": offset})
			if fErr != nil {
				continue
			}
			offset = nextOff
			for _, obj := range newEntries {
				printAuditRow(obj)
			}
		}
	}
}
