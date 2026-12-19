package tci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"icom-tci-bridge/internal/audio"
	"icom-tci-bridge/internal/ws"
)

// TransceiverState is the authoritative TCI state snapshot mirrored to connected clients.
type TransceiverState struct {
	DeviceName string
	VFOMinHz   uint64
	VFOMaxHz   uint64
	VFOA       uint64
	VFOB       uint64
	Mode       string
	Split      bool
	PTT        bool
	Tune       bool
	Drive      int
	SMeterDBm  int
	TXPowerW   float64
	SWR        float64
}

// Handler receives commands and TX audio from TCI clients.
type Handler interface {
	OnSetVFO(ch int, hz uint64) error
	OnSetMode(modulation string) error
	OnSetSplit(on bool) error
	OnSetPTT(on bool) error
	OnSetDrive(pct int) error
	OnTXAudio(mono []float32)
	OnTXClientDisconnect()
	OnLog(msg string)
}

// ServerConfig configures a TCI WebSocket server instance.
type ServerConfig struct {
	ListenAddr     string
	ICOMSampleRate int
	InitialState   TransceiverState
}

// Server exposes a TCI 1.9 WebSocket endpoint for WSJT-X Improved / JTDX and loggers.
type Server struct {
	cfg     ServerConfig
	handler Handler

	httpSrv   *http.Server
	listeners []net.Listener

	stateMu sync.RWMutex
	state   TransceiverState

	clientsMu sync.Mutex
	clients   map[*tciClient]struct{}

	closed atomic.Bool
}

type tciClient struct {
	server *Server
	conn   *ws.Conn

	mu           sync.Mutex
	sampleRate   int
	format       uint32
	channels     uint32
	streamSample int // total scalar samples per packet (frames * channels)
	audioStarted bool
	rxSensors    bool
	txSensors    bool
	isTX         bool

	rxResampler *audio.Resampler
	txResampler *audio.Resampler
	rxBuf       []float32
	rxCount     uint32

	chronoCancel context.CancelFunc
	chronoCount  uint32
}

// NewServer constructs a TCI WebSocket server.
func NewServer(cfg ServerConfig, handler Handler) *Server {
	if cfg.ICOMSampleRate <= 0 {
		cfg.ICOMSampleRate = 48000
	}
	if cfg.InitialState.DeviceName == "" {
		cfg.InitialState.DeviceName = "ICOM-TCI"
	}
	if cfg.InitialState.VFOMinHz == 0 {
		cfg.InitialState.VFOMinHz = 30000
	}
	if cfg.InitialState.VFOMaxHz == 0 {
		cfg.InitialState.VFOMaxHz = 74800000
	}
	if cfg.InitialState.VFOA == 0 {
		cfg.InitialState.VFOA = 14074000
	}
	if cfg.InitialState.VFOB == 0 {
		cfg.InitialState.VFOB = cfg.InitialState.VFOA
	}
	if cfg.InitialState.Mode == "" {
		cfg.InitialState.Mode = "DIGU"
	}
	if cfg.InitialState.SMeterDBm == 0 {
		cfg.InitialState.SMeterDBm = -120
	}
	if cfg.InitialState.SWR < 1.0 {
		cfg.InitialState.SWR = 1.0
	}

	return &Server{
		cfg:     cfg,
		handler: handler,
		state:   cfg.InitialState,
		clients: make(map[*tciClient]struct{}),
	}
}

// Start binds the TCP listener(s) and begins accepting TCI WebSocket connections.
// For loopback addresses (127.0.0.1, localhost, ::1), it binds both IPv4 and IPv6
// loopback best-effort so clients resolving localhost to either family can connect.
func (s *Server) Start() error {
	host, _, err := net.SplitHostPort(s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("tci listen %s: %w", s.cfg.ListenAddr, err)
	}

	network := "tcp"
	if host == "127.0.0.1" {
		network = "tcp4"
	} else if host == "::1" {
		network = "tcp6"
	}

	primary, err := net.Listen(network, s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("tci listen %s: %w", s.cfg.ListenAddr, err)
	}
	s.listeners = []net.Listener{primary}

	_, actualPort, portErr := net.SplitHostPort(primary.Addr().String())
	if portErr == nil && actualPort != "" {
		if host == "127.0.0.1" || strings.EqualFold(host, "localhost") {
			if ln6, err6 := net.Listen("tcp6", net.JoinHostPort("::1", actualPort)); err6 == nil {
				s.listeners = append(s.listeners, ln6)
			}
		} else if host == "::1" {
			if ln4, err4 := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", actualPort)); err4 == nil {
				s.listeners = append(s.listeners, ln4)
			}
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleWS)
	s.httpSrv = &http.Server{Handler: mux}

	for _, ln := range s.listeners {
		listener := ln
		go func() {
			if err := s.httpSrv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logf("TCI server error (%s): %v", listener.Addr(), err)
			}
		}()
	}
	return nil
}

// Addr returns the actual bound address (useful when ListenAddr uses port :0).
func (s *Server) Addr() string {
	if len(s.listeners) > 0 {
		return s.listeners[0].Addr().String()
	}
	return s.cfg.ListenAddr
}

func (s *Server) logf(format string, args ...any) {
	if s.handler != nil {
		s.handler.OnLog(fmt.Sprintf(format, args...))
	}
}

