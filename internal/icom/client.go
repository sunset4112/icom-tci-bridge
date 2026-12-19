package icom

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// RadioState holds the live transceiver state mirrored from CI-V.
type RadioState struct {
	Connected bool
	RadioName string
	CIVAddr   byte
	VFOA      uint64
	VFOB      uint64
	Mode      string
	Split     bool
	PTT        bool
	Drive      int // 0..100 %
	SMeterDBm  int
	TXPowerPct float64 // 0..100 % measured via 0x15 0x11
	TXPowerW   float64 // estimated Watts from model max power
	SWR        float64 // 1.0..9.9 measured via 0x15 0x12
}

// ClientConfig configures a connection to an ICOM transceiver over LAN/WLAN.
type ClientConfig struct {
	Host            string
	ControlPort     int
	Username        string
	Password        string
	Model           string
	CIVAddr         byte
	AutoCIVAddr     bool
	AudioSampleRate int
	TXBufferMs      int
	PollInterval    time.Duration
	RecvTimeout     time.Duration
	ClientName      string
}

// Client implements the ICOM LAN/RS-BA1 UDP protocol (Control + CI-V + Audio).
type Client struct {
	cfg ClientConfig

	ctrlStream  *UDPStream
	civStream   *UDPStream
	audioStream *UDPStream

	innerSeq atomic.Uint32
	civSeq   atomic.Uint32
	audioSeq atomic.Uint32

	tokRequest [2]byte
	token      [4]byte
	radioInfo  RadioInfo
	civAddr    atomic.Uint32

	// Handshake response channels
	loginCh  chan LoginResponse
	capCh    chan RadioInfo
	statusCh chan StatusResponse

	// CI-V framing & serialized request/waiter
	civBufMu   sync.Mutex
	civBuf     []byte
	civReqMu   sync.Mutex
	waitMu     sync.Mutex
	waiters    []*civWaiter
	useLegacy         atomic.Bool // fallback from 0x25/0x26 to 0x03/0x04/0x05/0x06/0x1A06
	pollInFlight      atomic.Bool
	vfobFailCount     atomic.Int32
	vfobBackoffUntil  atomic.Int64
	splitFailCount    atomic.Int32
	splitBackoffUntil atomic.Int64
	txAudioMu         sync.Mutex

	stateMu sync.RWMutex
	state   RadioState

	onState func(RadioState)
	onAudio func(pcm16LE []byte)
	onLog   func(string)
	onError func(error)

	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed atomic.Bool
}

type civWaiter struct {
	match func(frame []byte) bool
	ch    chan []byte
}

// NewClient constructs a new ICOM LAN client (not yet connected).
func NewClient(cfg ClientConfig) *Client {
	if cfg.ControlPort <= 0 {
		cfg.ControlPort = 50001
	}
	if cfg.AudioSampleRate <= 0 {
		cfg.AudioSampleRate = 48000
	}
	if cfg.TXBufferMs <= 0 {
		cfg.TXBufferMs = 100
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 500 * time.Millisecond
	}
	if cfg.RecvTimeout <= 0 {
		cfg.RecvTimeout = DefaultRecvTimeout
	}
	if cfg.ClientName == "" {
		cfg.ClientName = "icom-tci"
	}
	if cfg.CIVAddr == 0 {
		cfg.CIVAddr = DefaultIC7300MK2Addr
	}

	c := &Client{
		cfg:      cfg,
		loginCh:  make(chan LoginResponse, 4),
		capCh:    make(chan RadioInfo, 4),
		statusCh: make(chan StatusResponse, 4),
		state: RadioState{
			RadioName: cfg.Model,
			CIVAddr:   cfg.CIVAddr,
			Mode:      "DIGU",
			SMeterDBm: -120,
			SWR:       1.0,
		},
	}
	c.civAddr.Store(uint32(cfg.CIVAddr))
	return c
}

// SetCallbacks configures state, audio, log, and fatal-error callbacks.
func (c *Client) SetCallbacks(onState func(RadioState), onAudio func([]byte), onLog func(string), onError func(error)) {
	c.onState = onState
	c.onAudio = onAudio
	c.onLog = onLog
	c.onError = onError
}

func (c *Client) logf(format string, args ...any) {
	if c.onLog != nil {
		c.onLog(fmt.Sprintf(format, args...))
	}
}

