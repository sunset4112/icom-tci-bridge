package bridge

import (
	"encoding/binary"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"icom-tci-bridge/internal/audio"
	"icom-tci-bridge/internal/config"
	"icom-tci-bridge/internal/icom"
	"icom-tci-bridge/internal/tci"
	"icom-tci-bridge/internal/ws"
)

// mockIcomRadio simulates an ICOM LAN transceiver (Control + CI-V + Audio UDP sockets).
type mockIcomRadio struct {
	name      string
	civAddr   byte
	user      string
	pass      string
	ctrlConn  *net.UDPConn
	civConn   *net.UDPConn
	audioConn *net.UDPConn
	ctrlPort  int
	civPort   int
	audioPort int

	ctrlRemote  *net.UDPAddr
	civRemote   *net.UDPAddr
	audioRemote *net.UDPAddr

	mu             sync.Mutex
	vfoA           uint64
	vfoB           uint64
	mode           byte
	dataMode       bool
	split          bool
	ptt            bool
	dropFirstPTTOn bool
	droppedPTTOnce bool
	drive          int
	rxAudioTx      int
	txAudioRx      int

	stopCh chan struct{}
	wg     sync.WaitGroup
}

func startMockIcomRadio(t *testing.T, name string, civAddr byte, user, pass string, initFreq uint64) *mockIcomRadio {
	t.Helper()
	return startMockIcomRadioOnPort(t, 0, name, civAddr, user, pass, initFreq)
}

func startMockIcomRadioOnPort(t *testing.T, ctrlPort int, name string, civAddr byte, user, pass string, initFreq uint64) *mockIcomRadio {
	t.Helper()
	ctrlConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: ctrlPort})
	if err != nil {
		t.Fatalf("ctrl listen: %v", err)
	}
	civConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		_ = ctrlConn.Close()
		t.Fatalf("civ listen: %v", err)
	}
	audioConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		_ = ctrlConn.Close()
		_ = civConn.Close()
		t.Fatalf("audio listen: %v", err)
	}

	r := &mockIcomRadio{
		name:      name,
		civAddr:   civAddr,
		user:      user,
		pass:      pass,
		ctrlConn:  ctrlConn,
		civConn:   civConn,
		audioConn: audioConn,
		ctrlPort:  ctrlConn.LocalAddr().(*net.UDPAddr).Port,
		civPort:   civConn.LocalAddr().(*net.UDPAddr).Port,
		audioPort: audioConn.LocalAddr().(*net.UDPAddr).Port,
		vfoA:      initFreq,
		vfoB:      initFreq,
		mode:      icom.ModeUSB,
		dataMode:  false,
		drive:     50,
		stopCh:    make(chan struct{}),
	}

	r.wg.Add(3)
	go r.serveCtrl()
	go r.serveCIV()
	go r.serveAudio()
	return r
}

func (r *mockIcomRadio) close() {
	close(r.stopCh)
	_ = r.ctrlConn.Close()
	_ = r.civConn.Close()
	_ = r.audioConn.Close()
	r.wg.Wait()
}

func (r *mockIcomRadio) serveCtrl() {
	defer r.wg.Done()
	buf := make([]byte, 2048)
	const radioID uint32 = 0xAABBCC01
	var seq uint16

	for {
		n, addr, err := r.ctrlConn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n < icom.HeaderSize {
			continue
		}
		h, _ := icom.ParseHeader(buf[:n])
		r.ctrlRemote = addr

		switch h.Type {
		case icom.PktAYT:
			_, _ = r.ctrlConn.WriteToUDP(icom.BuildControlPacket(icom.PktIAH, 0, radioID, h.SentID), addr)
		case icom.PktAYR:
			_, _ = r.ctrlConn.WriteToUDP(icom.BuildControlPacket(icom.PktAYR, 0, radioID, h.SentID), addr)
		case icom.PktPing:
			reply, tms, _ := icom.ParsePingPacket(buf[:n])
			if !reply {
				_, _ = r.ctrlConn.WriteToUDP(icom.BuildPingPacket(h.Seq, radioID, h.SentID, true, tms), addr)
			}
		case icom.PktData:
			switch n {
			case icom.LenLogin:
				// Verify obfuscated username & password match
				expUser := icom.EncodePasscode(r.user)
				expPass := icom.EncodePasscode(r.pass)
				var errCode uint32
				if string(buf[64:80]) != string(expUser[:]) || string(buf[80:96]) != string(expPass[:]) {
					errCode = 0xFEFFFFFF
				}
				seq++
				resp := make([]byte, icom.LenLoginReply)
				icom.WriteHeader(resp, icom.Header{Length: icom.LenLoginReply, Type: icom.PktData, Seq: seq, SentID: radioID, RcvdID: h.SentID})
				copy(resp[26:28], buf[26:28])
				copy(resp[28:32], []byte{0x11, 0x22, 0x33, 0x44})
				binary.LittleEndian.PutUint32(resp[48:52], errCode)
				copy(resp[64:], []byte("FTTH"))
				_, _ = r.ctrlConn.WriteToUDP(resp, addr)
			case icom.LenToken:
				if buf[21] == icom.TokenAck {
					seq++
					capPkt := make([]byte, icom.LenCapabilities)
					icom.WriteHeader(capPkt, icom.Header{Length: icom.LenCapabilities, Type: icom.PktData, Seq: seq, SentID: radioID, RcvdID: h.SentID})
					binary.BigEndian.PutUint16(capPkt[0x40:0x42], 1)
					copy(capPkt[0x42:0x52], []byte("MOCKGUID12345678"))
					copy(capPkt[0x52:0x72], []byte(r.name))
					capPkt[0x94] = r.civAddr
					_, _ = r.ctrlConn.WriteToUDP(capPkt, addr)
				}
			case icom.LenConnInfo:
				seq++
				st := make([]byte, icom.LenStatus)
				icom.WriteHeader(st, icom.Header{Length: icom.LenStatus, Type: icom.PktData, Seq: seq, SentID: radioID, RcvdID: h.SentID})
				binary.BigEndian.PutUint16(st[66:68], uint16(r.civPort))
				binary.BigEndian.PutUint16(st[70:72], uint16(r.audioPort))
				_, _ = r.ctrlConn.WriteToUDP(st, addr)
			}
		}
	}
}