// ClientCount returns the number of currently connected TCI WebSocket clients.
func (s *Server) ClientCount() int {
	s.clientsMu.Lock()
	defer s.clientsMu.Unlock()
	return len(s.clients)
}

// SetICOMSampleRate updates the target ICOM sample rate used by TX resamplers.
func (s *Server) SetICOMSampleRate(rate int) {
	if rate <= 0 {
		return
	}
	s.cfg.ICOMSampleRate = rate
}

// UpdateState updates the mirrored radio state and broadcasts deltas to all connected TCI clients.
func (s *Server) UpdateState(next TransceiverState) {
	s.stateMu.Lock()
	prev := s.state
	if next.DeviceName == "" {
		next.DeviceName = prev.DeviceName
	}
	if next.VFOMinHz == 0 {
		next.VFOMinHz = prev.VFOMinHz
	}
	if next.VFOMaxHz == 0 {
		next.VFOMaxHz = prev.VFOMaxHz
	}
	if next.VFOA == 0 {
		next.VFOA = prev.VFOA
	}
	if next.VFOB == 0 {
		next.VFOB = prev.VFOB
		if next.VFOB == 0 {
			next.VFOB = next.VFOA
		}
	}
	if next.Mode == "" {
		next.Mode = prev.Mode
	}
	if next.SWR < 1.0 {
		next.SWR = 1.0
	}
	next.Tune = prev.Tune
	s.state = next
	s.stateMu.Unlock()

	var msgs []string
	if next.VFOA != prev.VFOA && next.VFOA > 0 {
		msgs = append(msgs, fmt.Sprintf("vfo:0,0,%d;", next.VFOA))
		msgs = append(msgs, fmt.Sprintf("dds:0,%d;", next.VFOA))
		if !next.Split {
			msgs = append(msgs, fmt.Sprintf("tx_frequency:%d;", next.VFOA))
		}
	}
	if next.VFOB != prev.VFOB && next.VFOB > 0 {
		msgs = append(msgs, fmt.Sprintf("vfo:0,1,%d;", next.VFOB))
		if next.Split {
			msgs = append(msgs, fmt.Sprintf("tx_frequency:%d;", next.VFOB))
		}
	}
	if next.Mode != prev.Mode && next.Mode != "" {
		msgs = append(msgs, fmt.Sprintf("modulation:0,%s;", next.Mode))
	}
	if next.Split != prev.Split {
		msgs = append(msgs, fmt.Sprintf("split_enable:0,%t;", next.Split))
		txFreq := next.VFOA
		if next.Split && next.VFOB > 0 {
			txFreq = next.VFOB
		}
		if txFreq > 0 {
			msgs = append(msgs, fmt.Sprintf("tx_frequency:%d;", txFreq))
		}
	}
	if next.PTT != prev.PTT {
		msgs = append(msgs, fmt.Sprintf("trx:0,%t;", next.PTT))
	}
	if next.Drive != prev.Drive {
		msgs = append(msgs, fmt.Sprintf("drive:0,%d;", next.Drive))
	}
	if next.SMeterDBm != prev.SMeterDBm {
		msgs = append(msgs, fmt.Sprintf("rx_smeter:0,0,%d;", next.SMeterDBm))
		s.broadcastToRxSensors(fmt.Sprintf("rx_sensors:0,%d.0;", next.SMeterDBm))
	}
	txChanged := next.TXPowerW != prev.TXPowerW || next.SWR != prev.SWR || next.PTT != prev.PTT
	if next.TXPowerW != prev.TXPowerW {
		msgs = append(msgs, fmt.Sprintf("tx_power:%.1f;", next.TXPowerW))
	}
	if next.SWR != prev.SWR {
		msgs = append(msgs, fmt.Sprintf("tx_swr:%.1f;", next.SWR))
	}
	if txChanged {
		s.broadcastToTxSensors(fmt.Sprintf("tx_sensors:0,-10.0,%.1f,%.1f,%.1f;", next.TXPowerW, next.TXPowerW, next.SWR))
	}

	if len(msgs) > 0 {
		s.broadcastCommands(msgs...)
	}
}

func (s *Server) broadcastToTxSensors(msg string) {
	s.clientsMu.Lock()
	snapshot := make([]*tciClient, 0, len(s.clients))
	for cl := range s.clients {
		cl.mu.Lock()
		enabled := cl.txSensors
		cl.mu.Unlock()
		if enabled {
			snapshot = append(snapshot, cl)
		}
	}
	s.clientsMu.Unlock()

	b := []byte(msg)
	for _, cl := range snapshot {
		_ = cl.conn.WriteText(b)
	}
}

func (s *Server) broadcastToRxSensors(msg string) {
	s.clientsMu.Lock()
	snapshot := make([]*tciClient, 0, len(s.clients))
	for cl := range s.clients {
		cl.mu.Lock()
		enabled := cl.rxSensors
		cl.mu.Unlock()
		if enabled {
			snapshot = append(snapshot, cl)
		}
	}
	s.clientsMu.Unlock()

	b := []byte(msg)
	for _, cl := range snapshot {
		_ = cl.conn.WriteText(b)
	}
}

// PushRXAudio distributes incoming ICOM mono float32 RX audio to all clients with audio_start active.
func (s *Server) PushRXAudio(mono []float32, inSampleRate int) {
	if len(mono) == 0 || s.closed.Load() {
		return
	}

	s.clientsMu.Lock()
	snapshot := make([]*tciClient, 0, len(s.clients))
	for cl := range s.clients {
		snapshot = append(snapshot, cl)
	}
	s.clientsMu.Unlock()

	for _, cl := range snapshot {
		cl.pushRXAudio(mono, inSampleRate)
	}
}