// State returns a snapshot of the current transceiver state.
func (c *Client) State() RadioState {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.state
}

func (c *Client) updateState(fn func(s *RadioState)) {
	c.stateMu.Lock()
	fn(&c.state)
	snap := c.state
	c.stateMu.Unlock()
	if c.onState != nil {
		c.onState(snap)
	}
}

// Connect performs full Control authentication, ConnInfo negotiation, and opens CI-V & Audio UDP streams.
func (c *Client) Connect(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	c.cancel = cancel

	ctrlAddr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("%s:%d", c.cfg.Host, c.cfg.ControlPort))
	if err != nil {
		cancel()
		return fmt.Errorf("resolve control addr: %w", err)
	}

	c.ctrlStream, err = NewUDPStream("ctrl", c.cfg.Host)
	if err != nil {
		cancel()
		return err
	}
	c.civStream, err = NewUDPStream("civ", c.cfg.Host)
	if err != nil {
		c.ctrlStream.Disconnect()
		cancel()
		return err
	}
	c.audioStream, err = NewUDPStream("audio", c.cfg.Host)
	if err != nil {
		c.ctrlStream.Disconnect()
		c.civStream.Disconnect()
		cancel()
		return err
	}

	c.ctrlStream.SetRecvTimeout(c.cfg.RecvTimeout)
	c.civStream.SetRecvTimeout(c.cfg.RecvTimeout)
	c.audioStream.SetRecvTimeout(2 * c.cfg.RecvTimeout)

	c.ctrlStream.SetHandlers(c.handleControlPacket, func(err error) {
		if !c.closed.Load() {
			c.logf("Stream error: %v", err)
			if c.onError != nil {
				c.onError(err)
			}
		}
	})
	c.ctrlStream.Start(ctx, ctrlAddr)

	hsCtx, hsCancel := context.WithTimeout(ctx, 5*time.Second)
	err = c.ctrlStream.Handshake(hsCtx)
	hsCancel()
	if err != nil {
		c.Close()
		return fmt.Errorf("control handshake: %w", err)
	}
	c.logf("Control UDP handshake OK (remoteID=0x%08X)", c.ctrlStream.RemoteID())

	// Step 1: Login (0x80) -> wait LoginResponse (0x60)
	_, _ = rand.Read(c.tokRequest[:])
	if c.tokRequest == [2]byte{0, 0} {
		c.tokRequest = [2]byte{0x12, 0x34}
	}
	loginInner := uint16(c.innerSeq.Add(1))
	err = c.ctrlStream.SendTracked(func(seq uint16, sentID, rcvdID uint32) []byte {
		return BuildLoginPacket(seq, sentID, rcvdID, loginInner, c.tokRequest, c.cfg.Username, c.cfg.Password, c.cfg.ClientName)
	})
	if err != nil {
		c.Close()
		return fmt.Errorf("send login: %w", err)
	}

	var loginResp LoginResponse
	select {
	case loginResp = <-c.loginCh:
	case <-time.After(5 * time.Second):
		c.Close()
		return errors.New("login response timeout")
	case <-ctx.Done():
		c.Close()
		return ctx.Err()
	}

	if loginResp.ErrorCode == 0xFEFFFFFF || loginResp.ErrorCode == 0xFFFFFFFF {
		c.Close()
		return fmt.Errorf("authentication failed (error=0x%08X): check username/password", loginResp.ErrorCode)
	}
	c.token = loginResp.Token
	if loginResp.TokRequest != [2]byte{0, 0} {
		c.tokRequest = loginResp.TokRequest
	}
	c.logf("Authenticated (%s), token=0x%08X", loginResp.Connection, binary.BigEndian.Uint32(c.token[:]))

	// Step 2: Token Ack (0x40, type=0x02) -> wait Capabilities (0xA8+) or Radio ConnInfo (0x90)
	ackInner := uint16(c.innerSeq.Add(1))
	err = c.ctrlStream.SendTracked(func(seq uint16, sentID, rcvdID uint32) []byte {
		return BuildTokenPacket(seq, sentID, rcvdID, TokenAck, ackInner, c.tokRequest, c.token)
	})
	if err != nil {
		c.Close()
		return fmt.Errorf("send token ack: %w", err)
	}

	var info RadioInfo
	select {
	case info = <-c.capCh:
	case <-time.After(5 * time.Second):
		c.Close()
		return errors.New("capabilities/conninfo timeout")
	case <-ctx.Done():
		c.Close()
		return ctx.Err()
	}
	c.radioInfo = info
	if info.Name != "" {
		c.updateState(func(s *RadioState) { s.RadioName = info.Name })
	}
	if c.cfg.AutoCIVAddr && info.HasCIV {
		c.civAddr.Store(uint32(info.CIVAddr))
		c.updateState(func(s *RadioState) { s.CIVAddr = info.CIVAddr })
	}
	c.logf("Radio capabilities: name=%q civ=0x%02X", c.State().RadioName, byte(c.civAddr.Load()))

	// Step 3: Send Client ConnInfo (0x90) with local CI-V and Audio ephemeral ports
	connInner := uint16(c.innerSeq.Add(1))
	localCivPort := uint32(c.civStream.LocalPort())
	localAudioPort := uint32(c.audioStream.LocalPort())
	radioName := info.Name
	if radioName == "" {
		radioName = c.cfg.Model
	}
	err = c.ctrlStream.SendTracked(func(seq uint16, sentID, rcvdID uint32) []byte {
		return BuildConnInfoPacket(ConnInfoParams{
			Seq:            seq,
			SentID:         sentID,
			RcvdID:         rcvdID,
			InnerSeq:       connInner,
			TokRequest:     c.tokRequest,
			Token:          c.token,
			RadioGUID:      info.GUID,
			RadioName:      radioName,
			Username:       c.cfg.Username,
			RXEnable:       true,
			TXEnable:       true,
			RXCodec:        CodecPCM16_1ch,
			TXCodec:        CodecPCM16_1ch,
			RXSampleRate:   uint32(c.cfg.AudioSampleRate),
			TXSampleRate:   uint32(c.cfg.AudioSampleRate),
			LocalCIVPort:   localCivPort,
			LocalAudioPort: localAudioPort,
			TXBufferMs:     uint32(c.cfg.TXBufferMs),
		})
	})
	if err != nil {
		c.Close()
		return fmt.Errorf("send conninfo: %w", err)
	}

	var statusResp StatusResponse
	select {
	case statusResp = <-c.statusCh:
	case <-time.After(5 * time.Second):
		c.Close()
		return errors.New("status packet (0x50) timeout")
	case <-ctx.Done():
		c.Close()
		return ctx.Err()
	}
	if statusResp.ErrorCode == 0xFFFFFFFF || statusResp.ErrorCode == 0xFEFFFFFF {
		c.Close()
		return fmt.Errorf("radio rejected stream setup (status=0x%08X)", statusResp.ErrorCode)
	}
	remoteCivPort := int(statusResp.CIVPort)
	remoteAudioPort := int(statusResp.AudioPort)
	if remoteCivPort == 0 {
		remoteCivPort = c.cfg.ControlPort + 1
	}
	if remoteAudioPort == 0 {
		remoteAudioPort = c.cfg.ControlPort + 2
	}
	c.logf("Stream ports assigned: remote civ=%d audio=%d (local civ=%d audio=%d)",
		remoteCivPort, remoteAudioPort, localCivPort, localAudioPort)

	// Step 4: Connect CI-V stream and open serial tunnel
	civAddr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("%s:%d", c.cfg.Host, remoteCivPort))
	if err != nil {
		c.Close()
		return err
	}
	c.civStream.SetHandlers(c.handleCIVPacket, func(err error) {
		if !c.closed.Load() {
			c.logf("Stream error: %v", err)
			if c.onError != nil {
				c.onError(err)
			}
		}
	})
	c.civStream.Start(ctx, civAddr)
	civHS, civCancel := context.WithTimeout(ctx, 5*time.Second)
	err = c.civStream.Handshake(civHS)
	civCancel()
	if err != nil {
		c.Close()
		return fmt.Errorf("civ handshake: %w", err)
	}

	openSeq := uint16(c.civSeq.Add(1))
	err = c.civStream.SendTracked(func(seq uint16, sentID, rcvdID uint32) []byte {
		return BuildOpenClosePacket(seq, sentID, rcvdID, openSeq, true)
	})
	if err != nil {
		c.Close()
		return fmt.Errorf("open civ stream: %w", err)
	}

	// Step 5: Connect Audio stream
	audioAddr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("%s:%d", c.cfg.Host, remoteAudioPort))
	if err != nil {
		c.Close()
		return err
	}
	c.audioStream.SetHandlers(c.handleAudioPacket, func(err error) {
		if !c.closed.Load() {
			c.logf("Stream error: %v", err)
			if c.onError != nil {
				c.onError(err)
			}
		}
	})
	c.audioStream.Start(ctx, audioAddr)
	audHS, audCancel := context.WithTimeout(ctx, 5*time.Second)
	err = c.audioStream.Handshake(audHS)
	audCancel()
	if err != nil {
		c.Close()
		return fmt.Errorf("audio handshake: %w", err)
	}

	c.updateState(func(s *RadioState) { s.Connected = true })
	c.logf("Connected to %s (%s:%d) audio=%dHz", c.State().RadioName, c.cfg.Host, c.cfg.ControlPort, c.cfg.AudioSampleRate)

	// Start token renewal & state polling loops
	c.wg.Add(2)
	go c.tokenRenewLoop(ctx)
	go c.pollLoop(ctx)

	// Initial state fetch
	go c.PollOnce(ctx)
	return nil
}

