package bridge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"icom-tci-bridge/internal/audio"
	"icom-tci-bridge/internal/config"
	"icom-tci-bridge/internal/icom"
	"icom-tci-bridge/internal/tci"
)

// RigStatus is the live JSON telemetry snapshot for a single rig bridge.
type RigStatus struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Model           string   `json:"model"`
	Enabled         bool     `json:"enabled"`
	Connected       bool     `json:"connected"`
	RadioName       string   `json:"radio_name"`
	IcomHost        string   `json:"icom_host"`
	IcomPort        int      `json:"icom_port"`
	CIVAddr         string   `json:"civ_addr"`
	TCIListen       string   `json:"tci_listen"`
	TCIClients      int      `json:"tci_clients"`
	VFOA            uint64   `json:"vfo_a"`
	VFOB            uint64   `json:"vfo_b"`
	Mode            string   `json:"mode"`
	Split           bool     `json:"split"`
	PTT             bool     `json:"ptt"`
	Drive           int      `json:"drive"`
	SMeterDBm       int      `json:"s_meter_dbm"`
	TXPowerW        float64  `json:"tx_power_w"`
	TXPowerPct      float64  `json:"tx_power_pct"`
	SWR             float64  `json:"swr"`
	PeakTXPowerW    float64  `json:"peak_tx_power_w"`
	PeakSWR         float64  `json:"peak_swr"`
	AudioSampleRate int      `json:"audio_sample_rate"`
	RXGain          float64  `json:"rx_gain"`
	TXGain          float64  `json:"tx_gain"`
	RXLevelDB       float64  `json:"rx_level_db"`
	TXLevelDB       float64  `json:"tx_level_db"`
	RXPackets       uint64   `json:"rx_packets"`
	TXPackets       uint64   `json:"tx_packets"`
	LastError       string   `json:"last_error"`
	DataModNote     string   `json:"data_mod_note"`
	Logs            []string `json:"logs"`
}