func (s *Server) broadcastCommands(cmds ...string) {
	if len(cmds) == 0 {
		return
	}
	s.clientsMu.Lock()
	snapshot := make([]*tciClient, 0, len(s.clients))
	for cl := range s.clients {
		snapshot = append(snapshot, cl)
	}
	s.clientsMu.Unlock()

	for _, cmd := range cmds {
		if cmd == "" {
			continue
		}
		b := []byte(cmd)
		for _, cl := range snapshot {
			_ = cl.conn.WriteText(b)
		}
	}
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := ws.Upgrade(w, r)
	if err != nil {
		s.logf("TCI upgrade failed from %s (%s %s): %v", r.RemoteAddr, r.Method, r.URL.Path, err)
		return
	}

	cl := &tciClient{
		server:       s,
		conn:         conn,
		sampleRate:   48000,
		format:       SampleFloat32,
		channels:     2,
		streamSample: 2048,
	}

	s.logf("TCI client connected: %s", conn.RemoteAddr())

	if err := s.sendInitialSnapshot(cl); err != nil {
		s.logf("TCI initial snapshot failed for %s: %v", conn.RemoteAddr(), err)
		_ = conn.Close()
		return
	}

	s.clientsMu.Lock()
	s.clients[cl] = struct{}{}
	s.clientsMu.Unlock()

	var readErr error
	defer func() {
		cl.stopTXChrono()
		wasTX := cl.clearTX()
		s.clientsMu.Lock()
		delete(s.clients, cl)
		s.clientsMu.Unlock()
		_ = conn.Close()
		if wasTX && s.handler != nil {
			s.handler.OnTXClientDisconnect()
		}
		if readErr == nil || errors.Is(readErr, io.EOF) {
			s.logf("TCI client disconnected: %s", conn.RemoteAddr())
		} else {
			s.logf("TCI client disconnected: %s (err=%v)", conn.RemoteAddr(), readErr)
		}
	}()

	for {
		op, payload, err := conn.ReadMessage()
		if err != nil {
			readErr = err
			return
		}
		switch op {
		case ws.OpText:
			for _, cmd := range ParseCommands(string(payload)) {
				s.handleTextCommand(cl, cmd)
			}
		case ws.OpBinary:
			s.handleBinaryFrame(cl, payload)
		}
	}
}

func sanitizeDeviceName(name string) string {
	r := strings.NewReplacer(";", " ", ":", " ", ",", " ", "\r", " ", "\n", " ")
	out := strings.TrimSpace(r.Replace(name))
	if out == "" {
		return "ICOM-TCI"
	}
	return out
}