func (c *Client) handleControlPacket(pkt []byte) {
	switch len(pkt) {
	case LenLoginReply:
		resp, err := ParseLoginResponse(pkt)
		if err == nil {
			select {
			case c.loginCh <- resp:
			default:
			}
		}
	case LenStatus:
		st, err := ParseStatusPacket(pkt)
		if err == nil {
			select {
			case c.statusCh <- st:
			default:
			}
		}
	case LenConnInfo:
		info, err := ParseRadioConnInfo(pkt)
		if err == nil {
			select {
			case c.capCh <- info:
			default:
			}
		}
	default:
		if len(pkt) >= LenCapabilities {
			radios, err := ParseCapabilities(pkt)
			if err == nil && len(radios) > 0 {
				select {
				case c.capCh <- radios[0]:
				default:
				}
			}
		}
	}
}

func (c *Client) handleCIVPacket(pkt []byte) {
	payload, _, ok := ParseCIVDataPacket(pkt)
	if !ok || len(payload) == 0 {
		return
	}

	c.civBufMu.Lock()
	c.civBuf = append(c.civBuf, payload...)
	frames, rem := ExtractCIVFrames(c.civBuf)
	if len(rem) > 256 {
		rem = nil
	}
	c.civBuf = rem
	c.civBufMu.Unlock()

	for _, f := range frames {
		c.dispatchCIVFrame(f)
	}
}