func (r *mockIcomRadio) serveCIV() {
	defer r.wg.Done()
	buf := make([]byte, 2048)
	const radioID uint32 = 0xAABBCC02
	var seq, sendSeq uint16

	for {
		n, addr, err := r.civConn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n < icom.HeaderSize {
			continue
		}
		h, _ := icom.ParseHeader(buf[:n])
		r.civRemote = addr

		switch h.Type {
		case icom.PktAYT:
			_, _ = r.civConn.WriteToUDP(icom.BuildControlPacket(icom.PktIAH, 0, radioID, h.SentID), addr)
		case icom.PktAYR:
			_, _ = r.civConn.WriteToUDP(icom.BuildControlPacket(icom.PktAYR, 0, radioID, h.SentID), addr)
		case icom.PktPing:
			reply, tms, _ := icom.ParsePingPacket(buf[:n])
			if !reply {
				_, _ = r.civConn.WriteToUDP(icom.BuildPingPacket(h.Seq, radioID, h.SentID, true, tms), addr)
			}
		case icom.PktData:
			payload, _, ok := icom.ParseCIVDataPacket(buf[:n])
			if !ok {
				continue
			}
			frames, _ := icom.ExtractCIVFrames(payload)
			for _, f := range frames {
				if len(f) < 6 || f[2] != r.civAddr {
					continue
				}
				resp := r.handleCIV(f)
				if resp != nil {
					seq++
					sendSeq++
					pkt := icom.BuildCIVDataPacket(seq, radioID, h.SentID, sendSeq, resp)
					_, _ = r.civConn.WriteToUDP(pkt, addr)
				}
			}
		}
	}
}