func (s *Server) sendInitialSnapshot(cl *tciClient) error {
	s.stateMu.RLock()
	st := s.state
	s.stateMu.RUnlock()

	if st.VFOA == 0 {
		st.VFOA = 14074000
	}
	if st.VFOB == 0 {
		st.VFOB = st.VFOA
	}
	if st.Mode == "" {
		st.Mode = "DIGU"
	}
	devName := sanitizeDeviceName(st.DeviceName)

	txFreq := st.VFOA
	if st.Split && st.VFOB > 0 {
		txFreq = st.VFOB
	}

	lines := []string{
		"protocol:ExpertSDR3,1.9;",
		fmt.Sprintf("device:%s;", devName),
		"receive_only:false;",
		"trx_count:1;",
		"channels_count:2;",
		fmt.Sprintf("vfo_limits:%d,%d;", st.VFOMinHz, st.VFOMaxHz),
		"if_limits:-15000,15000;",
		"modulations_list:AM,LSB,USB,CW,NFM,WFM,DIGL,DIGU,RTTY;",
		"iq_samplerate:48000;",
		fmt.Sprintf("audio_samplerate:%d;", cl.sampleRate),
		fmt.Sprintf("audio_stream_sample_type:%s;", SampleFormatName(cl.format)),
		fmt.Sprintf("audio_stream_channels:%d;", cl.channels),
		fmt.Sprintf("audio_stream_samples:%d;", cl.streamSample),
		fmt.Sprintf("dds:0,%d;", st.VFOA),
		"if:0,0,0;",
		"if:0,1,0;",
		fmt.Sprintf("vfo:0,0,%d;", st.VFOA),
		fmt.Sprintf("vfo:0,1,%d;", st.VFOB),
		fmt.Sprintf("modulation:0,%s;", st.Mode),
		"rx_filter_band:0,50,3050;",
		"rx_enable:0,true;",
		"rx_channel_enable:0,1,true;",
		"tx_enable:0,true;",
		fmt.Sprintf("split_enable:0,%t;", st.Split),
		fmt.Sprintf("drive:0,%d;", st.Drive),
		"tune_drive:0,10;",
		fmt.Sprintf("trx:0,%t;", st.PTT),
		fmt.Sprintf("tune:0,%t;", st.Tune),
		fmt.Sprintf("tx_frequency:%d;", txFreq),
		"volume:0;",
		"mute:false;",
		"sql_enable:0,false;",
		fmt.Sprintf("rx_smeter:0,0,%d;", st.SMeterDBm),
		"tx_power:0.0;",
		"tx_swr:1.0;",
		"start;",
		"ready;",
	}
	for _, line := range lines {
		if err := cl.conn.WriteText([]byte(line)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) handleTextCommand(cl *tciClient, cmd Command) {
	// Warn if a command targets a non-zero trx index (this bridge exposes trx 0 only)
	switch cmd.Name {
	case "vfo", "dds", "if", "modulation", "split_enable", "trx", "tune", "drive",
		"rx_enable", "tx_enable", "rx_channel_enable", "audio_start", "audio_stop":
		if len(cmd.Args) >= 1 && cmd.Args[0] != "" && cmd.Args[0] != "0" {
			s.logf("TCI cmd %s targets trx=%s (use TCI Client RX1 / trx=0)", cmd.Raw, cmd.Args[0])
			if cmd.Name == "rx_enable" {
				_ = cl.conn.WriteText([]byte(fmt.Sprintf("rx_enable:%s,false;", cmd.Args[0])))
				return
			}
			if cmd.Name == "tx_enable" {
				_ = cl.conn.WriteText([]byte(fmt.Sprintf("tx_enable:%s,false;", cmd.Args[0])))
				return
			}
		}
	}

	switch cmd.Name {
	case "start":
		s.logf("TCI cmd: start;")
		_ = cl.conn.WriteText([]byte("start;"))

	case "stop":
		s.logf("TCI cmd: stop;")

	case "protocol":
		_ = cl.conn.WriteText([]byte("protocol:ExpertSDR3,1.9;"))

	case "device":
		s.stateMu.RLock()
		dev := sanitizeDeviceName(s.state.DeviceName)
		s.stateMu.RUnlock()
		_ = cl.conn.WriteText([]byte(fmt.Sprintf("device:%s;", dev)))

	case "receive_only":
		_ = cl.conn.WriteText([]byte("receive_only:false;"))

	case "trx_count":
		_ = cl.conn.WriteText([]byte("trx_count:1;"))

	case "channels_count":
		_ = cl.conn.WriteText([]byte("channels_count:2;"))

	case "vfo_limits":
		s.stateMu.RLock()
		minHz, maxHz := s.state.VFOMinHz, s.state.VFOMaxHz
		s.stateMu.RUnlock()
		_ = cl.conn.WriteText([]byte(fmt.Sprintf("vfo_limits:%d,%d;", minHz, maxHz)))

	case "if_limits":
		_ = cl.conn.WriteText([]byte("if_limits:-15000,15000;"))

	case "modulations_list":
		_ = cl.conn.WriteText([]byte("modulations_list:AM,LSB,USB,CW,NFM,WFM,DIGL,DIGU,RTTY;"))

	case "iq_samplerate":
		_ = cl.conn.WriteText([]byte("iq_samplerate:48000;"))

	case "volume":
		_ = cl.conn.WriteText([]byte("volume:0;"))

	case "mute":
		_ = cl.conn.WriteText([]byte("mute:false;"))

	case "rx_mute":
		_ = cl.conn.WriteText([]byte("rx_mute:0,false;"))

	case "sql_enable":
		_ = cl.conn.WriteText([]byte("sql_enable:0,false;"))

	case "tx_power":
		s.stateMu.RLock()
		pwr := s.state.TXPowerW
		s.stateMu.RUnlock()
		_ = cl.conn.WriteText([]byte(fmt.Sprintf("tx_power:%.1f;", pwr)))

	case "tx_swr":
		s.stateMu.RLock()
		swr := s.state.SWR
		s.stateMu.RUnlock()
		if swr < 1.0 {
			swr = 1.0
		}
		_ = cl.conn.WriteText([]byte(fmt.Sprintf("tx_swr:%.1f;", swr)))

	case "tx_frequency":
		s.stateMu.RLock()
		txFreq := s.state.VFOA
		if s.state.Split && s.state.VFOB > 0 {
			txFreq = s.state.VFOB
		}
		s.stateMu.RUnlock()
		_ = cl.conn.WriteText([]byte(fmt.Sprintf("tx_frequency:%d;", txFreq)))

	case "tx_stream_audio_buffering":
		ms := "50"
		if len(cmd.Args) >= 1 && cmd.Args[0] != "" {
			ms = cmd.Args[0]
		}
		_ = cl.conn.WriteText([]byte(fmt.Sprintf("tx_stream_audio_buffering:%s;", ms)))

	case "if":
		// if:<trx>,<ch> (query) or if:<trx>,<ch>,<offset_hz> (set)
		ch := 0
		if len(cmd.Args) >= 2 {
			if parsed, err := strconv.Atoi(cmd.Args[1]); err == nil {
				ch = parsed
			}
		}
		if len(cmd.Args) >= 3 {
			offset, err := strconv.ParseInt(cmd.Args[2], 10, 64)
			if err == nil && offset != 0 && s.handler != nil {
				s.stateMu.RLock()
				base := s.state.VFOA
				s.stateMu.RUnlock()
				target := int64(base) + offset
				if target > 0 {
					hz := uint64(target)
					if setErr := s.handler.OnSetVFO(ch, hz); setErr != nil {
						s.logf("TCI if(%d,%d) error: %v", ch, offset, setErr)
						_ = cl.conn.WriteText([]byte(fmt.Sprintf("if:0,%d,0;", ch)))
					} else {
						s.stateMu.Lock()
						if ch == 0 {
							s.state.VFOA = hz
						} else {
							s.state.VFOB = hz
						}
						split := s.state.Split
						s.stateMu.Unlock()
						s.broadcastCommands(
							fmt.Sprintf("vfo:0,%d,%d;", ch, hz),
							fmt.Sprintf("if:0,%d,0;", ch),
						)
						if ch == 0 {
							s.broadcastCommands(fmt.Sprintf("dds:0,%d;", hz))
							if !split {
								s.broadcastCommands(fmt.Sprintf("tx_frequency:%d;", hz))
							}
						} else if split {
							s.broadcastCommands(fmt.Sprintf("tx_frequency:%d;", hz))
						}
						return
					}
				}
			}
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("if:0,%d,0;", ch)))
		} else {
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("if:0,%d,0;", ch)))
		}

	case "vfo":
		// vfo:<trx>,<ch>,<freq_hz> or query vfo:<trx>,<ch>
		if len(cmd.Args) >= 3 {
			s.logf("TCI cmd: %s", cmd.Raw)
			ch, err1 := strconv.Atoi(cmd.Args[1])
			hz, err2 := strconv.ParseUint(cmd.Args[2], 10, 64)
			if err1 == nil && err2 == nil && s.handler != nil {
				if err := s.handler.OnSetVFO(ch, hz); err == nil {
					s.stateMu.Lock()
					prevVFOA := s.state.VFOA
					curVFOB := s.state.VFOB
					if ch == 0 {
						s.state.VFOA = hz
					} else {
						s.state.VFOB = hz
						curVFOB = hz
					}
					split := s.state.Split
					s.stateMu.Unlock()
					s.broadcastCommands(fmt.Sprintf("vfo:0,%d,%d;", ch, hz))
					if ch == 0 {
						s.broadcastCommands(fmt.Sprintf("dds:0,%d;", hz))
						if !split {
							s.broadcastCommands(fmt.Sprintf("tx_frequency:%d;", hz))
						}
						// Wake up JTDX / WSJT-X band_change waiter (>1 MHz jump expects vfo:0,1,...)
						if hz > prevVFOA+1000000 || prevVFOA > hz+1000000 {
							if curVFOB == 0 {
								curVFOB = hz
							}
							s.broadcastCommands(fmt.Sprintf("vfo:0,1,%d;", curVFOB))
						}
					} else if split {
						s.broadcastCommands(fmt.Sprintf("tx_frequency:%d;", hz))
					}
				} else {
					s.logf("TCI vfo(%d,%d) error: %v", ch, hz, err)
					s.stateMu.RLock()
					cur := s.state.VFOA
					if ch != 0 {
						cur = s.state.VFOB
					}
					s.stateMu.RUnlock()
					_ = cl.conn.WriteText([]byte(fmt.Sprintf("vfo:0,%d,%d;", ch, cur)))
				}
			}
		} else if len(cmd.Args) == 2 {
			ch, _ := strconv.Atoi(cmd.Args[1])
			s.stateMu.RLock()
			hz := s.state.VFOA
			if ch != 0 {
				hz = s.state.VFOB
			}
			s.stateMu.RUnlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("vfo:0,%d,%d;", ch, hz)))
		}

	case "dds":
		if len(cmd.Args) >= 2 {
			hz, err := strconv.ParseUint(cmd.Args[1], 10, 64)
			if err == nil && s.handler != nil {
				if err := s.handler.OnSetVFO(0, hz); err == nil {
					s.stateMu.Lock()
					s.state.VFOA = hz
					s.stateMu.Unlock()
					s.broadcastCommands(
						fmt.Sprintf("dds:0,%d;", hz),
						fmt.Sprintf("vfo:0,0,%d;", hz),
					)
				} else {
					s.logf("TCI dds(%d) error: %v", hz, err)
					s.stateMu.RLock()
					cur := s.state.VFOA
					s.stateMu.RUnlock()
					_ = cl.conn.WriteText([]byte(fmt.Sprintf("dds:0,%d;", cur)))
				}
			}
		} else {
			s.stateMu.RLock()
			hz := s.state.VFOA
			s.stateMu.RUnlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("dds:0,%d;", hz)))
		}

	case "modulation":
		if len(cmd.Args) >= 2 {
			s.logf("TCI cmd: %s", cmd.Raw)
			mod := strings.ToUpper(cmd.Args[1])
			if s.handler != nil {
				if err := s.handler.OnSetMode(mod); err == nil {
					s.stateMu.Lock()
					s.state.Mode = mod
					s.stateMu.Unlock()
					s.broadcastCommands(fmt.Sprintf("modulation:0,%s;", mod))
				} else {
					s.logf("TCI modulation(%s) error: %v", mod, err)
					s.stateMu.RLock()
					cur := s.state.Mode
					s.stateMu.RUnlock()
					_ = cl.conn.WriteText([]byte(fmt.Sprintf("modulation:0,%s;", cur)))
				}
			}
		} else {
			s.stateMu.RLock()
			mod := s.state.Mode
			s.stateMu.RUnlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("modulation:0,%s;", mod)))
		}

	case "split_enable":
		var setArg string
		isSet := false
		if len(cmd.Args) >= 2 {
			setArg = cmd.Args[1]
			isSet = true
		} else if len(cmd.Args) == 1 && (strings.EqualFold(cmd.Args[0], "true") || strings.EqualFold(cmd.Args[0], "false")) {
			// WSJT-X Improved sends 1-arg split_enable:false; on connect
			setArg = cmd.Args[0]
			isSet = true
		}
		if isSet {
			s.logf("TCI cmd: %s", cmd.Raw)
			on := parseBoolArg(setArg)
			if s.handler != nil {
				if err := s.handler.OnSetSplit(on); err == nil {
					s.stateMu.Lock()
					s.state.Split = on
					txFreq := s.state.VFOA
					if on && s.state.VFOB > 0 {
						txFreq = s.state.VFOB
					}
					s.stateMu.Unlock()
					s.broadcastCommands(
						fmt.Sprintf("split_enable:0,%t;", on),
						fmt.Sprintf("tx_frequency:%d;", txFreq),
					)
				} else {
					s.logf("TCI split_enable(%t) error: %v", on, err)
					s.stateMu.RLock()
					cur := s.state.Split
					s.stateMu.RUnlock()
					_ = cl.conn.WriteText([]byte(fmt.Sprintf("split_enable:0,%t;", cur)))
				}
			}
		} else {
			s.stateMu.RLock()
			on := s.state.Split
			s.stateMu.RUnlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("split_enable:0,%t;", on)))
		}

	case "trx":
		if len(cmd.Args) >= 2 {
			on := parseBoolArg(cmd.Args[1])
			explicitTCI := len(cmd.Args) >= 3 && strings.EqualFold(cmd.Args[2], "tci")
			if s.handler != nil {
				s.logf("TCI cmd: %s", cmd.Raw)
				s.stateMu.RLock()
				beforePTT := s.state.PTT
				s.stateMu.RUnlock()
				if err := s.handler.OnSetPTT(on); err == nil {
					s.stateMu.Lock()
					changedAfter := s.state.PTT != on
					s.state.PTT = on
					s.stateMu.Unlock()
					if changedAfter {
						s.broadcastCommands(fmt.Sprintf("trx:0,%t;", on))
					} else if beforePTT == on {
						_ = cl.conn.WriteText([]byte(fmt.Sprintf("trx:0,%t;", on)))
					}
					if on && (explicitTCI || cl.isAudioStarted()) {
						cl.setTX(true)
						cl.startTXChrono()
					} else {
						cl.setTX(false)
						cl.stopTXChrono()
					}
				} else {
					s.logf("TCI trx(%t) error: %v", on, err)
					s.stateMu.RLock()
					cur := s.state.PTT
					s.stateMu.RUnlock()
					_ = cl.conn.WriteText([]byte(fmt.Sprintf("trx:0,%t;", cur)))
				}
			}
		} else {
			s.stateMu.RLock()
			on := s.state.PTT
			s.stateMu.RUnlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("trx:0,%t;", on)))
		}

	case "tune":
		if len(cmd.Args) >= 2 {
			on := parseBoolArg(cmd.Args[1])
			if s.handler != nil {
				if err := s.handler.OnSetPTT(on); err == nil {
					s.stateMu.Lock()
					s.state.Tune = on
					s.state.PTT = on
					s.stateMu.Unlock()
					s.broadcastCommands(
						fmt.Sprintf("tune:0,%t;", on),
						fmt.Sprintf("trx:0,%t;", on),
					)
				} else {
					s.logf("TCI tune(%t) error: %v", on, err)
					s.stateMu.RLock()
					cur := s.state.Tune
					s.stateMu.RUnlock()
					_ = cl.conn.WriteText([]byte(fmt.Sprintf("tune:0,%t;", cur)))
				}
			}
		} else {
			s.stateMu.RLock()
			on := s.state.Tune
			s.stateMu.RUnlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("tune:0,%t;", on)))
		}

	case "drive":
		if len(cmd.Args) >= 2 {
			pct, err := strconv.Atoi(cmd.Args[1])
			if err == nil && s.handler != nil {
				if pct < 0 {
					pct = 0
				} else if pct > 100 {
					pct = 100
				}
				if err := s.handler.OnSetDrive(pct); err == nil {
					s.stateMu.Lock()
					s.state.Drive = pct
					s.stateMu.Unlock()
					s.broadcastCommands(fmt.Sprintf("drive:0,%d;", pct))
				} else {
					s.logf("TCI drive(%d) error: %v", pct, err)
					s.stateMu.RLock()
					cur := s.state.Drive
					s.stateMu.RUnlock()
					_ = cl.conn.WriteText([]byte(fmt.Sprintf("drive:0,%d;", cur)))
				}
			}
		} else {
			s.stateMu.RLock()
			pct := s.state.Drive
			s.stateMu.RUnlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("drive:0,%d;", pct)))
		}

	case "audio_samplerate":
		if len(cmd.Args) >= 1 {
			if rate, err := strconv.Atoi(cmd.Args[0]); err == nil && rate >= 8000 && rate <= 96000 {
				cl.mu.Lock()
				cl.sampleRate = rate
				cl.rxResampler = nil
				cl.txResampler = nil
				cl.rxBuf = nil
				cl.mu.Unlock()
				_ = cl.conn.WriteText([]byte(fmt.Sprintf("audio_samplerate:%d;", rate)))
			}
		} else {
			cl.mu.Lock()
			rate := cl.sampleRate
			cl.mu.Unlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("audio_samplerate:%d;", rate)))
		}

	case "audio_stream_sample_type":
		if len(cmd.Args) >= 1 {
			if fmtCode, err := ParseSampleFormat(cmd.Args[0]); err == nil {
				cl.mu.Lock()
				cl.format = fmtCode
				cl.mu.Unlock()
				_ = cl.conn.WriteText([]byte(fmt.Sprintf("audio_stream_sample_type:%s;", SampleFormatName(fmtCode))))
			}
		} else {
			cl.mu.Lock()
			fmtCode := cl.format
			cl.mu.Unlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("audio_stream_sample_type:%s;", SampleFormatName(fmtCode))))
		}

	case "audio_stream_channels":
		if len(cmd.Args) >= 1 {
			if ch, err := strconv.Atoi(cmd.Args[0]); err == nil && (ch == 1 || ch == 2) {
				cl.mu.Lock()
				cl.channels = uint32(ch)
				cl.rxBuf = nil
				cl.mu.Unlock()
				_ = cl.conn.WriteText([]byte(fmt.Sprintf("audio_stream_channels:%d;", ch)))
			}
		} else {
			cl.mu.Lock()
			ch := cl.channels
			cl.mu.Unlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("audio_stream_channels:%d;", ch)))
		}

	case "audio_stream_samples":
		if len(cmd.Args) >= 1 {
			if n, err := strconv.Atoi(cmd.Args[0]); err == nil && n >= 64 && n <= 16384 {
				cl.mu.Lock()
				cl.streamSample = n
				cl.rxBuf = nil
				cl.mu.Unlock()
				_ = cl.conn.WriteText([]byte(fmt.Sprintf("audio_stream_samples:%d;", n)))
			}
		} else {
			cl.mu.Lock()
			n := cl.streamSample
			cl.mu.Unlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("audio_stream_samples:%d;", n)))
		}

	case "audio_start":
		cl.mu.Lock()
		cl.audioStarted = true
		cl.rxBuf = nil
		cl.mu.Unlock()
		s.logf("TCI cmd: audio_start:0;")
		_ = cl.conn.WriteText([]byte("audio_start:0;"))

	case "audio_stop":
		cl.mu.Lock()
		cl.audioStarted = false
		cl.rxBuf = nil
		cl.mu.Unlock()
		s.logf("TCI cmd: audio_stop:0;")
		_ = cl.conn.WriteText([]byte("audio_stop:0;"))

	case "rx_smeter":
		s.stateMu.RLock()
		dbm := s.state.SMeterDBm
		s.stateMu.RUnlock()
		_ = cl.conn.WriteText([]byte(fmt.Sprintf("rx_smeter:0,0,%d;", dbm)))

	case "rx_enable":
		_ = cl.conn.WriteText([]byte("rx_enable:0,true;"))

	case "tx_enable":
		_ = cl.conn.WriteText([]byte("tx_enable:0,true;"))

	case "rx_channel_enable":
		ch := "1"
		if len(cmd.Args) >= 2 && cmd.Args[1] != "" {
			ch = cmd.Args[1]
		}
		if len(cmd.Args) >= 3 {
			on := parseBoolArg(cmd.Args[2])
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("rx_channel_enable:0,%s,%t;", ch, on)))
		} else {
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("rx_channel_enable:0,%s,true;", ch)))
		}

	case "rx_filter_band":
		if len(cmd.Args) >= 3 {
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("rx_filter_band:0,%s,%s;", cmd.Args[1], cmd.Args[2])))
		} else {
			_ = cl.conn.WriteText([]byte("rx_filter_band:0,50,3050;"))
		}

	case "rx_sensors_enable":
		on := len(cmd.Args) >= 1 && parseBoolArg(cmd.Args[0])
		cl.mu.Lock()
		cl.rxSensors = on
		cl.mu.Unlock()
		if on {
			s.stateMu.RLock()
			dbm := s.state.SMeterDBm
			s.stateMu.RUnlock()
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("rx_sensors:0,%d.0;", dbm)))
		}

	case "tx_sensors_enable":
		on := len(cmd.Args) >= 1 && parseBoolArg(cmd.Args[0])
		cl.mu.Lock()
		cl.txSensors = on
		cl.mu.Unlock()
		if on {
			s.stateMu.RLock()
			pwr := s.state.TXPowerW
			swr := s.state.SWR
			s.stateMu.RUnlock()
			if swr < 1.0 {
				swr = 1.0
			}
			_ = cl.conn.WriteText([]byte(fmt.Sprintf("tx_sensors:0,-10.0,%.1f,%.1f,%.1f;", pwr, pwr, swr)))
		}

	default:
		s.logf("TCI cmd (ignored): %s", cmd.Raw)
	}
}