func (c *Client) dispatchCIVFrame(frame []byte) {
	if len(frame) < 6 {
		return
	}
	from := frame[3]
	if from == ControllerAddr {
		// Ignore echoed controller frames
		return
	}

	// Notify any waiting synchronous command
	c.waitMu.Lock()
	var remaining []*civWaiter
	for _, w := range c.waiters {
		if w.match(frame) {
			select {
			case w.ch <- frame:
			default:
			}
		} else {
			remaining = append(remaining, w)
		}
	}
	c.waiters = remaining
	c.waitMu.Unlock()

	// Process unsolicited / response state updates
	cmd := frame[4]
	data := frame[5 : len(frame)-1]

	switch cmd {
	case 0x00, 0x03: // Transceive or Read Selected Freq
		if len(data) >= 5 {
			if hz, err := DecodeFreqBCD(data[:5]); err == nil {
				c.updateState(func(s *RadioState) {
					s.VFOA = hz
					if s.VFOB == 0 {
						s.VFOB = hz
					}
				})
			}
		}
	case 0x25: // Selected / Unselected VFO freq
		if len(data) >= 6 {
			if hz, err := DecodeFreqBCD(data[1:6]); err == nil {
				if data[0] == 0x00 {
					c.updateState(func(s *RadioState) {
						s.VFOA = hz
						if s.VFOB == 0 {
							s.VFOB = hz
						}
					})
				} else if data[0] == 0x01 {
					c.updateState(func(s *RadioState) { s.VFOB = hz })
				}
			}
		}
	case 0x01, 0x04: // Transceive or Read Mode
		if len(data) >= 1 {
			m := data[0]
			c.updateState(func(s *RadioState) {
				isData := s.Mode == "DIGU" || s.Mode == "DIGL"
				s.Mode = ICOMModeToTCI(m, isData)
			})
		}
	case 0x26: // Selected / Unselected Mode + DATA mode
		if len(data) >= 3 && data[0] == 0x00 {
			m := data[1]
			isData := data[2] == 0x01
			c.updateState(func(s *RadioState) {
				s.Mode = ICOMModeToTCI(m, isData)
			})
		}
	case 0x0F: // Split
		if len(data) >= 1 {
			split := data[0] != 0x00
			c.updateState(func(s *RadioState) { s.Split = split })
		}
	case 0x1C: // PTT
		if len(data) >= 2 && data[0] == 0x00 {
			ptt := data[1] != 0x00
			c.updateState(func(s *RadioState) {
				s.PTT = ptt
				if !ptt {
					s.TXPowerPct = 0
					s.TXPowerW = 0
					s.SWR = 1.0
				}
			})
		}
	case 0x14: // RF Power
		if len(data) >= 3 && data[0] == 0x0A {
			if lvl, err := DecodeLevelBCD(data[1:3]); err == nil {
				c.updateState(func(s *RadioState) { s.Drive = CIVLevelToPercent(lvl) })
			}
		}
	case 0x15: // Meters (S-meter 0x02, Po 0x11, SWR 0x12)
		if len(data) >= 3 {
			switch data[0] {
			case 0x02:
				if raw, err := DecodeLevelBCD(data[1:3]); err == nil {
					c.updateState(func(s *RadioState) { s.SMeterDBm = SMeterToDBm(raw) })
				}
			case 0x11:
				if raw, err := DecodeLevelBCD(data[1:3]); err == nil {
					pct := PoMeterToPercent(raw)
					c.updateState(func(s *RadioState) {
						s.TXPowerPct = math.Round(pct*10) / 10
						s.TXPowerW = math.Round(pct/100.0*MaxPowerWatts(c.cfg.Model, s.VFOA)*10) / 10
					})
				}
			case 0x12:
				if raw, err := DecodeLevelBCD(data[1:3]); err == nil {
					swr := SWRMeterToRatio(raw)
					c.updateState(func(s *RadioState) {
						s.SWR = math.Round(swr*10) / 10
					})
				}
			}
		}
	case 0x1A: // DATA mode subcommand 0x06
		if len(data) >= 2 && data[0] == 0x06 {
			isData := data[1] != 0x00
			c.updateState(func(s *RadioState) {
				m, _, _ := TCIModeToICOM(s.Mode)
				s.Mode = ICOMModeToTCI(m, isData)
			})
		}
	}
}