// RigBridge connects one ICOM transceiver to one TCI WebSocket server.
type RigBridge struct {
	cfg    config.RigConfig
	preset config.ModelPreset

	tciSrv *tci.Server
	txRing *audio.SampleRingBuffer

	clientMu sync.RWMutex
	client   *icom.Client

	pttActive     atomic.Bool
	txAudioActive atomic.Bool
	pttStartNs    atomic.Int64
	rxGainBit  atomic.Uint64
	txGainBit  atomic.Uint64
	rxLevelBit atomic.Uint64
	txLevelBit atomic.Uint64
	rxPackets  atomic.Uint64
	txPackets  atomic.Uint64

	errMu     sync.RWMutex
	lastError string
	radioName string
	civAddr   byte

	peakMu       sync.RWMutex
	lastPTT      bool
	peakTXPowerW float64
	peakSWR      float64

	logMu sync.Mutex
	logs  []string

	reconnectCh chan struct{}
	recvTimeout atomic.Int64

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewRigBridge creates a RigBridge for the given RigConfig.
func NewRigBridge(cfg config.RigConfig) *RigBridge {
	cfg.ApplyDefaults()
	preset := config.GetModelPreset(cfg.Model)
	addr, _ := config.ParseCIVAddress(cfg.CIVAddress, cfg.Model)

	rb := &RigBridge{
		cfg:         cfg,
		preset:      preset,
		txRing:      audio.NewSampleRingBuffer(cfg.AudioSampleRate * 2),
		radioName:   cfg.Model,
		civAddr:     addr,
		reconnectCh: make(chan struct{}, 1),
	}
	rb.rxGainBit.Store(math.Float64bits(cfg.RXGain))
	rb.txGainBit.Store(math.Float64bits(cfg.TXGain))
	rb.rxLevelBit.Store(math.Float64bits(-96.0))
	rb.txLevelBit.Store(math.Float64bits(-96.0))

	initVFO := uint64(14074000)
	if preset.VFOMinHz > initVFO {
		initVFO = 144174000 // 2m FT8 default for VHF/UHF/SHF rigs like IC-9700
	}

	rb.tciSrv = tci.NewServer(tci.ServerConfig{
		ListenAddr:     cfg.TCIListen,
		ICOMSampleRate: cfg.AudioSampleRate,
		InitialState: tci.TransceiverState{
			DeviceName: cfg.Name,
			VFOMinHz:   preset.VFOMinHz,
			VFOMaxHz:   preset.VFOMaxHz,
			VFOA:       initVFO,
			VFOB:       initVFO,
			Mode:       "DIGU",
			SMeterDBm:  -120,
		},
	}, rb)

	return rb
}

// Start launches the TCI server, ICOM connection supervisor, TX audio pacer, and PTT watchdog.
func (b *RigBridge) Start() error {
	if !b.cfg.Enabled {
		b.addLog("Rig disabled in configuration")
		return nil
	}
	if err := b.tciSrv.Start(); err != nil {
		b.setError(err.Error())
		b.addLog(fmt.Sprintf("TCI server start failed: %v", err))
		return err
	}
	b.addLog(fmt.Sprintf("TCI server listening on %s (model=%s, civ=0x%02X)", b.tciSrv.Addr(), b.cfg.Model, b.civAddr))

	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel

	b.wg.Add(3)
	go b.connectLoop(ctx)
	go b.txPacerLoop(ctx)
	go b.pttWatchdogLoop(ctx)
	return nil
}

// Stop shuts down the bridge cleanly, releasing PTT and closing TCI and ICOM connections.
func (b *RigBridge) Stop() {
	if b.cancel != nil {
		b.cancel()
	}
	b.clientMu.Lock()
	cl := b.client
	b.client = nil
	b.clientMu.Unlock()
	if cl != nil {
		cl.Close()
	}
	if b.tciSrv != nil {
		b.tciSrv.Close()
	}
	b.wg.Wait()
}

// TCIAddr returns the bound TCI WebSocket listen address (useful when configured with :0).
func (b *RigBridge) TCIAddr() string {
	if b.tciSrv != nil {
		return b.tciSrv.Addr()
	}
	return b.cfg.TCIListen
}

// ReleasePTT forces immediate transmitter release.
func (b *RigBridge) ReleasePTT() error {
	b.pttActive.Store(false)
	b.txAudioActive.Store(false)
	b.pttStartNs.Store(0)
	b.txRing.Clear()
	b.txLevelBit.Store(math.Float64bits(-96.0))

	cl := b.getClient()
	if cl == nil {
		return errors.New("radio not connected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := cl.SetPTT(ctx, false)
	b.addLog("Emergency PTT OFF triggered")
	return err
}

// Status returns a snapshot of the bridge's current telemetry.
func (b *RigBridge) Status() RigStatus {
	cl := b.getClient()
	var rs icom.RadioState
	if cl != nil {
		rs = cl.State()
	}

	b.errMu.RLock()
	lastErr := b.lastError
	rName := b.radioName
	cAddr := b.civAddr
	b.errMu.RUnlock()

	if rs.RadioName != "" {
		rName = rs.RadioName
	}
	if rs.CIVAddr != 0 {
		cAddr = rs.CIVAddr
	}

	b.logMu.Lock()
	logsCopy := make([]string, len(b.logs))
	copy(logsCopy, b.logs)
	b.logMu.Unlock()

	b.peakMu.RLock()
	peakW := b.peakTXPowerW
	peakSWR := b.peakSWR
	b.peakMu.RUnlock()

	curSWR := rs.SWR
	if curSWR < 1.0 {
		curSWR = 1.0
	}

	return RigStatus{
		ID:              b.cfg.ID,
		Name:            b.cfg.Name,
		Model:           b.cfg.Model,
		Enabled:         b.cfg.Enabled,
		Connected:       rs.Connected,
		RadioName:       rName,
		IcomHost:        b.cfg.IcomHost,
		IcomPort:        b.cfg.IcomPort,
		CIVAddr:         fmt.Sprintf("0x%02X", cAddr),
		TCIListen:       b.TCIAddr(),
		TCIClients:      b.tciSrv.ClientCount(),
		VFOA:            rs.VFOA,
		VFOB:            rs.VFOB,
		Mode:            rs.Mode,
		Split:           rs.Split,
		PTT:             rs.PTT,
		Drive:           rs.Drive,
		SMeterDBm:       rs.SMeterDBm,
		TXPowerW:        rs.TXPowerW,
		TXPowerPct:      rs.TXPowerPct,
		SWR:             curSWR,
		PeakTXPowerW:    peakW,
		PeakSWR:         peakSWR,
		AudioSampleRate: b.cfg.AudioSampleRate,
		RXGain:          math.Float64frombits(b.rxGainBit.Load()),
		TXGain:          math.Float64frombits(b.txGainBit.Load()),
		RXLevelDB:       math.Float64frombits(b.rxLevelBit.Load()),
		TXLevelDB:       math.Float64frombits(b.txLevelBit.Load()),
		RXPackets:       b.rxPackets.Load(),
		TXPackets:       b.txPackets.Load(),
		LastError:       lastErr,
		DataModNote:     b.preset.DataModNote,
		Logs:            logsCopy,
	}
}

func (b *RigBridge) getClient() *icom.Client {
	b.clientMu.RLock()
	defer b.clientMu.RUnlock()
	return b.client
}

func (b *RigBridge) setError(msg string) {
	b.errMu.Lock()
	b.lastError = msg
	b.errMu.Unlock()
}

func (b *RigBridge) addLog(msg string) {
	line := fmt.Sprintf("%s %s", time.Now().Format("15:04:05"), msg)
	b.logMu.Lock()
	b.logs = append(b.logs, line)
	if len(b.logs) > 120 {
		b.logs = b.logs[len(b.logs)-120:]
	}
	b.logMu.Unlock()
}

// SetRecvTimeout overrides the ICOM UDP dead-peer receive timeout (primarily for testing).
func (b *RigBridge) SetRecvTimeout(d time.Duration) {
	b.recvTimeout.Store(int64(d))
}

// Reconnect requests an immediate disconnect and reconnection attempt for this rig.
func (b *RigBridge) Reconnect() error {
	if !b.cfg.Enabled {
		return errors.New("rig is disabled")
	}
	select {
	case b.reconnectCh <- struct{}{}:
	default:
	}
	return nil
}

func (b *RigBridge) connectLoop(ctx context.Context) {
	defer b.wg.Done()
	backoff := time.Second

	for {
		if ctx.Err() != nil {
			return
		}
		// Drain any queued manual reconnect token before attempting Connect.
		select {
		case <-b.reconnectCh:
		default:
		}
		addr, autoCIV := config.ParseCIVAddress(b.cfg.CIVAddress, b.cfg.Model)
		errCh := make(chan error, 1)

		cl := icom.NewClient(icom.ClientConfig{
			Host:            b.cfg.IcomHost,
			ControlPort:     b.cfg.IcomPort,
			Username:        b.cfg.Username,
			Password:        b.cfg.Password,
			Model:           b.cfg.Model,
			CIVAddr:         addr,
			AutoCIVAddr:     autoCIV,
			AudioSampleRate: b.cfg.AudioSampleRate,
			TXBufferMs:      b.cfg.TXBufferMs,
			PollInterval:    time.Duration(b.cfg.PollIntervalMs) * time.Millisecond,
			RecvTimeout:     time.Duration(b.recvTimeout.Load()),
			ClientName:      "icom-tci",
		})

		cl.SetCallbacks(
			func(rs icom.RadioState) {
				b.errMu.Lock()
				if rs.RadioName != "" {
					b.radioName = rs.RadioName
				}
				if rs.CIVAddr != 0 {
					b.civAddr = rs.CIVAddr
				}
				b.errMu.Unlock()

				b.peakMu.Lock()
				if rs.PTT {
					if !b.lastPTT {
						b.peakTXPowerW = 0
						b.peakSWR = 0
					}
					if rs.TXPowerW > b.peakTXPowerW {
						b.peakTXPowerW = rs.TXPowerW
					}
					if rs.SWR >= 1.0 && rs.SWR > b.peakSWR {
						b.peakSWR = rs.SWR
					}
				}
				b.lastPTT = rs.PTT
				b.peakMu.Unlock()

				b.tciSrv.UpdateState(tci.TransceiverState{
					DeviceName: b.cfg.Name,
					VFOMinHz:   b.preset.VFOMinHz,
					VFOMaxHz:   b.preset.VFOMaxHz,
					VFOA:       rs.VFOA,
					VFOB:       rs.VFOB,
					Mode:       rs.Mode,
					Split:      rs.Split,
					PTT:        rs.PTT,
					Drive:      rs.Drive,
					SMeterDBm:  rs.SMeterDBm,
					TXPowerW:   rs.TXPowerW,
					SWR:        rs.SWR,
				})
			},
			func(pcm16LE []byte) {
				samples := audio.Int16LEToFloat32(pcm16LE)
				if len(samples) == 0 {
					return
				}
				gain := float32(math.Float64frombits(b.rxGainBit.Load()))
				if gain != 1.0 {
					for i := range samples {
						samples[i] = audio.ClampSample(samples[i] * gain)
					}
				}
				b.rxLevelBit.Store(math.Float64bits(audio.RMSdBFS(samples)))
				b.rxPackets.Add(1)
				b.tciSrv.PushRXAudio(samples, b.cfg.AudioSampleRate)
			},
			func(msg string) {
				b.addLog(msg)
			},
			func(err error) {
				select {
				case errCh <- err:
				default:
				}
			},
		)

		b.addLog(fmt.Sprintf("Connecting to %s (%s:%d)...", b.cfg.Name, b.cfg.IcomHost, b.cfg.IcomPort))
		if err := cl.Connect(ctx); err != nil {
			b.setError(err.Error())
			b.addLog(fmt.Sprintf("Connect failed: %v (retry in %s)", err, backoff))
			cl.Close()
			select {
			case <-ctx.Done():
				return
			case <-b.reconnectCh:
				backoff = time.Second
				b.addLog("Manual reconnect requested")
				continue
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > 5*time.Second {
				backoff = 5 * time.Second
			}
			continue
		}

		backoff = time.Second
		b.setError("")
		b.clientMu.Lock()
		b.client = cl
		b.clientMu.Unlock()

		// Wait until shutdown, manual reconnect, or fatal stream error
		select {
		case <-ctx.Done():
			b.clientMu.Lock()
			b.client = nil
			b.clientMu.Unlock()
			cl.Close()
			return
		case <-b.reconnectCh:
			b.addLog("Manual reconnect requested")
			b.pttActive.Store(false)
			b.txAudioActive.Store(false)
			b.txRing.Clear()
			b.rxLevelBit.Store(math.Float64bits(-96.0))
			b.txLevelBit.Store(math.Float64bits(-96.0))
			b.clientMu.Lock()
			b.client = nil
			b.clientMu.Unlock()
			cl.Close()
			backoff = time.Second
			continue
		case err := <-errCh:
			b.setError(err.Error())
			b.addLog(fmt.Sprintf("Connection lost: %v (auto-reconnecting...)", err))
			b.pttActive.Store(false)
			b.txAudioActive.Store(false)
			b.txRing.Clear()
			b.rxLevelBit.Store(math.Float64bits(-96.0))
			b.txLevelBit.Store(math.Float64bits(-96.0))
			b.clientMu.Lock()
			b.client = nil
			b.clientMu.Unlock()
			cl.Close()
			select {
			case <-ctx.Done():
				return
			case <-b.reconnectCh:
				b.addLog("Manual reconnect requested")
			case <-time.After(1 * time.Second):
			}
		}
	}
}

func (b *RigBridge) txPacerLoop(ctx context.Context) {
	defer b.wg.Done()
	// 20 ms pacing interval matching ICOM RS-BA1 audio cadence -> sampleRate / 50 samples per tick
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	chunkSamples := b.cfg.AudioSampleRate / 50
	if chunkSamples < 160 {
		chunkSamples = 160
	}
	buf := make([]float32, chunkSamples)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !b.pttActive.Load() || !b.txAudioActive.Load() {
				continue
			}
			cl := b.getClient()
			if cl == nil {
				continue
			}
			readCount := b.txRing.ReadExactOrZero(buf)
			if readCount > 0 {
				b.txLevelBit.Store(math.Float64bits(audio.RMSdBFS(buf)))
			} else {
				b.txLevelBit.Store(math.Float64bits(-96.0))
			}
			txGain := float32(math.Float64frombits(b.txGainBit.Load()))
			pcm := audio.Float32ToInt16LE(buf, txGain)
			if err := cl.SendTXAudio(pcm); err == nil {
				b.txPackets.Add(1)
			}
		}
	}
}

func (b *RigBridge) pttWatchdogLoop(ctx context.Context) {
	defer b.wg.Done()
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	maxDur := time.Duration(b.cfg.MaxTXSeconds) * time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !b.pttActive.Load() {
				continue
			}
			startNs := b.pttStartNs.Load()
			if startNs > 0 && time.Since(time.Unix(0, startNs)) > maxDur {
				b.addLog(fmt.Sprintf("SAFETY: PTT exceeded %ds, releasing transmitter", b.cfg.MaxTXSeconds))
				_ = b.ReleasePTT()
			}
		}
	}
}

