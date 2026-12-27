package mcphub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"gemini-gravity/internal/config"
)

type scutilProxyConfig struct {
	httpURL    *url.URL
	httpsURL   *url.URL
	socksURL   *url.URL
	exceptions []string
}

var (
	sysProxyMu      sync.Mutex
	sysProxyCached  *scutilProxyConfig
	sysProxyExpires time.Time
)

func buildHTTPClient(cfg config.MCPServerConfig, headerKeys []string) *http.Client {
	tr := &http.Transport{
		Proxy: buildProxyFunc(cfg.Env),
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
	}

	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("disallowed redirect scheme %q", req.URL.Scheme)
			}
			// Never leak Authorization or custom mcp.json credentials across different hosts on redirect.
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("Cookie")
				for _, k := range headerKeys {
					req.Header.Del(k)
				}
			}
			return nil
		},
	}
}

func buildProxyFunc(extraEnv map[string]string) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil {
			return nil, nil
		}
		host := req.URL.Hostname()
		if isLocalBypassHost(host) {
			return nil, nil
		}

		// 1. Server-specific env overrides in mcp.json
		if len(extraEnv) > 0 {
			if noProxy := firstEnvVal(extraEnv, "NO_PROXY", "no_proxy"); noProxy != "" && matchNoProxyList(host, strings.Split(noProxy, ",")) {
				return nil, nil
			}
			var rawProxy string
			if strings.EqualFold(req.URL.Scheme, "https") {
				rawProxy = firstEnvVal(extraEnv, "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy")
			} else {
				rawProxy = firstEnvVal(extraEnv, "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy")
			}
			if rawProxy != "" {
				return parseProxyURL(rawProxy)
			}
		}

		// 2. Daemon process environment variables
		if hasAnyProcessProxyEnv() {
			return http.ProxyFromEnvironment(req)
		}

		// 3. macOS System Settings proxy fallback (launchd does not inherit interactive shell proxy exports)
		if runtime.GOOS == "darwin" {
			if sp := getCachedMacOSSystemProxy(); sp != nil {
				return sp.resolve(req.URL), nil
			}
		}
		return nil, nil
	}
}

func isLocalBypassHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsLinkLocalUnicast()
	}
	return false
}

func firstEnvVal(m map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(m[k]); v != "" {
			return v
		}
	}
	return ""
}

func hasAnyProcessProxyEnv() bool {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

func parseProxyURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	return url.Parse(s)
}

func getCachedMacOSSystemProxy() *scutilProxyConfig {
	sysProxyMu.Lock()
	defer sysProxyMu.Unlock()
	now := time.Now()
	if now.Before(sysProxyExpires) {
		return sysProxyCached
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/scutil", "--proxy")
	var out bytes.Buffer
	cmd.Stdout = &out
	var parsed *scutilProxyConfig
	if err := cmd.Run(); err == nil && out.Len() > 0 {
		parsed = parseScutilProxy(out.String())
	}
	sysProxyCached = parsed
	sysProxyExpires = now.Add(30 * time.Second)
	return parsed
}

func parseScutilProxy(raw string) *scutilProxyConfig {
	vals := make(map[string]string, 12)
	var exceptions []string
	inExceptions := false

	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if inExceptions {
			if trimmed == "}" {
				inExceptions = false
				continue
			}
			if idx := strings.Index(trimmed, ":"); idx >= 0 {
				pat := strings.TrimSpace(trimmed[idx+1:])
				if pat != "" {
					exceptions = append(exceptions, pat)
				}
			}
			continue
		}
		if strings.HasPrefix(trimmed, "ExceptionsList") && strings.Contains(trimmed, "<array>") {
			inExceptions = true
			continue
		}
		if idx := strings.Index(trimmed, ":"); idx >= 0 {
			k := strings.TrimSpace(trimmed[:idx])
			v := strings.TrimSpace(trimmed[idx+1:])
			vals[k] = v
		}
	}

	cfg := &scutilProxyConfig{exceptions: exceptions}
	if vals["HTTPSEnable"] == "1" && vals["HTTPSProxy"] != "" && vals["HTTPSPort"] != "" {
		if u, err := url.Parse("http://" + net.JoinHostPort(vals["HTTPSProxy"], vals["HTTPSPort"])); err == nil {
			cfg.httpsURL = u
		}
	}
	if vals["HTTPEnable"] == "1" && vals["HTTPProxy"] != "" && vals["HTTPPort"] != "" {
		if u, err := url.Parse("http://" + net.JoinHostPort(vals["HTTPProxy"], vals["HTTPPort"])); err == nil {
			cfg.httpURL = u
		}
	}
	if vals["SOCKSEnable"] == "1" && vals["SOCKSProxy"] != "" && vals["SOCKSPort"] != "" {
		if u, err := url.Parse("socks5://" + net.JoinHostPort(vals["SOCKSProxy"], vals["SOCKSPort"])); err == nil {
			cfg.socksURL = u
		}
	}
	if cfg.httpsURL == nil && cfg.httpURL == nil && cfg.socksURL == nil {
		return nil
	}
	return cfg
}

func (s *scutilProxyConfig) resolve(u *url.URL) *url.URL {
	if s == nil || u == nil {
		return nil
	}
	host := u.Hostname()
	if isLocalBypassHost(host) || matchNoProxyList(host, s.exceptions) {
		return nil
	}
	if strings.EqualFold(u.Scheme, "https") {
		if s.httpsURL != nil {
			return s.httpsURL
		}
		if s.httpURL != nil {
			return s.httpURL
		}
	} else {
		if s.httpURL != nil {
			return s.httpURL
		}
	}
	return s.socksURL
}

func matchNoProxyList(host string, patterns []string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return true
	}
	ip := net.ParseIP(h)
	for _, raw := range patterns {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if p == "*" || p == h {
			return true
		}
		if ip != nil {
			if strings.Contains(p, "/") {
				if _, cidr, err := net.ParseCIDR(p); err == nil && cidr.Contains(ip) {
					return true
				}
			} else if pip := net.ParseIP(p); pip != nil && pip.Equal(ip) {
				return true
			}
		}
		pDomain := strings.TrimPrefix(p, "*")
		if strings.HasPrefix(pDomain, ".") {
			if h == pDomain[1:] || strings.HasSuffix(h, pDomain) {
				return true
			}
		}
	}
	return false
}