func (c *Client) handleAudioPacket(pkt []byte) {
	pcm, _, ok := ParseAudioPacket(pkt)
	if !ok || len(pcm) == 0 {
		return
	}
	if c.onAudio != nil {
		c.onAudio(pcm)
	}
}

func (c *Client) sendCIVRaw(frame []byte) error {
	if c.civStream == nil || c.closed.Load() {
		return net.ErrClosed
	}
	seq := uint16(c.civSeq.Add(1))
	return c.civStream.SendTracked(func(uSeq uint16, sentID, rcvdID uint32) []byte {
		return BuildCIVDataPacket(uSeq, sentID, rcvdID, seq, frame)
	})
}

func (c *Client) sendCIVAndWait(ctx context.Context, cmd byte, data ...byte) ([]byte, error) {
	resp, err := c.sendCIVAndWaitTimeout(ctx, 450*time.Millisecond, cmd, data...)
	if err == nil || ctx.Err() != nil || c.closed.Load() {
		return resp, err
	}
	// Retry once on timeout to recover from single-packet UDP drops over IC-705 Wi-Fi AP
	return c.sendCIVAndWaitTimeout(ctx, 550*time.Millisecond, cmd, data...)
}

func (c *Client) sendCIVAndWaitTimeout(ctx context.Context, timeout time.Duration, cmd byte, data ...byte) ([]byte, error) {
	c.civReqMu.Lock()
	defer c.civReqMu.Unlock()

	to := byte(c.civAddr.Load())
	frame := BuildCIVFrame(to, ControllerAddr, cmd, data...)

	w := &civWaiter{
		ch: make(chan []byte, 1),
		match: func(resp []byte) bool {
			if len(resp) < 6 {
				return false
			}
			rcmd := resp[4]
			if rcmd == CIVAck || rcmd == CIVNak {
				return true
			}
			if rcmd == cmd {
				if len(data) > 0 && len(resp) > 6 && (cmd == 0x14 || cmd == 0x15 || cmd == 0x1C || cmd == 0x25 || cmd == 0x26 || cmd == 0x1A) {
					return resp[5] == data[0]
				}
				return true
			}
			return false
		},
	}

	c.waitMu.Lock()
	c.waiters = append(c.waiters, w)
	c.waitMu.Unlock()

	if err := c.sendCIVRaw(frame); err != nil {
		c.removeWaiter(w)
		return nil, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case resp := <-w.ch:
		return resp, nil
	case <-timer.C:
		c.removeWaiter(w)
		return nil, fmt.Errorf("civ cmd 0x%02X timeout", cmd)
	case <-ctx.Done():
		c.removeWaiter(w)
		return nil, ctx.Err()
	}
}

