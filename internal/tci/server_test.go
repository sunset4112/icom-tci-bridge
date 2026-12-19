package tci

import (
	"errors"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"icom-tci-bridge/internal/audio"
	"icom-tci-bridge/internal/ws"
)

type mockHandler struct {
	mu          sync.Mutex
	vfoA        uint64
	vfoB        uint64
	mode        string
	split       bool
	ptt         bool
	drive       int
	txSamples   int
	txDisconned bool
	setVFOErr   error
	setModeErr  error
	logs        []string
}

func (m *mockHandler) OnSetVFO(ch int, hz uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.setVFOErr != nil {
		return m.setVFOErr
	}
	if ch == 0 {
		m.vfoA = hz
	} else {
		m.vfoB = hz
	}
	return nil
}

func (m *mockHandler) OnSetMode(mod string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.setModeErr != nil {
		return m.setModeErr
	}
	m.mode = mod
	return nil
}

func (m *mockHandler) OnSetSplit(on bool) error {
	m.mu.Lock()
	m.split = on
	m.mu.Unlock()
	return nil
}

func (m *mockHandler) OnSetPTT(on bool) error {
	m.mu.Lock()
	m.ptt = on
	m.mu.Unlock()
	return nil
}

func (m *mockHandler) OnSetDrive(pct int) error {
	m.mu.Lock()
	m.drive = pct
	m.mu.Unlock()
	return nil
}

func (m *mockHandler) OnTXAudio(mono []float32) {
	m.mu.Lock()
	m.txSamples += len(mono)
	m.mu.Unlock()
}

func (m *mockHandler) OnTXClientDisconnect() {
	m.mu.Lock()
	m.txDisconned = true
	m.ptt = false
	m.mu.Unlock()
}

func (m *mockHandler) OnLog(msg string) {
	m.mu.Lock()
	m.logs = append(m.logs, msg)
	m.mu.Unlock()
}

func TestTCIServerCommandsAndAudio(t *testing.T) {
	h := &mockHandler{}
	srv := NewServer(ServerConfig{
		ListenAddr:     "127.0.0.1:0",
		ICOMSampleRate: 48000,
		InitialState: TransceiverState{
			DeviceName: "IC-7300MK2",
			VFOA:       14074000,
			VFOB:       14074000,
			Mode:       "DIGU",
		},
	}, h)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	cl, err := ws.Dial(srv.Addr(), "/")
	if err != nil {
		t.Fatalf("ws.Dial failed: %v", err)
	}

	// Drain initial snapshot until "ready;"
	sawReady := false
	for i := 0; i < 64; i++ {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read snapshot failed: %v", err)
		}
		if op == ws.OpText && strings.Contains(string(msg), "ready;") {
			sawReady = true
			break
		}
	}
	if !sawReady {
		t.Fatal("did not receive ready; in initial snapshot")
	}

	// Send VFO, Mode, Split, Audio Start
	_ = cl.WriteText([]byte("vfo:0,0,7074000;modulation:0,DIGU;split_enable:0,true;audio_start:0;"))
	time.Sleep(50 * time.Millisecond)

	h.mu.Lock()
	if h.vfoA != 7074000 || h.mode != "DIGU" || !h.split {
		t.Fatalf("unexpected handler state: %+v", h)
	}
	h.mu.Unlock()

	// Push 40 ms of 1 kHz RX sine wave at 48 kHz (1920 samples -> 1 stereo packet of 1024 frames)
	rxSine := make([]float32, 1920)
	for i := range rxSine {
		rxSine[i] = float32(0.5 * math.Sin(2*math.Pi*1000*float64(i)/48000.0))
	}
	srv.PushRXAudio(rxSine, 48000)

	// Wait for binary RX_AUDIO_STREAM packet
	gotRX := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read rx audio failed: %v", err)
		}
		if op == ws.OpBinary {
			hdr, herr := ParseStreamHeader(msg)
			if herr == nil && hdr.Type == StreamRXAudio {
				if hdr.Length != 2048 || hdr.Channels != 2 || len(msg) != StreamHeaderSize+2048*4 {
					t.Fatalf("unexpected RX_AUDIO_STREAM frame: hdr=%+v len=%d", hdr, len(msg))
				}
				gotRX = true
				break
			}
		}
	}
	if !gotRX {
		t.Fatal("did not receive RX_AUDIO_STREAM binary packet")
	}

	// Trigger TX via trx:0,true,tci; and verify TX_CHRONO arrives, then respond with TX_AUDIO_STREAM
	_ = cl.WriteText([]byte("trx:0,true,tci;"))
	gotChrono := false
	for time.Now().Before(deadline) {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read tx_chrono failed: %v", err)
		}
		if op == ws.OpBinary {
			hdr, herr := ParseStreamHeader(msg)
			if herr == nil && hdr.Type == StreamTXChrono {
				gotChrono = true
				// Respond with TX_AUDIO_STREAM matching hdr.Length
				frames := int(hdr.Length / hdr.Channels)
				mono := make([]float32, frames)
				for i := range mono {
					mono[i] = 0.25
				}
				payload := audio.EncodeTCIPCM(mono, hdr.Format, hdr.Channels, 1.0)
				txHdr := StreamHeader{
					Receiver:   0,
					SampleRate: hdr.SampleRate,
					Format:     hdr.Format,
					Length:     hdr.Length,
					Type:       StreamTXAudio,
					Channels:   hdr.Channels,
					Count:      1,
				}
				pkt := append(txHdr.Marshal(), payload...)
				_ = cl.WriteBinary(pkt)
				break
			}
		}
	}
	if !gotChrono {
		t.Fatal("did not receive TX_CHRONO packet")
	}

	time.Sleep(50 * time.Millisecond)
	h.mu.Lock()
	txSamp := h.txSamples
	h.mu.Unlock()
	if txSamp < 512 {
		t.Fatalf("expected TX samples received, got %d", txSamp)
	}

	// Close client while TX is active -> verify OnTXClientDisconnect releases PTT
	_ = cl.Close()
	time.Sleep(100 * time.Millisecond)
	h.mu.Lock()
	disconned := h.txDisconned
	ptt := h.ptt
	h.mu.Unlock()
	if !disconned || ptt {
		t.Fatalf("expected OnTXClientDisconnect and PTT=false, got disconned=%v ptt=%v", disconned, ptt)
	}
}

