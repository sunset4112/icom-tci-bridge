package tci

import (
	"math"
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
}

func (m *mockHandler) OnSetVFO(ch int, hz uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ch == 0 {
		m.vfoA = hz
	} else {
		m.vfoB = hz
	}
	return nil
}

func (m *mockHandler) OnSetMode(mod string) error {
	m.mu.Lock()
	m.mode = mod
	m.mu.Unlock()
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

func (m *mockHandler) OnLog(string) {}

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