func (c *Client) removeWaiter(target *civWaiter) {
	c.waitMu.Lock()
	defer c.waitMu.Unlock()
	for i, w := range c.waiters {
		if w == target {
			c.waiters = append(c.waiters[:i], c.waiters[i+1:]...)
			break
		}
	}
}

// SetVFO sets VFO A (ch=0) or VFO B (ch=1) frequency in Hz.
func (c *Client) SetVFO(ctx context.Context, ch int, hz uint64) error {
	bcd := EncodeFreqBCD(hz)
	if !c.useLegacy.Load() {
		vfoSel := byte(0x00)
		if ch != 0 {
			vfoSel = 0x01
		}
		args := append([]byte{vfoSel}, bcd[:]...)
		resp, err := c.sendCIVAndWait(ctx, 0x25, args...)
		if err == nil && len(resp) >= 6 && resp[4] != CIVNak {
			c.updateState(func(s *RadioState) {
				if ch == 0 {
					s.VFOA = hz
				} else {
					s.VFOB = hz
				}
			})
			return nil
		}
		if err == nil && len(resp) >= 6 && resp[4] == CIVNak {
			if !c.State().PTT {
				c.useLegacy.Store(true)
			}
		} else if err != nil {
			return err
		}
	}

	// Legacy fallback (0x05 sets currently selected VFO)
	if ch == 0 {
		resp, err := c.sendCIVAndWait(ctx, 0x05, bcd[:]...)
		if err != nil {
			return err
		}
		if len(resp) >= 6 && resp[4] == CIVNak {
			return errors.New("radio rejected frequency command")
		}
		c.updateState(func(s *RadioState) { s.VFOA = hz })
	} else {
		c.updateState(func(s *RadioState) { s.VFOB = hz })
	}
	return nil
}

// SetMode sets operating mode + DATA sub-mode from a TCI modulation string (e.g. "DIGU", "USB", "CW").
func (c *Client) SetMode(ctx context.Context, tciMode string) error {
	icomMode, dataMode, ok := TCIModeToICOM(tciMode)
	if !ok {
		return fmt.Errorf("unsupported modulation %q", tciMode)
	}
	dataByte := byte(0x00)
	if dataMode {
		dataByte = 0x01
	}

	if !c.useLegacy.Load() {
		// 0x26 <vfo=0x00> <mode> <data> <filter=0x01>
		resp, err := c.sendCIVAndWait(ctx, 0x26, 0x00, icomMode, dataByte, 0x01)
		if err == nil && len(resp) >= 6 && resp[4] != CIVNak {
			c.updateState(func(s *RadioState) {
				s.Mode = ICOMModeToTCI(icomMode, dataMode)
			})
			return nil
		}
		if err == nil && len(resp) >= 6 && resp[4] == CIVNak {
			if !c.State().PTT {
				c.useLegacy.Store(true)
			}
		} else if err != nil {
			return err
		}
	}

	// Legacy fallback: 0x06 <mode> <filter=0x01> then 0x1A 0x06 <data>
	resp, err := c.sendCIVAndWait(ctx, 0x06, icomMode, 0x01)
	if err != nil {
		return err
	}
	if len(resp) >= 6 && resp[4] == CIVNak {
		return errors.New("radio rejected mode command")
	}
	_, _ = c.sendCIVAndWait(ctx, 0x1A, 0x06, dataByte, 0x01)
	c.updateState(func(s *RadioState) {
		s.Mode = ICOMModeToTCI(icomMode, dataMode)
	})
	return nil
}