// SetVFO tunes VFO A (ch=0) or VFO B (ch=1) and notifies TCI clients.
func (b *RigBridge) SetVFO(ch int, hz uint64) error {
	if err := b.OnSetVFO(ch, hz); err != nil {
		return err
	}
	b.syncTCIState()
	return nil
}

// SetMode changes operating mode and notifies TCI clients.
func (b *RigBridge) SetMode(mod string) error {
	if err := b.OnSetMode(mod); err != nil {
		return err
	}
	b.syncTCIState()
	return nil
}

// SetSplit toggles Split mode and notifies TCI clients.
func (b *RigBridge) SetSplit(on bool) error {
	if err := b.OnSetSplit(on); err != nil {
		return err
	}
	b.syncTCIState()
	return nil
}

// SetDrive sets RF power percent (0..100) and notifies TCI clients.
func (b *RigBridge) SetDrive(pct int) error {
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	if err := b.OnSetDrive(pct); err != nil {
		return err
	}
	b.syncTCIState()
	return nil
}

// SetGains updates RX and TX audio gains live without restarting the connection.
func (b *RigBridge) SetGains(rxGain, txGain float64) {
	if rxGain < 0.05 {
		rxGain = 0.05
	} else if rxGain > 5.0 {
		rxGain = 5.0
	}
	if txGain < 0.05 {
		txGain = 0.05
	} else if txGain > 5.0 {
		txGain = 5.0
	}
	b.rxGainBit.Store(math.Float64bits(rxGain))
	b.txGainBit.Store(math.Float64bits(txGain))
	b.cfg.RXGain = rxGain
	b.cfg.TXGain = txGain
}

