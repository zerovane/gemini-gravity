package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

const SchemaVersion = 2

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
	UIEnabled           bool               `json:"ui_enabled"`
	UIPort              int                `json:"ui_port"`
	StepWarnThreshold   int                `json:"step_warn_threshold"`
	TurnGapSec          int                `json:"turn_gap_sec"`
}

// MCPServerConfig follows the standard mcp.json / ~/.claude.json format for local stdio and remote Streamable HTTP / SSE servers.
type MCPServerConfig struct {
	Type           string            `json:"type,omitempty"`
	Command        string            `json:"command,omitempty"`
	Args           []string          `json:"args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	URL            string            `json:"url,omitempty"`
	ServerURL      string            `json:"serverUrl,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	IncludeTools   []string          `json:"includeTools,omitempty"`
	ExcludeTools   []string          `json:"excludeTools,omitempty"`
	IdleTimeoutSec int               `json:"idleTimeoutSec,omitempty"`
	Disabled       bool              `json:"disabled,omitempty"`
}

// EffectiveURL returns the configured remote endpoint URL with ${VAR} placeholders expanded.
func (c MCPServerConfig) EffectiveURL() string {
	raw := strings.TrimSpace(c.URL)
	if raw == "" {
		raw = strings.TrimSpace(c.ServerURL)
	}
	if raw == "" {
		return ""
	}
	return ExpandEnvVars(raw, c.Env)
}

// IsRemoteHTTP reports whether this entry targets a remote HTTP/SSE MCP endpoint rather than a local stdio command.
func (c MCPServerConfig) IsRemoteHTTP() bool {
	return strings.TrimSpace(c.Command) == "" && c.EffectiveURL() != ""
}

// ResolvedHeaders returns a copy of Headers with ${VAR} and ${VAR:-default} placeholders expanded.
func (c MCPServerConfig) ResolvedHeaders() map[string]string {
	if len(c.Headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(c.Headers))
	for k, v := range c.Headers {
		kTrim := strings.TrimSpace(k)
		if kTrim == "" {
			continue
		}
		out[kTrim] = ExpandEnvVars(v, c.Env)
	}
	return out
}

// ExpandEnvVars expands ${VAR} and ${VAR:-default} placeholders against extra first, then host process environment.
func ExpandEnvVars(s string, extra map[string]string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	var sb strings.Builder
	i := 0
	for i < len(s) {
		idx := strings.Index(s[i:], "${")
		if idx < 0 {
			sb.WriteString(s[i:])
			break
		}
		sb.WriteString(s[i : i+idx])
		start := i + idx + 2
		endRel := strings.IndexByte(s[start:], '}')
		if endRel < 0 {
			sb.WriteString(s[i+idx:])
			break
		}
		expr := s[start : start+endRel]
		key := expr
		defVal := ""
		hasDef := false
		if sep := strings.Index(expr, ":-"); sep >= 0 {
			key = expr[:sep]
			defVal = expr[sep+2:]
			hasDef = true
		}
		val := ""
		found := false
		if extra != nil {
			if v, ok := extra[key]; ok {
				val = v
				found = true
			}
		}
		if !found {
			if v, ok := LookupUserEnv(key); ok {
				val = v
				found = true
			}
		}
		if (!found || val == "") && hasDef {
			val = defVal
		}
		sb.WriteString(val)
		i = start + endRel + 1
	}
	return sb.String()
}

// MCPConfig is the root structure of ~/.gemini-gravity/mcp.json.
type MCPConfig struct {
	MCPServers map[string]MCPServerConfig `json:"mcpServers"`
}

// Paths holds resolved runtime directories and files.
type Paths struct {
	HomeDir        string
	ConfigFile     string
	MCPConfigFile  string
	RunDir         string
	SocketPath     string
	FallbackDir    string
	SnapshotsDir   string
	LogsDir        string
	AuditLogFile   string
	PTYLogsDir     string
	CacheDir       string
	MCPCacheFile   string
	UITokenFile    string
	CheckpointFile string
	AgentsMDFile   string
	SpillsDir      string
}

// IsSandboxedHome reports whether dir is an isolated client command sandbox home
// (such as ~/.gemini/users/<slot>) rather than the real macOS host home directory.
func IsSandboxedHome(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	slash := filepath.ToSlash(filepath.Clean(dir))
	return strings.Contains(slash, "/.gemini/") || strings.HasSuffix(slash, "/.gemini")
}