// SetSplit enables or disables split operation (0x0F).
func (c *Client) SetSplit(ctx context.Context, on bool) error {
	val := byte(0x00)
	if on {
		val = 0x01
	}
	resp, err := c.sendCIVAndWait(ctx, 0x0F, val)
	if err != nil {
		return err
	}
	if len(resp) >= 6 && resp[4] == CIVNak {
		return errors.New("radio rejected split command")
	}
	c.updateState(func(s *RadioState) { s.Split = on })
	return nil
}

// SetPTT keys or unkeys the transmitter (0x1C 0x00).
func (c *Client) SetPTT(ctx context.Context, on bool) error {
	val := byte(0x00)
	if on {
		val = 0x01
	}
	resp, err := c.sendCIVAndWait(ctx, 0x1C, 0x00, val)
	if err != nil {
		c.logf("CI-V SetPTT(%t) error: %v", on, err)
		return err
	}
	if len(resp) >= 6 && resp[4] == CIVNak {
		c.logf("CI-V SetPTT(%t) rejected (NAK)", on)
		return errors.New("radio rejected PTT command")
	}
	c.updateState(func(s *RadioState) {
		s.PTT = on
		if !on {
			s.TXPowerPct = 0
			s.TXPowerW = 0
			s.SWR = 1.0
		}
	})
	return nil
}

// SetDrive sets RF output power in percent 0..100 (0x14 0x0A).
func (c *Client) SetDrive(ctx context.Context, pct int) error {
	bcd := EncodeLevelBCD(PercentToCIVLevel(pct))
	resp, err := c.sendCIVAndWait(ctx, 0x14, 0x0A, bcd[0], bcd[1])
	if err != nil {
		return err
	}
	if len(resp) >= 6 && resp[4] == CIVNak {
		return errors.New("radio rejected RF power command")
	}
	c.updateState(func(s *RadioState) { s.Drive = pct })
	return nil
}

// SendTXAudio splits raw mono 16-bit LE PCM bytes into <=960-byte UDP chunks and sends them on port 50003.
func (c *Client) SendTXAudio(pcm16LE []byte) error {
	if c.audioStream == nil || c.closed.Load() {
		return net.ErrClosed
	}
	c.txAudioMu.Lock()
	defer c.txAudioMu.Unlock()

	// Keep each UDP packet <= 960 bytes (10 ms @ 48 kHz mono 16-bit) so it fits well inside Ethernet MTU
	const maxChunk = 960
	for off := 0; off < len(pcm16LE); off += maxChunk {
		end := off + maxChunk
		if end > len(pcm16LE) {
			end = len(pcm16LE)
		}
		chunk := pcm16LE[off:end]
		aSeq := uint16(c.audioSeq.Add(1))
		if err := c.audioStream.SendTracked(func(seq uint16, sentID, rcvdID uint32) []byte {
			return BuildAudioPacket(seq, sentID, rcvdID, aSeq, chunk)
		}); err != nil {
			return err
		}
	}
	return nil
}