func TestTCITestPTTWithoutAudioAndSingleFrameBroadcast(t *testing.T) {
	h := &mockHandler{}
	srv := NewServer(ServerConfig{
		ListenAddr:     "127.0.0.1:0",
		ICOMSampleRate: 16000,
		InitialState: TransceiverState{
			DeviceName: "IC-705",
			VFOA:       14074000,
			VFOB:       14074000,
			Mode:       "DIGU",
		},
	}, h)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	cl, err := ws.Dial(srv.Addr(), "/")
	if err != nil {
		t.Fatalf("ws.Dial failed: %v", err)
	}
	defer cl.Close()

	for i := 0; i < 64; i++ {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read snapshot failed: %v", err)
		}
		if op == ws.OpText && strings.Contains(string(msg), "ready;") {
			break
		}
	}

	// Send Test PTT without audio_start and without ",tci"
	if err := cl.WriteText([]byte("trx:0,true;")); err != nil {
		t.Fatalf("write trx true: %v", err)
	}

	gotTrxTrue := false
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		if op == ws.OpBinary {
			t.Fatalf("unexpected binary TX_CHRONO frame during Test PTT without audio_start")
		}
		if op == ws.OpText {
			if strings.Count(string(msg), ";") != 1 {
				t.Fatalf("expected single command per text frame, got %q", string(msg))
			}
			if string(msg) == "trx:0,true;" {
				gotTrxTrue = true
				break
			}
		}
	}
	if !gotTrxTrue {
		t.Fatal("did not receive trx:0,true;")
	}

	// Also verify UpdateState emits one command per text frame
	srv.UpdateState(TransceiverState{
		DeviceName: "IC-705",
		VFOA:       7074000,
		VFOB:       7074000,
		Mode:       "DIGU",
		PTT:        true,
		SMeterDBm:  -73,
	})
	for i := 0; i < 4; i++ {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read update failed: %v", err)
		}
		if op != ws.OpText || strings.Count(string(msg), ";") != 1 {
			t.Fatalf("expected single command text frame, got op=%d msg=%q", op, string(msg))
		}
	}

	// Release Test PTT and verify connection remains healthy
	if err := cl.WriteText([]byte("trx:0,false;")); err != nil {
		t.Fatalf("write trx false: %v", err)
	}
	for i := 0; i < 4; i++ {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read trx false failed: %v", err)
		}
		if op == ws.OpText && string(msg) == "trx:0,false;" {
			return
		}
	}
	t.Fatal("did not receive trx:0,false;")
}

func readSnapshotLines(t *testing.T, cl *ws.Conn) []string {
	t.Helper()
	var lines []string
	for i := 0; i < 64; i++ {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read snapshot failed: %v", err)
		}
		if op == ws.OpText {
			line := string(msg)
			lines = append(lines, line)
			if line == "ready;" {
				return lines
			}
		}
	}
	t.Fatalf("did not receive ready; in snapshot: %v", lines)
	return lines
}