func (s *Server) handleBinaryFrame(cl *tciClient, frame []byte) {
	hdr, err := ParseStreamHeader(frame)
	if err != nil {
		return
	}
	if hdr.Type != StreamTXAudio {
		return
	}
	payload := frame[StreamHeaderSize:]
	if len(payload) == 0 {
		return
	}

	channels := hdr.Channels
	if channels != 1 && channels != 2 {
		cl.mu.Lock()
		channels = cl.channels
		cl.mu.Unlock()
		if channels != 1 && channels != 2 {
			channels = 2
		}
	}
	// JTDX/WSJT-X allocate Data_Stream with length*sizeof(float)*2 bytes; trim to declared sample count.
	if expectedBytes := int(hdr.Length) * audio.BytesPerSample(hdr.Format); expectedBytes > 0 && expectedBytes < len(payload) {
		payload = payload[:expectedBytes]
	}

	mono := audio.DecodeTCIPCM(payload, hdr.Format, channels)
	if len(mono) == 0 {
		return
	}

	inRate := int(hdr.SampleRate)
	if inRate <= 0 {
		cl.mu.Lock()
		inRate = cl.sampleRate
		cl.mu.Unlock()
	}
	outRate := s.cfg.ICOMSampleRate

	cl.mu.Lock()
	if cl.txResampler == nil || cl.txResampler.InRate() != inRate || cl.txResampler.OutRate() != outRate {
		cl.txResampler = audio.NewResampler(inRate, outRate)
	}
	resampled := cl.txResampler.Process(mono)
	cl.mu.Unlock()

	if len(resampled) > 0 && s.handler != nil {
		s.handler.OnTXAudio(resampled)
	}
}

