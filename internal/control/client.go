package control

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/luuray/gammu_go/internal/config"
	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/worker"
)

// DialFunc establishes a connection to the local control server (defaults to Unix socket dial).
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// DiscoverClientSocketPath locates the running daemon's Unix domain socket.
// Priority: explicit -socket flag -> -config YAML control_socket -> /run/gammu-smsd-go/... -> /tmp/gammu-smsd-go.sock.
func DiscoverClientSocketPath(explicitSocket, configPath string) string {
	if s := strings.TrimSpace(explicitSocket); s != "" {
		return s
	}
	if cp := strings.TrimSpace(configPath); cp != "" {
		if cfg, err := config.Load(cp); err == nil {
			cs := strings.TrimSpace(cfg.Service.ControlSocket)
			if cs != "" && !strings.EqualFold(cs, "none") && !strings.EqualFold(cs, "disabled") {
				return cs
			}
		}
	}
	if _, err := os.Stat(DefaultSystemSocketPath); err == nil {
		return DefaultSystemSocketPath
	}
	tmpSock := FallbackTempSocketPath()
	if _, err := os.Stat(tmpSock); err == nil {
		return tmpSock
	}
	return DefaultSystemSocketPath
}

// Client communicates with a running gammu-smsd-go daemon over its Unix domain socket.
type Client struct {
	socketPath string
	httpClient *http.Client
}

// NewClient constructs a control Client targeting socketPath (or using dialOverride for tests).
func NewClient(socketPath string, dialOverride DialFunc) *Client {
	dialFn := dialOverride
	if dialFn == nil {
		d := &net.Dialer{Timeout: 5 * time.Second}
		dialFn = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return d.DialContext(ctx, "unix", socketPath)
		}
	}
	return &Client{
		socketPath: socketPath,
		httpClient: &http.Client{
			Transport: &http.Transport{
				DialContext: dialFn,
			},
			Timeout: 95 * time.Second,
		},
	}
}

// Status queries GET /v1/status from the running daemon.
func (c *Client) Status(ctx context.Context) (*StatusResponse, error) {
	var resp StatusResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/status", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Devices queries GET /v1/devices from the running daemon.
func (c *Client) Devices(ctx context.Context) ([]DeviceDTO, error) {
	var resp []DeviceDTO
	if err := c.doJSON(ctx, http.MethodGet, "/v1/devices", nil, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func (c *Client) ProbeSIM(ctx context.Context, port string) (gammu.SIMIdentity, error) {
	var sim gammu.SIMIdentity
	err := c.doJSON(ctx, http.MethodPost, "/v1/probe-sim?port="+url.QueryEscape(port), nil, &sim)
	return sim, err
}

func (c *Client) RescanUSB(ctx context.Context) ([]worker.USBBinding, error) {
	var bindings []worker.USBBinding
	err := c.doJSON(ctx, http.MethodPost, "/v1/usb/rescan", nil, &bindings)
	return bindings, err
}

// Send dispatches POST /v1/send to transmit an SMS via the running daemon.
func (c *Client) Send(ctx context.Context, req SendRequest) (*SendResponse, error) {
	var resp SendResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/send", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// BindAlias dispatches POST /v1/alias to bind a persistent SIM shortcut alias.
func (c *Client) BindAlias(ctx context.Context, req AliasRequest) (*AliasResponse, error) {
	var resp AliasResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/alias", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody any, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, "http://unix"+path, bodyReader)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("无法连接到运行中的 gammu-smsd-go 服务 (socket: %s): %w\n提示：请确认服务已运行（systemctl status gammu-smsd-go），且当前用户对控制 socket 具有读写权限（或通过 -socket 指定路径）",
			c.socketPath, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp ErrorResponse
		if json.Unmarshal(raw, &errResp) == nil && errResp.Error != "" {
			return fmt.Errorf("%s", errResp.Error)
		}
		return fmt.Errorf("control API error (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	if respOut != nil {
		if err := json.Unmarshal(raw, respOut); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}