func hasLine(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

func waitForLine(t *testing.T, cl *ws.Conn, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var seen []string
	for time.Now().Before(deadline) {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for %q failed: %v (seen=%v)", want, err, seen)
		}
		if op == ws.OpText {
			line := string(msg)
			seen = append(seen, line)
			if line == want {
				return
			}
		}
	}
	t.Fatalf("did not receive %q (seen=%v)", want, seen)
}

func TestTCIUpdateStatePreservesValidFreqAndMode(t *testing.T) {
	h := &mockHandler{}
	srv := NewServer(ServerConfig{
		ListenAddr:     "127.0.0.1:0",
		ICOMSampleRate: 16000,
		InitialState: TransceiverState{
			DeviceName: "IC-705;Test:1,2",
			VFOA:       14074000,
			VFOB:       14074000,
			Mode:       "DIGU",
		},
	}, h)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	// Push zero/empty fields (mimicking initial partial radio state)
	srv.UpdateState(TransceiverState{
		DeviceName: "IC-705;Test:1,2",
		VFOA:       0,
		VFOB:       0,
		Mode:       "",
		SMeterDBm:  -100,
	})

	cl, err := ws.Dial(srv.Addr(), "/")
	if err != nil {
		t.Fatalf("ws.Dial failed: %v", err)
	}
	defer cl.Close()

	lines := readSnapshotLines(t, cl)
	for _, want := range []string{
		"protocol:ExpertSDR3,1.9;",
		"device:IC-705 Test 1 2;",
		"vfo:0,0,14074000;",
		"vfo:0,1,14074000;",
		"if:0,0,0;",
		"if:0,1,0;",
		"modulation:0,DIGU;",
		"rx_channel_enable:0,1,true;",
		"rx_smeter:0,0,-100;",
		"tx_power:0.0;",
		"tx_swr:1.0;",
		"start;",
		"ready;",
	} {
		if !hasLine(lines, want) {
			t.Errorf("snapshot missing %q (got=%v)", want, lines)
		}
	}
	for _, l := range lines {
		if strings.Contains(l, "vfo:0,0,0;") || strings.Contains(l, "vfo:0,1,0;") {
			t.Errorf("snapshot contained zero VFO frequency: %q", l)
		}
	}
}

func TestTCIDualStackLoopbackAndWSJTXHandshake(t *testing.T) {
	h := &mockHandler{}
	srv := NewServer(ServerConfig{
		ListenAddr:     "127.0.0.1:0",
		ICOMSampleRate: 16000,
		InitialState: TransceiverState{
			DeviceName: "IC-705",
			VFOA:       14074000,
			VFOB:       14074000,
			Mode:       "DIGU",
		},
	}, h)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	// Connect over IPv4
	cl4, err := ws.Dial(srv.Addr(), "/")
	if err != nil {
		t.Fatalf("IPv4 ws.Dial failed: %v", err)
	}
	defer cl4.Close()
	_ = readSnapshotLines(t, cl4)

	// Best-effort verify IPv6 loopback companion listener works when [::1] is available
	_, port, err := net.SplitHostPort(srv.Addr())
	if err == nil {
		v6Addr := net.JoinHostPort("::1", port)
		if probe, probeErr := net.DialTimeout("tcp6", v6Addr, 200*time.Millisecond); probeErr == nil {
			_ = probe.Close()
			cl6, err6 := ws.Dial(v6Addr, "/")
			if err6 != nil {
				t.Fatalf("IPv6 ws.Dial(%s) failed: %v", v6Addr, err6)
			}
			_ = readSnapshotLines(t, cl6)
			_ = cl6.Close()
		}
	}

	// Simulate full WSJT-X Improved / JTDX Test CAT sequence
	steps := []struct {
		send string
		want string
	}{
		{"start;", "start;"},
		{"audio_samplerate:48000;", "audio_samplerate:48000;"},
		{"tx_stream_audio_buffering:50;", "tx_stream_audio_buffering:50;"},
		{"rx_enable:0,true;", "rx_enable:0,true;"},
		{"tx_enable:0;", "tx_enable:0,true;"},
		{"if:0,0;", "if:0,0,0;"},
		{"vfo:0,0,7074000;", "vfo:0,0,7074000;"},
		{"vfo:0,1,7074000;", "vfo:0,1,7074000;"},
		{"modulation:0,DIGU;", "modulation:0,DIGU;"},
		{"split_enable:0,false;", "split_enable:0,false;"},
		{"tune:0;", "tune:0,false;"},
		{"trx:0,false;", "trx:0,false;"},
	}
	for _, st := range steps {
		if err := cl4.WriteText([]byte(st.send)); err != nil {
			t.Fatalf("send %q failed: %v", st.send, err)
		}
		waitForLine(t, cl4, st.want)
	}

	// Verify handler errors echo back current state instead of hanging the client
	h.mu.Lock()
	h.setVFOErr = errors.New("rig busy")
	h.setModeErr = errors.New("rig busy")
	h.mu.Unlock()

	if err := cl4.WriteText([]byte("vfo:0,0,21074000;")); err != nil {
		t.Fatalf("send vfo while busy: %v", err)
	}
	waitForLine(t, cl4, "vfo:0,0,7074000;")

	if err := cl4.WriteText([]byte("modulation:0,USB;")); err != nil {
		t.Fatalf("send modulation while busy: %v", err)
	}
	waitForLine(t, cl4, "modulation:0,DIGU;")
}