func (b *RigBridge) syncTCIState() {
	cl := b.getClient()
	if cl == nil || b.tciSrv == nil {
		return
	}
	rs := cl.State()
	b.tciSrv.UpdateState(tci.TransceiverState{
		DeviceName: b.cfg.Name,
		VFOMinHz:   b.preset.VFOMinHz,
		VFOMaxHz:   b.preset.VFOMaxHz,
		VFOA:       rs.VFOA,
		VFOB:       rs.VFOB,
		Mode:       rs.Mode,
		Split:      rs.Split,
		PTT:        rs.PTT,
		Drive:      rs.Drive,
		SMeterDBm:  rs.SMeterDBm,
		TXPowerW:   rs.TXPowerW,
		SWR:        rs.SWR,
	})
}

// --- tci.Handler implementation ---

func (b *RigBridge) OnSetVFO(ch int, hz uint64) error {
	cl := b.getClient()
	if cl == nil {
		return errors.New("radio not connected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return cl.SetVFO(ctx, ch, hz)
}

func (b *RigBridge) OnSetMode(mod string) error {
	cl := b.getClient()
	if cl == nil {
		return errors.New("radio not connected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return cl.SetMode(ctx, mod)
}

func (b *RigBridge) OnSetSplit(on bool) error {
	cl := b.getClient()
	if cl == nil {
		return errors.New("radio not connected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return cl.SetSplit(ctx, on)
}

func (b *RigBridge) OnSetPTT(on bool) error {
	cl := b.getClient()
	if cl == nil {
		b.pttActive.Store(false)
		return errors.New("radio not connected")
	}
	if on {
		b.txRing.Clear()
		b.txAudioActive.Store(false)
		b.pttStartNs.Store(time.Now().UnixNano())
		b.pttActive.Store(true)
	} else {
		b.pttActive.Store(false)
		b.txAudioActive.Store(false)
		b.pttStartNs.Store(0)
		b.txRing.Clear()
		b.txLevelBit.Store(math.Float64bits(-96.0))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := cl.SetPTT(ctx, on)
	if err != nil && on {
		b.pttActive.Store(false)
		b.txAudioActive.Store(false)
	}
	return err
}

func (b *RigBridge) OnSetDrive(pct int) error {
	cl := b.getClient()
	if cl == nil {
		return errors.New("radio not connected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return cl.SetDrive(ctx, pct)
}

func (b *RigBridge) OnTXAudio(mono []float32) {
	if !b.pttActive.Load() || len(mono) == 0 {
		return
	}
	b.txRing.Write(mono)
	b.txAudioActive.Store(true)
}

func (b *RigBridge) OnTXClientDisconnect() {
	if b.pttActive.Load() {
		b.addLog("Transmitting TCI client disconnected, releasing PTT")
		_ = b.ReleasePTT()
	}
}

func (b *RigBridge) OnLog(msg string) {
	b.addLog(msg)
}
