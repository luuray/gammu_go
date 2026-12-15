package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/luuray/gammu_go/internal/gammu"
	"github.com/luuray/gammu_go/internal/store"
	"github.com/luuray/gammu_go/internal/worker"
)

var validRecipientRegexp = regexp.MustCompile(`^\+?[0-9]{3,20}$`)

// Controller abstracts the live daemon state exposed over the local control socket.
type Controller interface {
	StartedAt() time.Time
	Version() string
	InboxStorageMode() string
	DBHealth() store.DBHealthSnapshot
	DeviceSnapshots() []worker.DeviceStatusSnapshot
	ProbeSIM(ctx context.Context, port string) (gammu.SIMIdentity, error)
	RescanUSB(ctx context.Context) ([]worker.USBBinding, error)
	QueueStats(ctx context.Context) (store.QueueStats, error)
	SendSMS(ctx context.Context, selector, recipient, text, creatorID string) (worker.SendSMSOutcome, error)
	BindSIMAlias(ctx context.Context, selector, alias, label string) (worker.ResolvedSIM, string, error)
}

// ResolveDaemonSocketPath resolves the Unix socket path for the daemon.
// Returns ("", false) when control_socket is explicitly set to "none" or "disabled".
func ResolveDaemonSocketPath(configured string) (string, bool) {
	trimmed := strings.TrimSpace(configured)
	if strings.EqualFold(trimmed, "none") || strings.EqualFold(trimmed, "disabled") {
		return "", false
	}
	if trimmed != "" {
		return trimmed, true
	}

	sysDir := filepath.Dir(DefaultSystemSocketPath)
	if info, err := os.Stat(sysDir); err == nil && info.IsDir() {
		// Check if directory is writable by testing a temp probe or letting ListenUnixSafe handle it.
		if f, err := os.CreateTemp(sysDir, ".probe-*"); err == nil {
			name := f.Name()
			_ = f.Close()
			_ = os.Remove(name)
			return DefaultSystemSocketPath, true
		}
	} else if err := os.MkdirAll(sysDir, 0o755); err == nil {
		return DefaultSystemSocketPath, true
	}

	return FallbackTempSocketPath(), true
}

// ListenUnixSafe binds a Unix domain socket while refusing to clobber a socket
// actively held by another live gammu-smsd-go daemon instance.
func ListenUnixSafe(socketPath string, mode os.FileMode) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return nil, fmt.Errorf("create socket directory for %q: %w", socketPath, err)
	}

	if _, err := os.Lstat(socketPath); err == nil {
		conn, dialErr := net.DialTimeout("unix", socketPath, 300*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("control socket %q is already in use by a running gammu-smsd-go instance", socketPath)
		}
		if rmErr := os.Remove(socketPath); rmErr != nil {
			return nil, fmt.Errorf("remove stale control socket %q: %w", socketPath, rmErr)
		}
	}

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("listen unix socket %q: %w", socketPath, err)
	}
	if mode > 0 {
		if err := os.Chmod(socketPath, mode); err != nil {
			_ = ln.Close()
			_ = os.Remove(socketPath)
			return nil, fmt.Errorf("chmod control socket %q: %w", socketPath, err)
		}
	}
	return ln, nil
}

// Server serves the local HTTP-over-Unix-Socket control API for CLI management commands.
type Server struct {
	ctrl       Controller
	socketPath string
	logger     *slog.Logger
	httpServer *http.Server
	now        func() time.Time

	wg sync.WaitGroup
}

// NewServer constructs a local control plane Server.
func NewServer(ctrl Controller, socketPath string, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		ctrl:       ctrl,
		socketPath: socketPath,
		logger:     logger,
		now:        time.Now,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", s.handleStatus)
	mux.HandleFunc("/v1/devices", s.handleDevices)
	mux.HandleFunc("POST /v1/probe-sim", s.handleProbeSIM)
	mux.HandleFunc("POST /v1/rescan", s.handleRescanUSB)
	mux.HandleFunc("POST /v1/usb/rescan", s.handleRescanUSB)
	mux.HandleFunc("/v1/send", s.handleSend)
	mux.HandleFunc("/v1/alias", s.handleAlias)

	s.httpServer = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

// Start begins serving control requests on ln in a background goroutine.
func (s *Server) Start(ln net.Listener) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("control socket server exited unexpectedly", "error", err)
		}
	}()
}