func (r *mockIcomRadio) handleCIV(f []byte) []byte {
	cmd := f[4]
	data := f[5 : len(f)-1]
	r.mu.Lock()
	defer r.mu.Unlock()

	switch cmd {
	case 0x25:
		if len(data) == 1 {
			hz := r.vfoA
			if data[0] == 0x01 {
				hz = r.vfoB
			}
			bcd := icom.EncodeFreqBCD(hz)
			return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, 0x25, append([]byte{data[0]}, bcd[:]...)...)
		}
		if len(data) >= 6 {
			if hz, err := icom.DecodeFreqBCD(data[1:6]); err == nil {
				if data[0] == 0x00 {
					r.vfoA = hz
				} else {
					r.vfoB = hz
				}
			}
			return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, icom.CIVAck)
		}
	case 0x26:
		if len(data) == 1 {
			d := byte(0x00)
			if r.dataMode {
				d = 0x01
			}
			return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, 0x26, 0x00, r.mode, d, 0x01)
		}
		if len(data) >= 3 {
			r.mode = data[1]
			r.dataMode = data[2] != 0x00
			return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, icom.CIVAck)
		}
	case 0x0F:
		if len(data) == 0 {
			v := byte(0x00)
			if r.split {
				v = 0x01
			}
			return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, 0x0F, v)
		}
		r.split = data[0] != 0x00
		return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, icom.CIVAck)
	case 0x1C:
		if len(data) == 1 && data[0] == 0x00 {
			v := byte(0x00)
			if r.ptt {
				v = 0x01
			}
			return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, 0x1C, 0x00, v)
		}
		if len(data) >= 2 && data[0] == 0x00 {
			if data[1] != 0x00 && r.dropFirstPTTOn && !r.droppedPTTOnce {
				r.droppedPTTOnce = true
				return nil
			}
			r.ptt = data[1] != 0x00
			return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, icom.CIVAck)
		}
	case 0x14:
		if len(data) == 1 && data[0] == 0x0A {
			bcd := icom.EncodeLevelBCD(icom.PercentToCIVLevel(r.drive))
			return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, 0x14, 0x0A, bcd[0], bcd[1])
		}
		if len(data) >= 3 && data[0] == 0x0A {
			if lvl, err := icom.DecodeLevelBCD(data[1:3]); err == nil {
				r.drive = icom.CIVLevelToPercent(lvl)
			}
			return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, icom.CIVAck)
		}
	case 0x15:
		if len(data) == 1 {
			switch data[0] {
			case 0x02:
				bcd := icom.EncodeLevelBCD(120) // S9 (-73 dBm)
				return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, 0x15, 0x02, bcd[0], bcd[1])
			case 0x11: // Po meter
				lvl := 0
				if r.ptt {
					lvl = 143 // 50%
				}
				bcd := icom.EncodeLevelBCD(lvl)
				return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, 0x15, 0x11, bcd[0], bcd[1])
			case 0x12: // SWR meter
				lvl := 0
				if r.ptt {
					lvl = 48 // SWR 1.5
				}
				bcd := icom.EncodeLevelBCD(lvl)
				return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, 0x15, 0x12, bcd[0], bcd[1])
			}
		}
	}
	return icom.BuildCIVFrame(icom.ControllerAddr, r.civAddr, icom.CIVAck)
}

func (r *mockIcomRadio) serveAudio() {
	defer r.wg.Done()
	buf := make([]byte, 4096)
	const radioID uint32 = 0xAABBCC03
	var clientID uint32
	var seq, sendSeq uint16
	connected := make(chan struct{})
	var once sync.Once

	// Reader goroutine
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		for {
			n, addr, err := r.audioConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < icom.HeaderSize {
				continue
			}
			h, _ := icom.ParseHeader(buf[:n])
			r.mu.Lock()
			r.audioRemote = addr
			clientID = h.SentID
			r.mu.Unlock()

			switch h.Type {
			case icom.PktAYT:
				_, _ = r.audioConn.WriteToUDP(icom.BuildControlPacket(icom.PktIAH, 0, radioID, h.SentID), addr)
			case icom.PktAYR:
				_, _ = r.audioConn.WriteToUDP(icom.BuildControlPacket(icom.PktAYR, 0, radioID, h.SentID), addr)
				once.Do(func() { close(connected) })
			case icom.PktPing:
				reply, tms, _ := icom.ParsePingPacket(buf[:n])
				if !reply {
					_, _ = r.audioConn.WriteToUDP(icom.BuildPingPacket(h.Seq, radioID, h.SentID, true, tms), addr)
				}
			case icom.PktData:
				if pcm, _, ok := icom.ParseAudioPacket(buf[:n]); ok && len(pcm) > 0 {
					r.mu.Lock()
					r.txAudioRx += len(pcm) / 2
					r.mu.Unlock()
				}
			}
		}
	}()

	select {
	case <-connected:
	case <-r.stopCh:
		return
	}

	// Stream 1 kHz RX sine wave at 48 kHz (960 bytes = 480 samples per 10 ms)
	samples := make([]float32, 480)
	for i := range samples {
		samples[i] = float32(0.4 * math.Sin(2*math.Pi*1000.0*float64(i)/48000.0))
	}
	pcm := audio.Float32ToInt16LE(samples, 1.0)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C:
			r.mu.Lock()
			addr := r.audioRemote
			cid := clientID
			r.mu.Unlock()
			if addr == nil {
				continue
			}
			seq++
			sendSeq++
			pkt := icom.BuildAudioPacket(seq, radioID, cid, sendSeq, pcm)
			if _, err := r.audioConn.WriteToUDP(pkt, addr); err == nil {
				r.mu.Lock()
				r.rxAudioTx += len(samples)
				r.mu.Unlock()
			}
		}
	}
}

