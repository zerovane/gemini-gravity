package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"gemini-gravity/internal/bridge"
	"gemini-gravity/internal/config"
	"gemini-gravity/internal/mcp"
	"gemini-gravity/internal/protocol"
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
		case "status":
			runControl("status")
			return
		case "reload":
			runControl("reload")
			return
		case "doctor":
			runDoctor()
			return
		case "uninstall":
			purge := len(os.Args) > 2 && os.Args[2] == "--purge"
			runUninstall(purge)
			return
		case "version":
			fmt.Printf("%s %s\n", mcp.ServerName, mcp.ServerVersion)
			return
		default:
			fmt.Fprintf(os.Stderr, "unknown subcommand %q\nusage: gemini-gravity [--transport stdio] | daemon | status | reload | doctor | uninstall [--purge] | version\n", os.Args[1])
			os.Exit(2)
		}
	}

	transport := flag.String("transport", "stdio", "MCP transport (stdio)")
	direct := flag.Bool("direct", false, "Run tools in-process instead of bridging to host daemon")
	flag.Parse()

	if *transport != "stdio" {
		fmt.Fprintf(os.Stderr, "unsupported transport %q (Phase 1 supports stdio)\n", *transport)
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

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	fmt.Fprintf(os.Stderr, "[gemini-gravity] host-bridge listening on %s\n", paths.SocketPath)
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
		client := bridge.NewClient(paths.SocketPath)
		defer client.Close()
		backend = client
	}

	srv := mcp.NewStdioServer(backend, os.Stdin, os.Stdout)
	if err := srv.Serve(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "stdio server error: %v\n", err)
		os.Exit(1)
	}
}

func runControl(method string) {
	paths := config.ResolvePaths()
	client := bridge.NewClient(paths.SocketPath)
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
	cfg, cfgErr := config.LoadOrInitConfig(paths)
	mcpCfg, mcpErr := config.LoadOrInitMCPConfig(paths)

	report := map[string]any{
		"version":         mcp.ServerVersion,
		"home_dir":        paths.HomeDir,
		"socket_path":     paths.SocketPath,
		"config_ok":       cfgErr == nil,
		"mcp_config_ok":   mcpErr == nil,
		"daemon_running":  false,
	}
	if cfg != nil {
		report["allowed_roots"] = cfg.AllowedRoots
	}
	if mcpCfg != nil {
		report["downstream_mcps"] = len(mcpCfg.MCPServers)
	}

	client := bridge.NewClient(paths.SocketPath)
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if raw, err := client.Call(ctx, "status", nil); err == nil {
		var st map[string]any
		_ = json.Unmarshal(raw, &st)
		report["daemon_running"] = true
		report["daemon_status"] = st
	}

	b, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(b))
}

func runUninstall(purge bool) {
	paths := config.ResolvePaths()
	home, _ := os.UserHomeDir()
	plistPath := filepath.Join(home, "Library", "LaunchAgents", "com.gemini-gravity.daemon.plist")
	binPath := filepath.Join(home, ".local", "bin", "gemini-gravity")
	shortBin := filepath.Join(home, ".local", "bin", "ggrav")

	uid := os.Getuid()
	_ = exec.Command("/bin/launchctl", "bootout", fmt.Sprintf("gui/%d/com.gemini-gravity.daemon", uid)).Run()
	_ = os.Remove(plistPath)
	_ = os.Remove(paths.SocketPath)
	_ = os.Remove(binPath)
	_ = os.Remove(shortBin)

	if purge {
		_ = os.RemoveAll(paths.HomeDir)
		fmt.Printf("Uninstalled gemini-gravity and purged %s.\n", paths.HomeDir)
	} else {
		fmt.Printf("Uninstalled gemini-gravity daemon & binaries (kept %s; pass --purge to remove).\n", paths.HomeDir)
	}
}