// Shutdown gracefully stops the HTTP server, waits for it to exit, and removes the Unix socket file.
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.httpServer.Shutdown(ctx)
	s.wg.Wait()
	if s.socketPath != "" {
		_ = os.Remove(s.socketPath)
	}
	return err
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "method not allowed"})
		return
	}

	now := s.now()
	uptime := int64(now.Sub(s.ctrl.StartedAt()).Seconds())
	if uptime < 0 {
		uptime = 0
	}

	dbHealth := s.ctrl.DBHealth()
	var queueDTO QueueStatusDTO
	if dbHealth.Online {
		qCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		qStats, qErr := s.ctrl.QueueStats(qCtx)
		cancel()
		if qErr != nil {
			queueDTO.QueryError = qErr.Error()
		} else {
			queueDTO.Pending = qStats.Pending
			queueDTO.Sent = qStats.Sent
			queueDTO.Failed = qStats.Failed
		}
	} else {
		queueDTO.QueryError = "database offline"
	}

	devices, onlineCount := s.buildDeviceDTOs(now)

	resp := StatusResponse{
		Version:          s.ctrl.Version(),
		PID:              os.Getpid(),
		StartedAt:        s.ctrl.StartedAt(),
		UptimeSeconds:    uptime,
		SocketPath:       s.socketPath,
		InboxStorageMode: s.ctrl.InboxStorageMode(),
		Database: DBStatusDTO{
			Online:         dbHealth.Online,
			Migrated:       dbHealth.Migrated,
			ReconnectCount: dbHealth.ReconnectCount,
			LastError:      dbHealth.LastError,
		},
		Queue:         queueDTO,
		OnlineDevices: onlineCount,
		TotalDevices:  len(devices),
		Devices:       devices,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "method not allowed"})
		return
	}
	devices, _ := s.buildDeviceDTOs(s.now())
	writeJSON(w, http.StatusOK, devices)
}

func (s *Server) handleProbeSIM(w http.ResponseWriter, r *http.Request) {
	port := strings.TrimSpace(r.URL.Query().Get("port"))
	if port == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "port is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	sim, err := s.ctrl.ProbeSIM(ctx, port)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, sim)
}

func (s *Server) handleRescanUSB(w http.ResponseWriter, r *http.Request) {
	bindings, err := s.ctrl.RescanUSB(r.Context())
	if err != nil {
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, bindings)
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "method not allowed"})
		return
	}

	var req SendRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("invalid request JSON: %v", err)})
		return
	}

	req.Selector = strings.TrimSpace(req.Selector)
	req.Recipient = strings.TrimSpace(req.Recipient)
	if req.Selector == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "selector (SIM alias/ID/phone/ICCID/port) is required"})
		return
	}
	if !validRecipientRegexp.MatchString(req.Recipient) {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("invalid recipient phone number %q", req.Recipient)})
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "SMS text content must not be empty"})
		return
	}
	creator := strings.TrimSpace(req.CreatorID)
	if creator == "" {
		creator = "cli"
	}

	sendCtx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	outcome, err := s.ctrl.SendSMS(sendCtx, req.Selector, req.Recipient, req.Text, creator)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, SendResponse{
		PhoneID:      outcome.PhoneID,
		DeviceLabel:  outcome.DeviceLabel,
		PrimaryAlias: outcome.PrimaryAlias,
		SIMICCID:     outcome.SIMICCID,
		SIMNumber:    outcome.SIMNumber,
		Port:         outcome.Port,
		Recipient:    outcome.Recipient,
		PartsCount:   outcome.PartsCount,
		MessageRef:   outcome.MessageRef,
		DurationMs:   outcome.Duration.Milliseconds(),
	})
}

func (s *Server) handleAlias(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, ErrorResponse{Error: "method not allowed"})
		return
	}

	var req AliasRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: fmt.Sprintf("invalid request JSON: %v", err)})
		return
	}

	sim, port, err := s.ctrl.BindSIMAlias(r.Context(), req.Selector, req.Alias, req.Label)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, AliasResponse{
		EffectiveID:  sim.EffectiveID,
		Label:        sim.Label,
		PrimaryAlias: sim.PrimaryAlias,
		Aliases:      sim.Aliases,
		PhoneNumber:  sim.PhoneNumber,
		ICCID:        sim.ICCID,
		Port:         port,
	})
}

func (s *Server) buildDeviceDTOs(now time.Time) ([]DeviceDTO, int) {
	snaps := s.ctrl.DeviceSnapshots()
	out := make([]DeviceDTO, 0, len(snaps))
	onlineCount := 0
	for _, snap := range snaps {
		dto := DeviceDTO{
			Port:             snap.Port,
			SlotID:           snap.SlotID,
			State:            string(snap.State),
			SIMID:            snap.PhoneID,
			Label:            snap.Label,
			PrimaryAlias:     snap.PrimaryAlias,
			Aliases:          snap.Aliases,
			PhoneNumber:      snap.PhoneNumber,
			ICCID:            snap.ICCID,
			IMEI:             snap.IMEI,
			NetName:          snap.NetName,
			Signal:           snap.Signal,
			ReconnectCount:   snap.ReconnectCount,
			PendingMultipart: snap.PendingMultipart,
			LastError:        snap.LastError,
		}
		if snap.State == worker.StateOnline {
			onlineCount++
			if !snap.ConnectedSince.IsZero() {
				cs := snap.ConnectedSince
				dto.ConnectedSince = &cs
				up := int64(now.Sub(cs).Seconds())
				if up < 0 {
					up = 0
				}
				dto.UptimeSeconds = up
			}
		}
		out = append(out, dto)
	}
	return out, onlineCount
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
