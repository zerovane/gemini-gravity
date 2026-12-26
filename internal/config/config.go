package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const SchemaVersion = 1

// Profile allows future multi-workspace isolation with dedicated roots and MCP allowlists.
type Profile struct {
	AllowedRoots []string `json:"allowed_roots"`
	AllowedMCPs  []string `json:"allowed_mcps,omitempty"`
}

// Config holds versioned runtime settings for gemini-gravity.
type Config struct {
	SchemaVersion       int                `json:"schema_version"`
	DefaultProfile      string             `json:"default_profile"`
	AllowedRoots        []string           `json:"allowed_roots"`
	Profiles            map[string]Profile `json:"profiles,omitempty"`
	DenyPathPatterns    []string           `json:"deny_path_patterns"`
	DenyCommandPatterns []string           `json:"deny_command_patterns"`
	MaxPayloadBytes     int                `json:"max_payload_bytes"`
	PTYRingBytes        int                `json:"pty_ring_bytes"`
	SnapshotMaxCount    int                `json:"snapshot_max_count"`
	SnapshotMaxBytes    int64              `json:"snapshot_max_bytes"`
	FastTimeoutMS       int                `json:"fast_timeout_ms"`
	SlowTimeoutMS       int                `json:"slow_timeout_ms"`
	SyncExecMS          int                `json:"sync_exec_ms"`
	DefaultMCPIdleSec   int                `json:"default_mcp_idle_sec"`
}

// MCPServerConfig follows the standard mcp.json format for local stdio (and future HTTP) servers.
type MCPServerConfig struct {
	Command        string            `json:"command,omitempty"`
	Args           []string          `json:"args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	URL            string            `json:"url,omitempty"`
	IncludeTools   []string          `json:"includeTools,omitempty"`
	ExcludeTools   []string          `json:"excludeTools,omitempty"`
	IdleTimeoutSec int               `json:"idleTimeoutSec,omitempty"`
	Disabled       bool              `json:"disabled,omitempty"`
}

// MCPConfig is the root structure of ~/.gemini-gravity/mcp.json.
type MCPConfig struct {
	MCPServers map[string]MCPServerConfig `json:"mcpServers"`
}

// Paths holds resolved runtime directories and files.
type Paths struct {
	HomeDir       string
	ConfigFile    string
	MCPConfigFile string
	RunDir        string
	SocketPath    string
	FallbackDir   string
	SnapshotsDir  string
	LogsDir       string
	AuditLogFile  string
	PTYLogsDir    string
	CacheDir      string
	MCPCacheFile  string
}

func ResolvePaths() Paths {
	base := os.Getenv("GEMINI_GRAVITY_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".gemini-gravity")
	}
	fallback := os.Getenv("GEMINI_GRAVITY_FALLBACK_DIR")
	if fallback == "" {
		fallback = filepath.Join("/tmp", fmt.Sprintf("gemini-gravity-%d", os.Getuid()))
	}
	return Paths{
		HomeDir:       base,
		ConfigFile:    filepath.Join(base, "config.json"),
		MCPConfigFile: filepath.Join(base, "mcp.json"),
		RunDir:        filepath.Join(base, "run"),
		SocketPath:    filepath.Join(base, "run", "bridge.sock"),
		FallbackDir:   fallback,
		SnapshotsDir:  filepath.Join(base, "snapshots"),
		LogsDir:       filepath.Join(base, "logs"),
		AuditLogFile:  filepath.Join(base, "logs", "audit.jsonl"),
		PTYLogsDir:    filepath.Join(base, "logs", "pty"),
		CacheDir:      filepath.Join(base, "cache"),
		MCPCacheFile:  filepath.Join(base, "cache", "mcp_tools.json"),
	}
}

func (p Paths) EnsureDirs() error {
	dirs := []string{p.HomeDir, p.RunDir, p.SnapshotsDir, p.LogsDir, p.PTYLogsDir, p.CacheDir}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func DefaultConfig() *Config {
	home, _ := os.UserHomeDir()
	return &Config{
		SchemaVersion:  SchemaVersion,
		DefaultProfile: "default",
		AllowedRoots: []string{
			filepath.Join(home, "Documents"),
			filepath.Join(home, "Projects"),
		},
		DenyPathPatterns: []string{
			".env",
			".env.*",
			"*.pem",
			"*.key",
			"id_rsa",
			"id_ed25519",
			".ssh",
			".aws",
			".gnupg",
		},
		DenyCommandPatterns: []string{
			`(?i)\brm\s+-[a-z]*r[a-z]*f[a-z]*\s+/(?:\s|$)`,
			`(?i)\brm\s+-[a-z]*f[a-z]*r[a-z]*\s+/(?:\s|$)`,
			`(?i)\bsudo\b`,
			`(?i)\bgit\s+push\s+.*(--force|-f)\b`,
			`(?i)\bcurl\b.*\|\s*(sh|bash|zsh)\b`,
			`(?i)\bwget\b.*\|\s*(sh|bash|zsh)\b`,
			`(?i)\bmkfs\b`,
			`(?i)\bdd\s+if=`,
			`(?i)\bshutdown\b|\breboot\b`,
		},
		MaxPayloadBytes:   16384,
		PTYRingBytes:      2 * 1024 * 1024,
		SnapshotMaxCount:  200,
		SnapshotMaxBytes:  100 * 1024 * 1024,
		FastTimeoutMS:     5000,
		SlowTimeoutMS:     18000,
		SyncExecMS:        10000,
		DefaultMCPIdleSec: 600,
	}
}

func ExpandHome(p string) string {
	if p == "~" {
		home, _ := os.UserHomeDir()
		return home
	}
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[2:])
	}
	return p
}

func LoadOrInitConfig(paths Paths) (*Config, error) {
	if err := paths.EnsureDirs(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(paths.ConfigFile)
	if errors.Is(err, os.ErrNotExist) {
		cfg := DefaultConfig()
		if err := SaveConfig(paths.ConfigFile, cfg); err != nil {
			return nil, err
		}
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	cfg := DefaultConfig()
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	if cfg.MaxPayloadBytes <= 0 {
		cfg.MaxPayloadBytes = 16384
	}
	if cfg.PTYRingBytes <= 0 {
		cfg.PTYRingBytes = 2 * 1024 * 1024
	}
	if cfg.FastTimeoutMS <= 0 {
		cfg.FastTimeoutMS = 5000
	}
	if cfg.SlowTimeoutMS <= 0 {
		cfg.SlowTimeoutMS = 18000
	}
	if cfg.SyncExecMS <= 0 {
		cfg.SyncExecMS = 10000
	}
	if cfg.DefaultMCPIdleSec <= 0 {
		cfg.DefaultMCPIdleSec = 600
	}
	return cfg, nil
}

func SaveConfig(path string, cfg *Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

func LoadOrInitMCPConfig(paths Paths) (*MCPConfig, error) {
	if err := paths.EnsureDirs(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(paths.MCPConfigFile)
	if errors.Is(err, os.ErrNotExist) {
		mc := &MCPConfig{MCPServers: map[string]MCPServerConfig{}}
		b, _ := json.MarshalIndent(mc, "", "  ")
		_ = os.WriteFile(paths.MCPConfigFile, append(b, '\n'), 0o600)
		return mc, nil
	}
	if err != nil {
		return nil, err
	}
	mc := &MCPConfig{MCPServers: map[string]MCPServerConfig{}}
	if err := json.Unmarshal(data, mc); err != nil {
		return nil, err
	}
	if mc.MCPServers == nil {
		mc.MCPServers = map[string]MCPServerConfig{}
	}
	return mc, nil
}