func TestTCIJTDXAndWSJTXQuirks(t *testing.T) {
	h := &mockHandler{}
	srv := NewServer(ServerConfig{
		ListenAddr:     "127.0.0.1:0",
		ICOMSampleRate: 48000,
		InitialState: TransceiverState{
			DeviceName: "IC-705",
			VFOA:       14074000,
			VFOB:       14074000,
			Mode:       "DIGU",
			Split:      true,
			SMeterDBm:  -95,
		},
	}, h)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	cl, err := ws.Dial(srv.Addr(), "/")
	if err != nil {
		t.Fatalf("ws.Dial failed: %v", err)
	}
	defer cl.Close()

	lines := readSnapshotLines(t, cl)
	if !hasLine(lines, "protocol:ExpertSDR3,1.9;") {
		t.Fatalf("expected protocol:ExpertSDR3,1.9; in snapshot, got %v", lines)
	}

	// Query protocol explicitly
	_ = cl.WriteText([]byte("protocol;"))
	waitForLine(t, cl, "protocol:ExpertSDR3,1.9;")

	// Lowercase mode from JTDX/WSJT-X Improved ESDR3 mode
	_ = cl.WriteText([]byte("modulation:0,digu;"))
	waitForLine(t, cl, "modulation:0,DIGU;")

	// 1-arg split_enable:false; from WSJT-X Improved
	_ = cl.WriteText([]byte("split_enable:false;"))
	waitForLine(t, cl, "split_enable:0,false;")
	h.mu.Lock()
	if h.split {
		t.Fatalf("expected handler split=false after 1-arg split_enable:false;")
	}
	h.mu.Unlock()

	// >1 MHz VFO A band jump must emit BOTH vfo:0,0,... and vfo:0,1,...
	_ = cl.WriteText([]byte("vfo:0,0,3573000;"))
	waitForLine(t, cl, "vfo:0,0,3573000;")
	waitForLine(t, cl, "vfo:0,1,14074000;")

	// rx_sensors_enable:true,500; replies immediately and subscribes to future S-meter updates
	_ = cl.WriteText([]byte("rx_sensors_enable:true,500;"))
	waitForLine(t, cl, "rx_sensors:0,-95.0;")

	srv.UpdateState(TransceiverState{
		DeviceName: "IC-705",
		VFOA:       3573000,
		VFOB:       14074000,
		Mode:       "DIGU",
		SMeterDBm:  -73,
	})
	waitForLine(t, cl, "rx_sensors:0,-73.0;")

	// Binary TX audio frame matching JTDX's 2x-sized allocation (hdr.Length=1024 floats = 4096 bytes,
	// payload buffer = 8192 bytes where second half is 0xFF garbage, hdr.Channels=0).
	mono := make([]float32, 512)
	for i := range mono {
		mono[i] = 0.25
	}
	validPCM := audio.EncodeTCIPCM(mono, SampleFloat32, 2, 1.0) // 1024 floats = 4096 bytes
	garbage := make([]byte, len(validPCM))
	for i := range garbage {
		garbage[i] = 0xFF
	}
	hdr := StreamHeader{
		Receiver:   0,
		SampleRate: 48000,
		Format:     SampleFloat32,
		Length:     1024,
		Type:       StreamTXAudio,
		Channels:   0, // force fallback to cl.channels (2)
		Count:      1,
	}
	frame := append(hdr.Marshal(), validPCM...)
	frame = append(frame, garbage...)
	if err := cl.WriteBinary(frame); err != nil {
		t.Fatalf("write binary tx frame: %v", err)
	}
	time.Sleep(80 * time.Millisecond)

	h.mu.Lock()
	gotSamples := h.txSamples
	h.mu.Unlock()
	if gotSamples != 512 {
		t.Fatalf("expected exactly 512 decoded mono samples (trimmed from 2x JTDX buffer), got %d", gotSamples)
	}
}