func TestDualRigEndToEndBridge(t *testing.T) {
	mk2 := startMockIcomRadio(t, "IC-7300MK2", 0xB6, "ham", "pass7300", 14074000)
	defer mk2.close()
	ic705 := startMockIcomRadio(t, "IC-705", 0xA4, "ham", "pass705", 50313000)
	defer ic705.close()

	cfg := config.Config{
		WebListen: "127.0.0.1:0",
		Rigs: []config.RigConfig{
			{
				ID:              "ic7300mk2",
				Name:            "IC-7300MK2",
				Model:           "IC-7300MK2",
				Enabled:         true,
				IcomHost:        "127.0.0.1",
				IcomPort:        mk2.ctrlPort,
				Username:        "ham",
				Password:        "pass7300",
				CIVAddress:      "0xB6",
				AudioSampleRate: 48000,
				TXBufferMs:      100,
				RXGain:          1.0,
				TXGain:          1.0,
				TCIListen:       "127.0.0.1:0",
				MaxTXSeconds:    180,
				PollIntervalMs:  200,
			},
			{
				ID:              "ic705",
				Name:            "IC-705",
				Model:           "IC-705",
				Enabled:         true,
				IcomHost:        "127.0.0.1",
				IcomPort:        ic705.ctrlPort,
				Username:        "ham",
				Password:        "pass705",
				CIVAddress:      "0xA4",
				AudioSampleRate: 48000,
				TXBufferMs:      100,
				RXGain:          1.0,
				TXGain:          1.0,
				TCIListen:       "127.0.0.1:0",
				MaxTXSeconds:    180,
				PollIntervalMs:  200,
			},
		},
	}

	mgr := NewManager(cfg, "")
	mgr.StartAll()
	defer mgr.StopAll()

	// Wait for both rigs to finish connecting
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sts := mgr.Statuses()
		if len(sts) == 2 && sts[0].Connected && sts[1].Connected {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	sts := mgr.Statuses()
	if !sts[0].Connected || !sts[1].Connected {
		t.Fatalf("rigs failed to connect: %+v", sts)
	}

	// Connect two independent mock WSJT-X TCI clients simultaneously
	ws1, err := ws.Dial(sts[0].TCIListen, "/")
	if err != nil {
		t.Fatalf("ws1 dial failed: %v", err)
	}
	defer ws1.Close()

	ws2, err := ws.Dial(sts[1].TCIListen, "/")
	if err != nil {
		t.Fatalf("ws2 dial failed: %v", err)
	}
	defer ws2.Close()

	waitReady := func(c *ws.Conn) {
		for i := 0; i < 64; i++ {
			op, msg, err := c.ReadMessage()
			if err != nil {
				t.Fatalf("read snapshot: %v", err)
			}
			if op == ws.OpText && strings.Contains(string(msg), "ready;") {
				return
			}
		}
		t.Fatal("missing ready;")
	}
	waitReady(ws1)
	waitReady(ws2)

	// Verify CAT control on both rigs concurrently
	_ = ws1.WriteText([]byte("vfo:0,0,7074000;modulation:0,DIGU;split_enable:0,true;audio_start:0;"))
	_ = ws2.WriteText([]byte("vfo:0,0,144174000;modulation:0,DIGU;audio_start:0;"))

	time.Sleep(250 * time.Millisecond)

	mk2.mu.Lock()
	if mk2.vfoA != 7074000 || mk2.mode != icom.ModeUSB || !mk2.dataMode || !mk2.split {
		t.Fatalf("mk2 CAT mismatch: vfoA=%d mode=%x data=%v split=%v", mk2.vfoA, mk2.mode, mk2.dataMode, mk2.split)
	}
	mk2.mu.Unlock()

	ic705.mu.Lock()
	if ic705.vfoA != 144174000 || ic705.mode != icom.ModeUSB || !ic705.dataMode {
		t.Fatalf("ic705 CAT mismatch: vfoA=%d mode=%x data=%v", ic705.vfoA, ic705.mode, ic705.dataMode)
	}
	ic705.mu.Unlock()

	// Verify RX audio reaches ws1 & ws2
	waitRXAudio := func(c *ws.Conn, label string) {
		dl := time.Now().Add(2 * time.Second)
		for time.Now().Before(dl) {
			op, msg, err := c.ReadMessage()
			if err != nil {
				t.Fatalf("%s read rx audio: %v", label, err)
			}
			if op == ws.OpBinary {
				hdr, herr := tci.ParseStreamHeader(msg)
				if herr == nil && hdr.Type == tci.StreamRXAudio && len(msg) > tci.StreamHeaderSize {
					return
				}
			}
		}
		t.Fatalf("%s did not receive RX_AUDIO_STREAM", label)
	}
	waitRXAudio(ws1, "IC-7300MK2")
	waitRXAudio(ws2, "IC-705")

	// Trigger TX on IC-7300MK2 via TCI, respond to TX_CHRONO, verify audio arrives at mock radio
	_ = ws1.WriteText([]byte("trx:0,true,tci;"))
	dl := time.Now().Add(2 * time.Second)
	sentTX := false
	for time.Now().Before(dl) {
		op, msg, err := ws1.ReadMessage()
		if err != nil {
			t.Fatalf("ws1 read tx_chrono: %v", err)
		}
		if op == ws.OpBinary {
			hdr, herr := tci.ParseStreamHeader(msg)
			if herr == nil && hdr.Type == tci.StreamTXChrono {
				frames := int(hdr.Length / hdr.Channels)
				mono := make([]float32, frames)
				for i := range mono {
					mono[i] = float32(0.3 * math.Sin(2*math.Pi*1500.0*float64(i)/48000.0))
				}
				payload := audio.EncodeTCIPCM(mono, hdr.Format, hdr.Channels, 1.0)
				txHdr := tci.StreamHeader{
					Receiver:   0,
					SampleRate: hdr.SampleRate,
					Format:     hdr.Format,
					Length:     hdr.Length,
					Type:       tci.StreamTXAudio,
					Channels:   hdr.Channels,
					Count:      1,
				}
				_ = ws1.WriteBinary(append(txHdr.Marshal(), payload...))
				sentTX = true
				break
			}
		}
	}
	if !sentTX {
		t.Fatal("ws1 did not receive TX_CHRONO")
	}

	time.Sleep(150 * time.Millisecond)
	mk2.mu.Lock()
	mk2PTT := mk2.ptt
	mk2TXSamples := mk2.txAudioRx
	mk2.mu.Unlock()
	if !mk2PTT || mk2TXSamples == 0 {
		t.Fatalf("expected mk2 PTT=true and TX samples > 0, got ptt=%v samples=%d", mk2PTT, mk2TXSamples)
	}

	// Verify disconnecting ws1 while transmitting immediately releases PTT on mk2!
	_ = ws1.Close()
	time.Sleep(150 * time.Millisecond)
	mk2.mu.Lock()
	mk2PTTAfter := mk2.ptt
	mk2.mu.Unlock()
	if mk2PTTAfter {
		t.Fatal("expected mk2 PTT to be released automatically when TCI client disconnected")
	}
}

func TestIC705TestPTTAndResampledTX(t *testing.T) {
	ic705 := startMockIcomRadio(t, "IC-705", 0xA4, "ham", "pass705", 14074000)
	defer ic705.close()

	cfg := config.Config{
		WebListen: "127.0.0.1:0",
		Rigs: []config.RigConfig{
			{
				ID:              "ic705",
				Name:            "IC-705",
				Model:           "IC-705",
				Enabled:         true,
				IcomHost:        "127.0.0.1",
				IcomPort:        ic705.ctrlPort,
				Username:        "ham",
				Password:        "pass705",
				CIVAddress:      "0xA4",
				AudioSampleRate: 16000,
				TXBufferMs:      100,
				RXGain:          1.0,
				TXGain:          1.0,
				TCIListen:       "127.0.0.1:0",
				MaxTXSeconds:    180,
				PollIntervalMs:  200,
			},
		},
	}

	mgr := NewManager(cfg, "")
	mgr.StartAll()
	defer mgr.StopAll()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sts := mgr.Statuses()
		if len(sts) == 1 && sts[0].Connected {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	sts := mgr.Statuses()
	if !sts[0].Connected {
		t.Fatalf("ic705 failed to connect: %+v", sts)
	}

	cl, err := ws.Dial(sts[0].TCIListen, "/")
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer cl.Close()

	for i := 0; i < 64; i++ {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read snapshot: %v", err)
		}
		if op == ws.OpText {
			line := string(msg)
			if line == "vfo:0,0,0;" || line == "vfo:0,1,0;" {
				t.Fatalf("unexpected zero VFO in IC-705 snapshot: %q", line)
			}
			if strings.Contains(line, "ready;") {
				break
			}
		}
	}

	// 1. Test PTT (trx:0,true; then trx:0,false;) without audio_start
	if err := cl.WriteText([]byte("trx:0,true;")); err != nil {
		t.Fatalf("write trx true: %v", err)
	}
	time.Sleep(250 * time.Millisecond)

	ic705.mu.Lock()
	pttOn := ic705.ptt
	txRxBeforeAudio := ic705.txAudioRx
	ic705.mu.Unlock()
	if !pttOn {
		t.Fatal("expected ic705 PTT=true during Test PTT")
	}
	if txRxBeforeAudio != 0 {
		t.Fatalf("expected 0 TX audio samples sent during Test PTT without TCI audio, got %d", txRxBeforeAudio)
	}

	if err := cl.WriteText([]byte("trx:0,false;")); err != nil {
		t.Fatalf("write trx false: %v", err)
	}
	time.Sleep(150 * time.Millisecond)

	sts = mgr.Statuses()
	if !sts[0].Connected || sts[0].PTT {
		t.Fatalf("expected ic705 to remain connected with PTT=false after Test PTT, got %+v", sts[0])
	}

	// 2. Full FT8 TX with 48 kHz TCI audio resampled to 16 kHz ICOM stream
	if err := cl.WriteText([]byte("audio_start:0;trx:0,true,tci;")); err != nil {
		t.Fatalf("write audio_start + trx: %v", err)
	}

	sentTX := false
	dl := time.Now().Add(2 * time.Second)
	for time.Now().Before(dl) {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read tx_chrono: %v", err)
		}
		if op == ws.OpBinary {
			hdr, herr := tci.ParseStreamHeader(msg)
			if herr == nil && hdr.Type == tci.StreamTXChrono {
				frames := int(hdr.Length / hdr.Channels)
				mono := make([]float32, frames)
				for i := range mono {
					mono[i] = float32(0.3 * math.Sin(2*math.Pi*1200.0*float64(i)/48000.0))
				}
				payload := audio.EncodeTCIPCM(mono, hdr.Format, hdr.Channels, 1.0)
				txHdr := tci.StreamHeader{
					Receiver:   0,
					SampleRate: hdr.SampleRate,
					Format:     hdr.Format,
					Length:     hdr.Length,
					Type:       tci.StreamTXAudio,
					Channels:   hdr.Channels,
					Count:      1,
				}
				_ = cl.WriteBinary(append(txHdr.Marshal(), payload...))
				sentTX = true
				break
			}
		}
	}
	if !sentTX {
		t.Fatal("did not receive TX_CHRONO for IC-705")
	}

	time.Sleep(150 * time.Millisecond)
	ic705.mu.Lock()
	txSamples := ic705.txAudioRx
	ic705.mu.Unlock()
	if txSamples == 0 {
		t.Fatal("expected resampled 16 kHz TX audio samples delivered to mock IC-705")
	}
}

