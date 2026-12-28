package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/protocol"
)

// Client maintains a persistent multiplexed Unix Socket connection to host-bridge,
// falling back transparently to the UID-scoped /tmp FIFO channel inside restricted sandboxes.
type Client struct {
	sockPath      string
	fallbackDir   string
	socketBlocked atomic.Bool

	connMu  sync.Mutex
	conn    net.Conn
	writeMu sync.Mutex

	pendMu  sync.Mutex
	pending map[string]chan protocol.RPCResponse
	seq     atomic.Int64
}

func NewClient(sockPath string) *Client {
	return &Client{
		sockPath:    sockPath,
		fallbackDir: config.ResolvePaths().FallbackDir,
		pending:     make(map[string]chan protocol.RPCResponse),
	}
}

func NewClientWithFallback(sockPath, fallbackDir string) *Client {
	return &Client{
		sockPath:    sockPath,
		fallbackDir: fallbackDir,
		pending:     make(map[string]chan protocol.RPCResponse),
	}
}

// NewClientWithConn attaches a Client directly to an existing net.Conn (used in tests or custom transports).
func NewClientWithConn(conn net.Conn) *Client {
	c := &Client{
		conn:    conn,
		pending: make(map[string]chan protocol.RPCResponse),
	}
	go c.readLoop(conn)
	return c
}

func isSocketPermissionErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES)
}

func isTransientFIFOErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ENXIO) || errors.Is(err, os.ErrNotExist) || errors.Is(err, io.EOF) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "host_bridge_not_running") || strings.Contains(msg, "wait response fifo: EOF")
}

func callViaFIFOWithRetry(ctx context.Context, fallbackDir string, req protocol.RPCRequest) (protocol.RPCResponse, error) {
	backoffs := []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, 300 * time.Millisecond, 400 * time.Millisecond, 450 * time.Millisecond}
	var lastErr error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		resp, err := callViaFIFO(ctx, fallbackDir, req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !isTransientFIFOErr(err) || attempt == len(backoffs) || ctx.Err() != nil {
			break
		}
		timer := time.NewTimer(backoffs[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return protocol.RPCResponse{}, ctx.Err()
		case <-timer.C:
		}
	}
	return protocol.RPCResponse{}, lastErr
}

func (c *Client) ensureConn() error {
	if c.fallbackDir != "" && c.socketBlocked.Load() {
		return fmt.Errorf("unix socket blocked by sandbox (%s): %w", c.sockPath, syscall.EPERM)
	}
	c.connMu.Lock()
	defer c.connMu.Unlock()
	if c.conn != nil {
		return nil
	}
	conn, err := net.DialTimeout("unix", c.sockPath, 2*time.Second)
	if err != nil {
		if c.fallbackDir != "" && isSocketPermissionErr(err) {
			c.socketBlocked.Store(true)
		}
		return fmt.Errorf("host_bridge_not_running (%s): %w", c.sockPath, err)
	}
	c.conn = conn
	go c.readLoop(conn)
	return nil
}

func (c *Client) readLoop(conn net.Conn) {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var resp protocol.RPCResponse
		if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
			continue
		}
		c.pendMu.Lock()
		ch, ok := c.pending[resp.ID]
		if ok {
			delete(c.pending, resp.ID)
		}
		c.pendMu.Unlock()
		if ok {
			ch <- resp
		}
	}
	c.connMu.Lock()
	if c.conn == conn {
		_ = c.conn.Close()
		c.conn = nil
	}
	c.connMu.Unlock()

	c.pendMu.Lock()
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.pendMu.Unlock()
}

func (c *Client) writeFrame(frame []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.connMu.Lock()
	conn := c.conn
	c.connMu.Unlock()
	if conn == nil {
		return fmt.Errorf("connection closed")
	}
	_, err := conn.Write(frame)
	if err != nil && c.sockPath != "" {
		// Daemon may have restarted; drop stale socket and redial once transparently.
		c.connMu.Lock()
		if c.conn == conn {
			_ = c.conn.Close()
			c.conn = nil
		}
		c.connMu.Unlock()
		if dialErr := c.ensureConn(); dialErr == nil {
			c.connMu.Lock()
			retryConn := c.conn
			c.connMu.Unlock()
			if retryConn != nil {
				_, err = retryConn.Write(frame)
			}
		}
	}
	return err
}

func (c *Client) Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if err := c.ensureConn(); err != nil {
		if c.fallbackDir != "" {
			id := fmt.Sprintf("r_%d", c.seq.Add(1))
			resp, fifoErr := callViaFIFOWithRetry(ctx, c.fallbackDir, protocol.RPCRequest{
				ID:     id,
				Method: method,
				Params: params,
			})
			if fifoErr == nil {
				if resp.Error != "" {
					return nil, fmt.Errorf("%s", resp.Error)
				}
				raw, _ := json.Marshal(resp.Result)
				return raw, nil
			}
			_, wakeStatErr := os.Lstat(filepath.Join(c.fallbackDir, "wake.fifo"))
			if c.socketBlocked.Load() || isSocketPermissionErr(err) || wakeStatErr == nil {
				return nil, fifoErr
			}
			return nil, fmt.Errorf("%w (fifo fallback: %v)", err, fifoErr)
		}
		return nil, err
	}
	id := fmt.Sprintf("r_%d", c.seq.Add(1))
	ch := make(chan protocol.RPCResponse, 1)
	c.pendMu.Lock()
	c.pending[id] = ch
	c.pendMu.Unlock()

	reqBytes, _ := json.Marshal(protocol.RPCRequest{
		ID:     id,
		Method: method,
		Params: params,
	})

	if writeErr := c.writeFrame(append(reqBytes, '\n')); writeErr != nil {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return nil, writeErr
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("host-bridge disconnected")
		}
		if resp.Error != "" {
			return nil, fmt.Errorf("%s", resp.Error)
		}
		raw, _ := json.Marshal(resp.Result)
		return raw, nil
	case <-ctx.Done():
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *Client) ListTools(ctx context.Context) ([]protocol.ToolSpec, error) {
	raw, err := c.Call(ctx, "tools/list", nil)
	if err != nil {
		return nil, err
	}
	var specs []protocol.ToolSpec
	if err := json.Unmarshal(raw, &specs); err != nil {
		return nil, err
	}
	return specs, nil
}

func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (*protocol.ToolResult, error) {
	params := map[string]any{
		"name":      name,
		"arguments": args,
	}
	if IsInternalUIContext(ctx) {
		params["internal_ui"] = true
	}
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl).Milliseconds(); rem > 23500 {
			params["timeout_ms"] = rem
		}
	}
	raw, err := c.Call(ctx, "tools/call", params)
	if err != nil {
		return nil, err
	}
	var res protocol.ToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) Close() {
	c.connMu.Lock()
	defer c.connMu.Unlock()
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}
