package icom

import (
	"bytes"
	"testing"
)

func TestEncodePasscode(t *testing.T) {
	enc := EncodePasscode("beer")
	if enc[0] == 0 || enc[3] == 0 || enc[4] != 0 {
		t.Fatalf("unexpected encoded passcode layout: %x", enc)
	}
	// Deterministic check
	if enc != EncodePasscode("beer") {
		t.Fatal("passcode encoding is not deterministic")
	}
	// Verify length truncation at 16 bytes
	long := EncodePasscode("0123456789abcdefXYZ")
	exact16 := EncodePasscode("0123456789abcdef")
	if long != exact16 {
		t.Fatal("expected passcode encoding to truncate at 16 bytes")
	}
}

func TestFreqBCDRoundTrip(t *testing.T) {
	freqs := []uint64{7074000, 14074000, 50313000, 144174000, 432174000, 1296174000}
	for _, hz := range freqs {
		bcd := EncodeFreqBCD(hz)
		got, err := DecodeFreqBCD(bcd[:])
		if err != nil {
			t.Fatalf("DecodeFreqBCD(%d): %v", hz, err)
		}
		if got != hz {
			t.Fatalf("freq round-trip mismatch: got %d want %d", got, hz)
		}
	}
	// Verify known BCD representation for 14.074.000 Hz: 00 40 07 14 00
	expected := [5]byte{0x00, 0x40, 0x07, 0x14, 0x00}
	if got := EncodeFreqBCD(14074000); got != expected {
		t.Fatalf("14074000 BCD mismatch: got %x want %x", got, expected)
	}
}

func TestLevelBCDAndModes(t *testing.T) {
	for _, val := range []int{0, 1, 50, 120, 241, 255} {
		bcd := EncodeLevelBCD(val)
		got, err := DecodeLevelBCD(bcd[:])
		if err != nil {
			t.Fatalf("DecodeLevelBCD(%d): %v", val, err)
		}
		if got != val {
			t.Fatalf("level mismatch: got %d want %d", got, val)
		}
	}

	if SMeterToDBm(0) != -127 || SMeterToDBm(120) != -73 || SMeterToDBm(241) != -13 {
		t.Fatalf("unexpected S-meter dBm conversion: 0=%d 120=%d 241=%d",
			SMeterToDBm(0), SMeterToDBm(120), SMeterToDBm(241))
	}

	if got := PoMeterToPercent(0); got != 0 {
		t.Fatalf("PoMeterToPercent(0)=%v want 0", got)
	}
	if got := PoMeterToPercent(143); got < 49.9 || got > 50.1 {
		t.Fatalf("PoMeterToPercent(143)=%v want 50", got)
	}
	if got := PoMeterToPercent(212); got < 99.9 || got > 100.1 {
		t.Fatalf("PoMeterToPercent(212)=%v want 100", got)
	}
	if got := PoMeterToPercent(255); got != 100 {
		t.Fatalf("PoMeterToPercent(255)=%v want 100", got)
	}

	if MaxPowerWatts("IC-7300MK2", 14074000) != 100 ||
		MaxPowerWatts("IC-705", 14074000) != 10 ||
		MaxPowerWatts("IC-9700", 144174000) != 100 ||
		MaxPowerWatts("IC-9700", 432174000) != 75 ||
		MaxPowerWatts("IC-9700", 1296174000) != 10 {
		t.Fatal("unexpected MaxPowerWatts mapping")
	}

	if SWRMeterToRatio(0) != 1.0 || SWRMeterToRatio(48) != 1.5 || SWRMeterToRatio(80) != 2.0 || SWRMeterToRatio(120) != 3.0 {
		t.Fatalf("unexpected SWRMeterToRatio calibration: 0=%v 48=%v 80=%v 120=%v",
			SWRMeterToRatio(0), SWRMeterToRatio(48), SWRMeterToRatio(80), SWRMeterToRatio(120))
	}
	if got := SWRMeterToRatio(200); got <= 3.0 || got > 9.9 {
		t.Fatalf("SWRMeterToRatio(200)=%v out of expected (3.0, 9.9]", got)
	}

	m, data, ok := TCIModeToICOM("DIGU")
	if !ok || m != ModeUSB || !data {
		t.Fatalf("DIGU mapping failed: mode=%x data=%v ok=%v", m, data, ok)
	}
	if got := ICOMModeToTCI(m, data); got != "DIGU" {
		t.Fatalf("expected DIGU, got %s", got)
	}
}

func TestExtractCIVFrames(t *testing.T) {
	f1 := BuildCIVFrame(ControllerAddr, DefaultIC7300MK2Addr, 0x03, 0x00, 0x40, 0x07, 0x14, 0x00)
	f2 := BuildCIVFrame(ControllerAddr, DefaultIC705Addr, 0xFB)
	partial := []byte{0xFE, 0xFE, 0xE0, 0xA4}

	buf := append(append([]byte{0x00}, f1...), f2...)
	buf = append(buf, partial...)

	frames, rem := ExtractCIVFrames(buf)
	if len(frames) != 2 {
		t.Fatalf("expected 2 frames, got %d", len(frames))
	}
	if !bytes.Equal(frames[0], f1) || !bytes.Equal(frames[1], f2) {
		t.Fatalf("extracted frames mismatch")
	}
	if !bytes.Equal(rem, partial) {
		t.Fatalf("remainder mismatch: got %x want %x", rem, partial)
	}
}

func TestPacketRoundTrips(t *testing.T) {
	login := BuildLoginPacket(1, 0x11223344, 0x55667788, 2, [2]byte{0xAB, 0xCD}, "alice", "secret", "icom-tci")
	if len(login) != LenLogin {
		t.Fatalf("login len=%d", len(login))
	}
	h, err := ParseHeader(login)
	if err != nil || h.Length != LenLogin || h.Seq != 1 || h.SentID != 0x11223344 || h.RcvdID != 0x55667788 {
		t.Fatalf("unexpected login header: %+v err=%v", h, err)
	}

	audio := BuildAudioPacket(5, 1, 2, 10, []byte{1, 2, 3, 4})
	pcm, aSeq, ok := ParseAudioPacket(audio)
	if !ok || aSeq != 10 || !bytes.Equal(pcm, []byte{1, 2, 3, 4}) {
		t.Fatalf("audio roundtrip failed: ok=%v seq=%d pcm=%x", ok, aSeq, pcm)
	}

	civFrame := BuildCIVFrame(0xB6, 0xE0, 0x03)
	civPkt := BuildCIVDataPacket(6, 1, 2, 11, civFrame)
	gotCIV, cSeq, ok := ParseCIVDataPacket(civPkt)
	if !ok || cSeq != 11 || !bytes.Equal(gotCIV, civFrame) {
		t.Fatalf("civ packet roundtrip failed: ok=%v seq=%d", ok, cSeq)
	}
}
