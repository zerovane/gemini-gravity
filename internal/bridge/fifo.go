package bridge

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"gemini-gravity/internal/protocol"
)

// EnsureSecureFallbackDir creates and validates a 0700 UID-owned non-symlink directory
// (following the /tmp/tmux-<uid> security pattern) so multi-user /tmp symlink attacks fail closed.
func EnsureSecureFallbackDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("empty fallback dir")
	}
	if err := ensureOwnedPrivateDir(dir); err != nil {
		return err
	}
	return ensureOwnedPrivateDir(filepath.Join(dir, "spool"))
}

func ensureOwnedPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(dir, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return fmt.Errorf("mkdir %s: %w", dir, mkErr)
		}
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return fmt.Errorf("lstat %s: %w", dir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("security check failed: %s is not a real directory", dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("security check failed: %s is not owned by uid %d", dir, os.Getuid())
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("chmod 0700 %s: %w", dir, err)
		}
	}
	return nil
}

func ensureNamedFIFO(path string) error {
	fi, err := os.Lstat(path)
	if err == nil {
		if fi.Mode()&os.ModeNamedPipe == 0 {
			_ = os.Remove(path)
		} else {
			st, ok := fi.Sys().(*syscall.Stat_t)
			if !ok || st.Uid != uint32(os.Getuid()) {
				return fmt.Errorf("security check failed: fifo %s not owned by uid %d", path, os.Getuid())
			}
			return nil
		}
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil && !errors.Is(err, syscall.EEXIST) {
		return fmt.Errorf("mkfifo %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o600)
	return nil
}

// stageSelfBinary copies the running gemini-gravity binary into fallbackDir/ggrav
// so sandboxed fallback commands can invoke ggrav even when no workspace folder is connected.
func stageSelfBinary(fallbackDir string) {
	exe, err := os.Executable()
	if err != nil || exe == "" || strings.HasSuffix(exe, ".test") {
		return
	}
	srcInfo, err := os.Stat(exe)
	if err != nil || srcInfo.IsDir() {
		return
	}
	dst := filepath.Join(fallbackDir, "ggrav")
	if dstInfo, err := os.Lstat(dst); err == nil {
		if dstInfo.Mode()&os.ModeSymlink == 0 && dstInfo.Size() == srcInfo.Size() && !srcInfo.ModTime().After(dstInfo.ModTime()) {
			return
		}
	}
	srcF, err := os.Open(exe)
	if err != nil {
		return
	}
	defer srcF.Close()

	tmp := fmt.Sprintf("%s.tmp.%d", dst, os.Getpid())
	tmpF, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return
	}
	if _, err := io.Copy(tmpF, srcF); err != nil {
		_ = tmpF.Close()
		_ = os.Remove(tmp)
		return
	}
	_ = tmpF.Chmod(0o755)
	_ = tmpF.Close()
	_ = os.Rename(tmp, dst)
}

func cleanStaleSpool(spoolDir string, maxAge time.Duration) {
	entries, err := os.ReadDir(spoolDir)
	if err != nil {
		return
	}
	now := time.Now()
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) > maxAge {
			_ = os.Remove(filepath.Join(spoolDir, e.Name()))
		}
	}
}

// ServeFIFO runs the secondary compaction-proof FIFO RPC transport inside fallbackDir.
// Idle cost is 0% CPU (blocked on kernel pipe read); round-trip wakeup is ~1-2ms.
func (d *Daemon) ServeFIFO(ctx context.Context) error {
	if strings.TrimSpace(d.fallbackDir) == "" {
		return nil
	}
	if err := EnsureSecureFallbackDir(d.fallbackDir); err != nil {
		return err
	}
	stageSelfBinary(d.fallbackDir)

	wakePath := filepath.Join(d.fallbackDir, "wake.fifo")
	spoolDir := filepath.Join(d.fallbackDir, "spool")
	cleanStaleSpool(spoolDir, 30*time.Second)

	// Self-healing maintenance ticker: sweeps orphan spool files and re-stages ggrav if /tmp cleaner ran.
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if EnsureSecureFallbackDir(d.fallbackDir) == nil {
					stageSelfBinary(d.fallbackDir)
					cleanStaleSpool(spoolDir, 2*time.Minute)
				}
			}
		}
	}()

	for {
		if ctx.Err() != nil {
			return nil
		}
		if err := EnsureSecureFallbackDir(d.fallbackDir); err != nil {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(2 * time.Second):
				continue
			}
		}
		if err := ensureNamedFIFO(wakePath); err != nil {
			return err
		}
		// Open O_RDWR so kernel never sends spurious EOF when transient clients close their write descriptor.
		wakeF, err := os.OpenFile(wakePath, os.O_RDWR, 0o600)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}

		stopClose := make(chan struct{})
		go func(f *os.File, done <-chan struct{}) {
			select {
			case <-ctx.Done():
				_ = f.Close()
			case <-done:
			}
		}(wakeF, stopClose)

		var wg sync.WaitGroup
		scanner := bufio.NewScanner(wakeF)
		for scanner.Scan() {
			reqID := strings.TrimSpace(scanner.Text())
			if !isSafeReqID(reqID) {
				continue
			}
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				d.handleFIFORequest(ctx, spoolDir, id)
			}(reqID)
		}
		close(stopClose)
		_ = wakeF.Close()
		wg.Wait()

		if ctx.Err() != nil {
			_ = os.Remove(wakePath)
			return nil
		}
		// If wake.fifo was unlinked externally, loop immediately recreates it.
	}
}