// RealUserHomeDir returns the host user's home directory, resolving through os/user.Current()
// when $HOME has been redirected into a ~/.gemini/... sandbox while preserving test $HOME overrides.
func RealUserHomeDir() string {
	envHome, _ := os.UserHomeDir()
	if envHome != "" && !IsSandboxedHome(envHome) {
		return envHome
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		return u.HomeDir
	}
	return envHome
}

func ResolvePaths() Paths {
	base := os.Getenv("GEMINI_GRAVITY_HOME")
	if base == "" {
		home := RealUserHomeDir()
		base = filepath.Join(home, ".gemini-gravity")
	}
	fallback := os.Getenv("GEMINI_GRAVITY_FALLBACK_DIR")
	if fallback == "" {
		fallback = filepath.Join("/tmp", fmt.Sprintf("gemini-gravity-%d", os.Getuid()))
	}
	return Paths{
		HomeDir:        base,
		ConfigFile:     filepath.Join(base, "config.json"),
		MCPConfigFile:  filepath.Join(base, "mcp.json"),
		RunDir:         filepath.Join(base, "run"),
		SocketPath:     filepath.Join(base, "run", "bridge.sock"),
		FallbackDir:    fallback,
		SnapshotsDir:   filepath.Join(base, "snapshots"),
		LogsDir:        filepath.Join(base, "logs"),
		AuditLogFile:   filepath.Join(base, "logs", "audit.jsonl"),
		PTYLogsDir:     filepath.Join(base, "logs", "pty"),
		CacheDir:       filepath.Join(base, "cache"),
		MCPCacheFile:   filepath.Join(base, "cache", "mcp_tools.json"),
		UITokenFile:    filepath.Join(base, "run", "ui.token"),
		CheckpointFile: filepath.Join(base, "run", "checkpoint.json"),
		AgentsMDFile:   filepath.Join(base, "AGENTS.md"),
		SpillsDir:      filepath.Join(base, "run", "spills"),
	}
}

func (p Paths) EnsureDirs() error {
	dirs := []string{p.HomeDir, p.RunDir, p.SpillsDir, p.SnapshotsDir, p.LogsDir, p.PTYLogsDir, p.CacheDir}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func DefaultConfig() *Config {
	home := RealUserHomeDir()
	return &Config{
		SchemaVersion:  SchemaVersion,
		DefaultProfile: "default",
		AllowedRoots:   DiscoverDefaultAllowedRoots(home),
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
		SlowTimeoutMS:     23000,
		SyncExecMS:        18000,
		DefaultMCPIdleSec: 600,
		UIEnabled:         true,
		UIPort:            19820,
		StepWarnThreshold: 18,
		TurnGapSec:        45,
	}
}

func ExpandHome(p string) string {
	if p == "~" {
		return RealUserHomeDir()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(RealUserHomeDir(), p[2:])
	}
	return p
}

func normalizeConfigDefaults(cfg *Config) *Config {
	if cfg.SchemaVersion < 2 {
		if cfg.SlowTimeoutMS == 18000 {
			cfg.SlowTimeoutMS = 23000
		}
		if cfg.SyncExecMS == 10000 {
			cfg.SyncExecMS = 18000
		}
		cfg.SchemaVersion = SchemaVersion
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
		cfg.SlowTimeoutMS = 23000
	}
	if cfg.SyncExecMS <= 0 {
		cfg.SyncExecMS = 18000
	}
	if cfg.DefaultMCPIdleSec <= 0 {
		cfg.DefaultMCPIdleSec = 600
	}
	if cfg.UIPort <= 0 {
		cfg.UIPort = 19820
	}
	if cfg.StepWarnThreshold <= 0 {
		cfg.StepWarnThreshold = 18
	}
	if cfg.TurnGapSec <= 0 {
		cfg.TurnGapSec = 45
	}
	return cfg
}

// ReadConfigReadOnly parses config.json without creating directories or writing default files.
func ReadConfigReadOnly(paths Paths) (*Config, error) {
	data, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		return nil, err
	}
	cfg := DefaultConfig()
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	return normalizeConfigDefaults(cfg), nil
}

// ReadMCPConfigReadOnly parses mcp.json without creating directories or writing default files.
func ReadMCPConfigReadOnly(paths Paths) (*MCPConfig, error) {
	data, err := os.ReadFile(paths.MCPConfigFile)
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
	wasOlderSchema := cfg.SchemaVersion < SchemaVersion
	cfg = normalizeConfigDefaults(cfg)
	if wasOlderSchema {
		_ = SaveConfig(paths.ConfigFile, cfg)
	}
	return cfg, nil
}

func SaveConfig(path string, cfg *Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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