func (cl *tciClient) pushRXAudio(mono []float32, inRate int) {
	cl.mu.Lock()
	if !cl.audioStarted {
		cl.mu.Unlock()
		return
	}
	targetRate := cl.sampleRate
	if cl.rxResampler == nil || cl.rxResampler.InRate() != inRate || cl.rxResampler.OutRate() != targetRate {
		cl.rxResampler = audio.NewResampler(inRate, targetRate)
	}
	samples := cl.rxResampler.Process(mono)
	if len(samples) == 0 {
		cl.mu.Unlock()
		return
	}
	cl.rxBuf = append(cl.rxBuf, samples...)

	channels := cl.channels
	if channels != 1 && channels != 2 {
		channels = 2
	}
	length := cl.streamSample
	if length < int(channels) {
		length = 2048
	}
	// Ensure total scalar length is a multiple of channels
	length -= length % int(channels)
	frames := length / int(channels)
	format := cl.format

	var packets [][]byte
	for len(cl.rxBuf) >= frames {
		chunk := cl.rxBuf[:frames]
		cl.rxBuf = cl.rxBuf[frames:]

		pcm := audio.EncodeTCIPCM(chunk, format, channels, 1.0)
		cl.rxCount++
		hdr := StreamHeader{
			Receiver:   0,
			SampleRate: uint32(targetRate),
			Format:     format,
			Codec:      0,
			CRC:        0,
			Length:     uint32(length),
			Type:       StreamRXAudio,
			Channels:   channels,
			Count:      cl.rxCount,
		}
		pkt := make([]byte, StreamHeaderSize+len(pcm))
		hdr.MarshalInto(pkt[:StreamHeaderSize])
		copy(pkt[StreamHeaderSize:], pcm)
		packets = append(packets, pkt)
	}
	cl.mu.Unlock()

	for _, pkt := range packets {
		if err := cl.conn.WriteBinary(pkt); err != nil {
			return
		}
	}
}