// PollOnce queries VFO A, VFO B, Mode, Split, PTT, Drive, and S-Meter during RX,
// and queries ONLY Po (0x15 0x11) and SWR (0x15 0x12) during TX so TX audio/CAT stay unobstructed.
func (c *Client) PollOnce(ctx context.Context) {
	if c.closed.Load() {
		return
	}
	if !c.pollInFlight.CompareAndSwap(false, true) {
		return
	}
	defer c.pollInFlight.Store(false)

	if c.State().PTT {
		const txPollTimeout = 200 * time.Millisecond
		_, _ = c.sendCIVAndWaitTimeout(ctx, txPollTimeout, 0x15, 0x11) // Po meter
		_, _ = c.sendCIVAndWaitTimeout(ctx, txPollTimeout, 0x15, 0x12) // SWR meter
		return
	}

	const pollTimeout = 300 * time.Millisecond
	nowNs := time.Now().UnixNano()

	if !c.useLegacy.Load() {
		resp, err := c.sendCIVAndWaitTimeout(ctx, pollTimeout, 0x25, 0x00)
		if err == nil && len(resp) >= 6 && resp[4] == CIVNak && !c.State().PTT {
			c.useLegacy.Store(true)
		}
		if !c.useLegacy.Load() {
			if nowNs >= c.vfobBackoffUntil.Load() {
				bResp, bErr := c.sendCIVAndWaitTimeout(ctx, pollTimeout, 0x25, 0x01)
				if bErr != nil || (len(bResp) >= 6 && bResp[4] == CIVNak) {
					if c.vfobFailCount.Add(1) >= 3 {
						c.vfobBackoffUntil.Store(time.Now().Add(10 * time.Second).UnixNano())
						c.vfobFailCount.Store(0)
					}
				} else {
					c.vfobFailCount.Store(0)
				}
			}
			_, _ = c.sendCIVAndWaitTimeout(ctx, pollTimeout, 0x26, 0x00)
		}
	}
	if c.useLegacy.Load() {
		_, _ = c.sendCIVAndWaitTimeout(ctx, pollTimeout, 0x03)
		_, _ = c.sendCIVAndWaitTimeout(ctx, pollTimeout, 0x04)
		_, _ = c.sendCIVAndWaitTimeout(ctx, pollTimeout, 0x1A, 0x06)
	}
	if nowNs >= c.splitBackoffUntil.Load() {
		sResp, sErr := c.sendCIVAndWaitTimeout(ctx, pollTimeout, 0x0F)
		if sErr != nil || (len(sResp) >= 6 && sResp[4] == CIVNak) {
			if c.splitFailCount.Add(1) >= 3 {
				c.splitBackoffUntil.Store(time.Now().Add(10 * time.Second).UnixNano())
				c.splitFailCount.Store(0)
			}
		} else {
			c.splitFailCount.Store(0)
		}
	}
	_, _ = c.sendCIVAndWaitTimeout(ctx, pollTimeout, 0x1C, 0x00)
	_, _ = c.sendCIVAndWaitTimeout(ctx, pollTimeout, 0x14, 0x0A)
	_, _ = c.sendCIVAndWaitTimeout(ctx, pollTimeout, 0x15, 0x02)
}

func (c *Client) pollLoop(ctx context.Context) {
	defer c.wg.Done()
	ticker := time.NewTicker(c.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.PollOnce(ctx)
		}
	}
}

func (c *Client) tokenRenewLoop(ctx context.Context) {
	defer c.wg.Done()
	ticker := time.NewTicker(55 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			inner := uint16(c.innerSeq.Add(1))
			if err := c.ctrlStream.SendTracked(func(seq uint16, sentID, rcvdID uint32) []byte {
				return BuildTokenPacket(seq, sentID, rcvdID, TokenRenew, inner, c.tokRequest, c.token)
			}); err != nil {
				c.logf("Token renew error: %v", err)
			}
		}
	}
}

// Close safely releases PTT, closes the CI-V serial tunnel, removes the session token, and disconnects all UDP streams.
func (c *Client) Close() {
	if c.closed.Swap(true) {
		return
	}
	if c.civStream != nil && c.civStream.RemoteID() != 0 {
		// Best-effort emergency PTT OFF
		pttOff := BuildCIVFrame(byte(c.civAddr.Load()), ControllerAddr, 0x1C, 0x00, 0x00)
		_ = c.civStream.SendTracked(func(seq uint16, sentID, rcvdID uint32) []byte {
			return BuildCIVDataPacket(seq, sentID, rcvdID, uint16(c.civSeq.Add(1)), pttOff)
		})
		closeSeq := uint16(c.civSeq.Add(1))
		_ = c.civStream.SendTracked(func(seq uint16, sentID, rcvdID uint32) []byte {
			return BuildOpenClosePacket(seq, sentID, rcvdID, closeSeq, false)
		})
	}
	if c.ctrlStream != nil && c.ctrlStream.RemoteID() != 0 && c.token != [4]byte{} {
		inner := uint16(c.innerSeq.Add(1))
		_ = c.ctrlStream.SendTracked(func(seq uint16, sentID, rcvdID uint32) []byte {
			return BuildTokenPacket(seq, sentID, rcvdID, TokenRemove, inner, c.tokRequest, c.token)
		})
	}
	if c.cancel != nil {
		c.cancel()
	}
	if c.audioStream != nil {
		c.audioStream.Disconnect()
	}
	if c.civStream != nil {
		c.civStream.Disconnect()
	}
	if c.ctrlStream != nil {
		c.ctrlStream.Disconnect()
	}
	c.wg.Wait()
	c.updateState(func(s *RadioState) {
		s.Connected = false
		s.PTT = false
		s.TXPowerPct = 0
		s.TXPowerW = 0
		s.SWR = 1.0
	})
}
