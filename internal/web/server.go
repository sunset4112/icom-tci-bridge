package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"runtime"
	"strings"
	"time"

	"icom-tci-bridge/internal/bridge"
	"icom-tci-bridge/internal/config"
)

// AppVersion is the semantic version reported by /api/app.
const AppVersion = "1.0.7"

//go:embed static/*
var staticFS embed.FS

// Server serves the built-in Web configuration and telemetry dashboard.
type Server struct {
	listenAddr string
	mgr        *bridge.Manager
	httpSrv    *http.Server
	listener   net.Listener
}

// NewServer creates a Web UI server bound to listenAddr (supports ":0" for ephemeral port).
func NewServer(listenAddr string, mgr *bridge.Manager) *Server {
	s := &Server{
		listenAddr: listenAddr,
		mgr:        mgr,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/api/app", s.handleApp)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/ptt-off-all", s.handlePTTOffAll)
	mux.HandleFunc("/api/clipboard", s.handleClipboard)
	mux.HandleFunc("/api/rigs", s.handleRigs)
	mux.HandleFunc("/api/rigs/", s.handleRigAction)

	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("/", http.FileServer(http.FS(sub)))

	s.httpSrv = &http.Server{
		Addr:              listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

// Start binds the TCP listener synchronously and serves HTTP in a background goroutine.
func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		return fmt.Errorf("web listen %s: %w", s.listenAddr, err)
	}
	s.listener = ln
	go func() {
		if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			// Server closed or fatal socket error
		}
	}()
	return nil
}

// Addr returns the bound listener address (e.g. "127.0.0.1:54321").
func (s *Server) Addr() string {
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.listenAddr
}

// Close gracefully stops the HTTP server.
func (s *Server) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.httpSrv.Shutdown(ctx)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleApp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":     AppVersion,
		"os":          runtime.GOOS,
		"arch":        runtime.GOARCH,
		"config_path": s.mgr.ConfigPath(),
		"web_addr":    s.Addr(),
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rigs":    s.mgr.Statuses(),
		"presets": config.AllModelPresets(),
	})
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.mgr.Config()
	for i := range cfg.Rigs {
		if cfg.Rigs[i].Password != "" {
			cfg.Rigs[i].Password = "********"
		}
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handlePTTOffAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mgr.ReleaseAllPTT()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRigs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var rc config.RigConfig
	if err := json.NewDecoder(r.Body).Decode(&rc); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if rc.Password == "" || rc.Password == "********" {
		for _, existing := range s.mgr.Config().Rigs {
			if existing.ID == rc.ID {
				rc.Password = existing.Password
				break
			}
		}
	}
	if err := s.mgr.UpsertRig(rc); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRigAction(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/rigs/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]

	if len(parts) == 1 && r.Method == http.MethodDelete {
		if err := s.mgr.DeleteRig(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	if len(parts) == 2 && r.Method == http.MethodPost {
		switch parts[1] {
		case "toggle":
			if err := s.mgr.ToggleRig(id); err != nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		case "reconnect":
			if err := s.mgr.ReconnectRig(id); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		case "ptt-off":
			if err := s.mgr.ReleasePTT(id); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		case "cat":
			var req struct {
				VFOA  *uint64 `json:"vfo_a"`
				VFOB  *uint64 `json:"vfo_b"`
				Mode  *string `json:"mode"`
				Split *bool   `json:"split"`
				Drive *int    `json:"drive"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			if err := s.mgr.SetRigCAT(id, req.VFOA, req.VFOB, req.Mode, req.Split, req.Drive); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		case "gains":
			var req struct {
				RXGain float64 `json:"rx_gain"`
				TXGain float64 `json:"tx_gain"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			if err := s.mgr.SetRigGains(id, req.RXGain, req.TXGain); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
	}

	http.NotFound(w, r)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