func TestIC705SetPTTRetryOnDroppedPacket(t *testing.T) {
	ic705 := startMockIcomRadio(t, "IC-705", 0xA4, "ham", "pass705", 3573000)
	ic705.mu.Lock()
	ic705.dropFirstPTTOn = true
	ic705.mu.Unlock()
	defer ic705.close()

	cfg := config.Config{
		WebListen: "127.0.0.1:0",
		Rigs: []config.RigConfig{
			{
				ID:              "ic705",
				Name:            "IC-705",
				Model:           "IC-705",
				Enabled:         true,
				IcomHost:        "127.0.0.1",
				IcomPort:        ic705.ctrlPort,
				Username:        "ham",
				Password:        "pass705",
				CIVAddress:      "0xA4",
				AudioSampleRate: 16000,
				TXBufferMs:      100,
				RXGain:          1.0,
				TXGain:          1.0,
				TCIListen:       "127.0.0.1:0",
				MaxTXSeconds:    180,
				PollIntervalMs:  200,
			},
		},
	}

	mgr := NewManager(cfg, "")
	mgr.StartAll()
	defer mgr.StopAll()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sts := mgr.Statuses()
		if len(sts) == 1 && sts[0].Connected {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	sts := mgr.Statuses()
	if !sts[0].Connected {
		t.Fatalf("ic705 failed to connect: %+v", sts)
	}

	cl, err := ws.Dial(sts[0].TCIListen, "/")
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer cl.Close()

	for i := 0; i < 64; i++ {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read snapshot: %v", err)
		}
		if op == ws.OpText && string(msg) == "ready;" {
			break
		}
	}

	if err := cl.WriteText([]byte("trx:0,true;")); err != nil {
		t.Fatalf("write trx true: %v", err)
	}

	dl := time.Now().Add(2 * time.Second)
	gotPTT := false
	for time.Now().Before(dl) {
		ic705.mu.Lock()
		ptt := ic705.ptt
		dropped := ic705.droppedPTTOnce
		ic705.mu.Unlock()
		if dropped && ptt {
			gotPTT = true
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !gotPTT {
		t.Fatalf("expected SetPTT(true) retry to succeed after first dropped 0x1C packet; logs=%v", mgr.Statuses()[0].Logs)
	}

	if err := cl.WriteText([]byte("trx:0,false;")); err != nil {
		t.Fatalf("write trx false: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
}

func TestIC9700PresetAnd23cmBand(t *testing.T) {
	ic9700 := startMockIcomRadio(t, "IC-9700", icom.DefaultIC9700Addr, "ham", "pass9700", 144174000)
	defer ic9700.close()

	cfg := config.Config{
		WebListen: "127.0.0.1:0",
		Rigs: []config.RigConfig{
			{
				ID:              "ic9700",
				Name:            "IC-9700",
				Model:           "IC-9700",
				Enabled:         true,
				IcomHost:        "127.0.0.1",
				IcomPort:        ic9700.ctrlPort,
				Username:        "ham",
				Password:        "pass9700",
				CIVAddress:      "", // verify default preset resolves to 0xA2
				AudioSampleRate: 48000,
				TXBufferMs:      100,
				RXGain:          1.0,
				TXGain:          1.0,
				TCIListen:       "127.0.0.1:0",
				MaxTXSeconds:    180,
				PollIntervalMs:  200,
			},
		},
	}

	mgr := NewManager(cfg, "")
	mgr.StartAll()
	defer mgr.StopAll()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sts := mgr.Statuses()
		if len(sts) == 1 && sts[0].Connected {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	sts := mgr.Statuses()
	if !sts[0].Connected {
		t.Fatalf("ic9700 failed to connect: %+v", sts)
	}
	if sts[0].CIVAddr != "0xA2" {
		t.Fatalf("expected IC-9700 default CI-V 0xA2, got %s", sts[0].CIVAddr)
	}

	cl, err := ws.Dial(sts[0].TCIListen, "/")
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer cl.Close()

	var sawLimits, sawInitVFO bool
	for i := 0; i < 64; i++ {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read snapshot: %v", err)
		}
		if op == ws.OpText {
			line := string(msg)
			if line == "vfo_limits:144000000,1300000000;" {
				sawLimits = true
			}
			if line == "vfo:0,0,144174000;" {
				sawInitVFO = true
			}
			if line == "ready;" {
				break
			}
		}
	}
	if !sawLimits || !sawInitVFO {
		t.Fatalf("missing expected IC-9700 snapshot values: limits=%v initVFO=%v", sawLimits, sawInitVFO)
	}

	// Tune to 23cm FT8 (1296.174 MHz) over TCI
	if err := cl.WriteText([]byte("vfo:0,0,1296174000;")); err != nil {
		t.Fatalf("write 23cm vfo: %v", err)
	}
	got23cm := false
	dl := time.Now().Add(2 * time.Second)
	for time.Now().Before(dl) {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read 23cm vfo response: %v", err)
		}
		if op == ws.OpText && string(msg) == "vfo:0,0,1296174000;" {
			got23cm = true
			break
		}
	}
	if !got23cm {
		t.Fatal("did not receive vfo:0,0,1296174000; after tuning IC-9700 to 23cm")
	}
	ic9700.mu.Lock()
	radioVFOA := ic9700.vfoA
	ic9700.mu.Unlock()
	if radioVFOA != 1296174000 {
		t.Fatalf("mock IC-9700 vfoA=%d want 1296174000", radioVFOA)
	}
}

func TestTXPowerAndSWRTelemetry(t *testing.T) {
	ic705 := startMockIcomRadio(t, "IC-705", icom.DefaultIC705Addr, "ham", "pass705", 14074000)
	defer ic705.close()

	cfg := config.Config{
		WebListen: "127.0.0.1:0",
		Rigs: []config.RigConfig{
			{
				ID:              "ic705",
				Name:            "IC-705",
				Model:           "IC-705",
				Enabled:         true,
				IcomHost:        "127.0.0.1",
				IcomPort:        ic705.ctrlPort,
				Username:        "ham",
				Password:        "pass705",
				CIVAddress:      "0xA4",
				AudioSampleRate: 16000,
				TXBufferMs:      100,
				RXGain:          1.0,
				TXGain:          1.0,
				TCIListen:       "127.0.0.1:0",
				MaxTXSeconds:    180,
				PollIntervalMs:  100,
			},
		},
	}

	mgr := NewManager(cfg, "")
	mgr.StartAll()
	defer mgr.StopAll()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sts := mgr.Statuses()
		if len(sts) == 1 && sts[0].Connected {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	sts := mgr.Statuses()
	if !sts[0].Connected {
		t.Fatalf("ic705 failed to connect: %+v", sts)
	}

	cl, err := ws.Dial(sts[0].TCIListen, "/")
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer cl.Close()

	for i := 0; i < 64; i++ {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read snapshot: %v", err)
		}
		if op == ws.OpText && string(msg) == "ready;" {
			break
		}
	}

	if err := cl.WriteText([]byte("tx_sensors_enable:true,500;trx:0,true;")); err != nil {
		t.Fatalf("write tx_sensors_enable + trx: %v", err)
	}

	gotSensor := false
	dl := time.Now().Add(2 * time.Second)
	for time.Now().Before(dl) {
		op, msg, err := cl.ReadMessage()
		if err != nil {
			t.Fatalf("read tx_sensors: %v", err)
		}
		if op == ws.OpText && string(msg) == "tx_sensors:0,-10.0,5.0,5.0,1.5;" {
			gotSensor = true
			break
		}
	}
	if !gotSensor {
		t.Fatal("did not receive tx_sensors:0,-10.0,5.0,5.0,1.5; during TX")
	}

	stTX := mgr.Statuses()[0]
	if stTX.TXPowerW < 4.9 || stTX.TXPowerPct < 49.0 || stTX.SWR < 1.4 {
		t.Fatalf("unexpected TX telemetry: powerW=%.1f pct=%.1f swr=%.1f", stTX.TXPowerW, stTX.TXPowerPct, stTX.SWR)
	}

	// Unkey and verify live meters reset while peak values stay retained
	if err := cl.WriteText([]byte("trx:0,false;")); err != nil {
		t.Fatalf("write trx false: %v", err)
	}
	time.Sleep(150 * time.Millisecond)

	stRX := mgr.Statuses()[0]
	if stRX.PTT || stRX.TXPowerW != 0 || stRX.SWR != 1.0 {
		t.Fatalf("expected live TX meters reset on RX, got ptt=%v powerW=%.1f swr=%.1f", stRX.PTT, stRX.TXPowerW, stRX.SWR)
	}
	if stRX.PeakTXPowerW < 4.9 || stRX.PeakSWR < 1.4 {
		t.Fatalf("expected last-TX peak retained, got peakW=%.1f peakSWR=%.1f", stRX.PeakTXPowerW, stRX.PeakSWR)
	}
}

func TestAutoReconnectAfterRadioSilentDrop(t *testing.T) {
	radio1 := startMockIcomRadio(t, "IC-705", 0xA4, "u", "p", 7074000)
	ctrlPort := radio1.ctrlPort

	rc := config.RigConfig{
		ID:              "ic705-recon",
		Name:            "IC-705",
		Model:           "IC-705",
		Enabled:         true,
		IcomHost:        "127.0.0.1",
		IcomPort:        ctrlPort,
		Username:        "u",
		Password:        "p",
		CIVAddress:      "0xA4",
		AudioSampleRate: 16000,
		TXBufferMs:      100,
		PollIntervalMs:  200,
		TCIListen:       "127.0.0.1:0",
		RXGain:          1.0,
		TXGain:          1.0,
		MaxTXSeconds:    180,
	}
	b := NewRigBridge(rc)
	b.SetRecvTimeout(600 * time.Millisecond)
	if err := b.Start(); err != nil {
		radio1.close()
		t.Fatalf("bridge Start failed: %v", err)
	}
	defer b.Stop()

	// 1. Wait for initial connection
	waitConn := func(want bool, timeout time.Duration) bool {
		dl := time.Now().Add(timeout)
		for time.Now().Before(dl) {
			if b.Status().Connected == want {
				return true
			}
			time.Sleep(40 * time.Millisecond)
		}
		return b.Status().Connected == want
	}
	if !waitConn(true, 5*time.Second) {
		radio1.close()
		t.Fatalf("initial connect timed out: %+v", b.Status())
	}

	// 2. Test manual reconnect while connected
	if err := b.Reconnect(); err != nil {
		radio1.close()
		t.Fatalf("manual Reconnect failed: %v", err)
	}
	dl := time.Now().Add(3 * time.Second)
	sawManualLog := false
	for time.Now().Before(dl) {
		st := b.Status()
		for _, line := range st.Logs {
			if strings.Contains(line, "Manual reconnect requested") {
				sawManualLog = true
				break
			}
		}
		if sawManualLog && st.Connected {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !sawManualLog || !b.Status().Connected {
		radio1.close()
		t.Fatalf("expected manual reconnect to cycle and stay connected, sawLog=%v status=%+v", sawManualLog, b.Status())
	}

	// 3. Silently kill radio1 (no PktDisconnect sent — simulates power-off / Wi-Fi drop)
	radio1.close()

	// Watchdog must detect dead peer and transition Connected -> false within 3s
	if !waitConn(false, 3*time.Second) {
		t.Fatalf("expected bridge to detect silent radio drop within 3s, still connected: %+v", b.Status())
	}

	// 4. Start radio2 on the exact same control port with a new frequency
	radio2 := startMockIcomRadioOnPort(t, ctrlPort, "IC-705", 0xA4, "u", "p", 14074000)
	defer radio2.close()

	// Bridge must automatically reconnect and pick up the new VFO frequency
	if !waitConn(true, 6*time.Second) {
		t.Fatalf("bridge did not auto-reconnect after radio came back: %+v", b.Status())
	}
	vfoDL := time.Now().Add(3 * time.Second)
	for time.Now().Before(vfoDL) {
		if b.Status().VFOA == 14074000 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if b.Status().VFOA != 14074000 {
		t.Fatalf("expected VFO A 14074000 after auto-reconnect, got %d", b.Status().VFOA)
	}
}