func (cl *tciClient) isAudioStarted() bool {
	cl.mu.Lock()
	v := cl.audioStarted
	cl.mu.Unlock()
	return v
}

func (cl *tciClient) setTX(v bool) {
	cl.mu.Lock()
	cl.isTX = v
	cl.mu.Unlock()
}

func (cl *tciClient) clearTX() bool {
	cl.mu.Lock()
	was := cl.isTX
	cl.isTX = false
	cl.mu.Unlock()
	return was
}

func (cl *tciClient) startTXChrono() {
	cl.stopTXChrono()

	cl.mu.Lock()
	rate := cl.sampleRate
	format := cl.format
	channels := cl.channels
	if channels != 1 && channels != 2 {
		channels = 2
	}
	length := cl.streamSample
	if length < int(channels) {
		length = 2048
	}
	length -= length % int(channels)
	frames := length / int(channels)
	ctx, cancel := context.WithCancel(context.Background())
	cl.chronoCancel = cancel
	cl.chronoCount = 0
	cl.mu.Unlock()

	interval := time.Duration(frames) * time.Second / time.Duration(rate)
	if interval < 2*time.Millisecond {
		interval = 2 * time.Millisecond
	}

	sendChrono := func() bool {
		cl.mu.Lock()
		cl.chronoCount++
		cnt := cl.chronoCount
		cl.mu.Unlock()

		hdr := StreamHeader{
			Receiver:   0,
			SampleRate: uint32(rate),
			Format:     format,
			Codec:      0,
			CRC:        0,
			Length:     uint32(length),
			Type:       StreamTXChrono,
			Channels:   channels,
			Count:      cnt,
		}
		return cl.conn.WriteBinary(hdr.Marshal()) == nil
	}

	go func() {
		// Pre-prime 2 chrono frames for jitter margin, then pace on wall-clock interval
		for i := 0; i < 2; i++ {
			if ctx.Err() != nil || !sendChrono() {
				return
			}
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !sendChrono() {
					return
				}
			}
		}
	}()
}

func (cl *tciClient) stopTXChrono() {
	cl.mu.Lock()
	cancel := cl.chronoCancel
	cl.chronoCancel = nil
	cl.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Close shuts down the TCI WebSocket server and disconnects all clients.
func (s *Server) Close() {
	if s.closed.Swap(true) {
		return
	}
	if s.httpSrv != nil {
		_ = s.httpSrv.Close()
	}
	for _, ln := range s.listeners {
		_ = ln.Close()
	}
	s.clientsMu.Lock()
	for cl := range s.clients {
		cl.stopTXChrono()
		_ = cl.conn.Close()
	}
	s.clientsMu.Unlock()
}

func parseBoolArg(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return s == "true" || s == "1" || s == "on"
}