func (d *Daemon) handleFIFORequest(ctx context.Context, spoolDir, reqID string) {
	reqPath := filepath.Join(spoolDir, reqID+".req.json")
	respJSONPath := filepath.Join(spoolDir, reqID+".resp.json")
	respFIFOPath := filepath.Join(spoolDir, reqID+".resp.fifo")

	rawReq, err := os.ReadFile(reqPath)
	_ = os.Remove(reqPath)
	if err != nil {
		return
	}

	var req protocol.RPCRequest
	var resp protocol.RPCResponse
	if err := json.Unmarshal(rawReq, &req); err != nil {
		resp = protocol.RPCResponse{Error: "invalid request json"}
	} else {
		resp = d.dispatch(ctx, req)
	}

	respBytes, err := json.Marshal(resp)
	if err != nil {
		return
	}
	if err := os.WriteFile(respJSONPath, respBytes, 0o600); err != nil {
		return
	}

	// Wake waiting client via non-blocking write to its response FIFO.
	// If the client already timed out and closed its FIFO, O_NONBLOCK fails immediately with ENXIO (0ms hang).
	fd, err := syscall.Open(respFIFOPath, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		_ = os.Remove(respJSONPath)
		_ = os.Remove(respFIFOPath)
		return
	}
	_, _ = syscall.Write(fd, []byte("1\n"))
	_ = syscall.Close(fd)
}

func callViaFIFO(ctx context.Context, fallbackDir string, req protocol.RPCRequest) (protocol.RPCResponse, error) {
	if strings.TrimSpace(fallbackDir) == "" {
		return protocol.RPCResponse{}, fmt.Errorf("fallback transport not configured")
	}
	if err := EnsureSecureFallbackDir(fallbackDir); err != nil {
		return protocol.RPCResponse{}, err
	}
	wakePath := filepath.Join(fallbackDir, "wake.fifo")
	spoolDir := filepath.Join(fallbackDir, "spool")

	var randBuf [8]byte
	_, _ = rand.Read(randBuf[:])
	reqID := fmt.Sprintf("f_%d_%s", os.Getpid(), hex.EncodeToString(randBuf[:]))

	reqPath := filepath.Join(spoolDir, reqID+".req.json")
	respJSONPath := filepath.Join(spoolDir, reqID+".resp.json")
	respFIFOPath := filepath.Join(spoolDir, reqID+".resp.fifo")

	if err := syscall.Mkfifo(respFIFOPath, 0o600); err != nil {
		return protocol.RPCResponse{}, fmt.Errorf("create response fifo: %w", err)
	}
	defer func() {
		_ = os.Remove(reqPath)
		_ = os.Remove(respJSONPath)
		_ = os.Remove(respFIFOPath)
	}()

	// Open response FIFO O_RDWR BEFORE notifying wake.fifo so the daemon's O_WRONLY|O_NONBLOCK open always sees an active reader.
	respF, err := os.OpenFile(respFIFOPath, os.O_RDWR, 0o600)
	if err != nil {
		return protocol.RPCResponse{}, fmt.Errorf("open response fifo: %w", err)
	}
	defer respF.Close()

	reqBytes, err := json.Marshal(req)
	if err != nil {
		return protocol.RPCResponse{}, err
	}
	if err := os.WriteFile(reqPath, reqBytes, 0o600); err != nil {
		return protocol.RPCResponse{}, fmt.Errorf("write fifo request: %w", err)
	}

	// Open wake.fifo with O_WRONLY|O_NONBLOCK: fails immediately with ENXIO if daemon is not running.
	wakeFD, err := syscall.Open(wakePath, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return protocol.RPCResponse{}, fmt.Errorf("host_bridge_not_running (fifo %s): %w", wakePath, err)
	}
	_, writeErr := syscall.Write(wakeFD, []byte(reqID+"\n"))
	_ = syscall.Close(wakeFD)
	if writeErr != nil {
		return protocol.RPCResponse{}, fmt.Errorf("notify wake fifo: %w", writeErr)
	}

	readyCh := make(chan error, 1)
	go func() {
		var buf [16]byte
		_, rErr := respF.Read(buf[:])
		readyCh <- rErr
	}()

	select {
	case rErr := <-readyCh:
		if rErr != nil {
			return protocol.RPCResponse{}, fmt.Errorf("wait response fifo: %w", rErr)
		}
	case <-ctx.Done():
		_ = respF.Close()
		return protocol.RPCResponse{}, ctx.Err()
	}

	rawResp, err := os.ReadFile(respJSONPath)
	if err != nil {
		return protocol.RPCResponse{}, fmt.Errorf("read fifo response: %w", err)
	}
	var resp protocol.RPCResponse
	if err := json.Unmarshal(rawResp, &resp); err != nil {
		return protocol.RPCResponse{}, fmt.Errorf("decode fifo response: %w", err)
	}
	return resp, nil
}

func isSafeReqID(id string) bool {
	if len(id) < 4 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
