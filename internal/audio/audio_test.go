package audio

import (
	"math"
	"testing"
)

func TestSampleRingBuffer(t *testing.T) {
	rb := NewSampleRingBuffer(8)

	rb.Write([]float32{1, 2, 3, 4})
	if rb.Available() != 4 {
		t.Fatalf("expected 4 available, got %d", rb.Available())
	}

	out := make([]float32, 2)
	n := rb.Read(out)
	if n != 2 || out[0] != 1 || out[1] != 2 {
		t.Fatalf("unexpected read: n=%d out=%v", n, out)
	}

	// Overflow test: currently 2 elements (3,4); writing 8 keeps newest 8
	rb.Write([]float32{5, 6, 7, 8, 9, 10, 11, 12})
	if rb.Available() != 8 {
		t.Fatalf("expected 8 available after overflow, got %d", rb.Available())
	}

	all := make([]float32, 10)
	n = rb.ReadExactOrZero(all)
	if n != 8 {
		t.Fatalf("expected 8 samples read, got %d", n)
	}
	expected := []float32{5, 6, 7, 8, 9, 10, 11, 12, 0, 0}
	for i, v := range expected {
		if all[i] != v {
			t.Fatalf("at %d: expected %v, got %v", i, v, all[i])
		}
	}
}

func TestResamplerUpsampleAndDownsample(t *testing.T) {
	// Generate a 1000 Hz sine wave at 16 kHz, upsample to 48 kHz, then verify output rate & amplitude
	up := NewResampler(16000, 48000)
	down := NewResampler(48000, 16000)

	in := make([]float32, 1600) // 100 ms @ 16kHz
	for i := range in {
		in[i] = float32(math.Sin(2 * math.Pi * 1000.0 * float64(i) / 16000.0))
	}

	var upsampled []float32
	for i := 0; i < len(in); i += 160 {
		upsampled = append(upsampled, up.Process(in[i:i+160])...)
	}

	if len(upsampled) < 4700 || len(upsampled) > 4810 {
		t.Fatalf("unexpected upsampled length: %d", len(upsampled))
	}

	downsampled := down.Process(upsampled)
	if len(downsampled) < 1550 || len(downsampled) > 1610 {
		t.Fatalf("unexpected downsampled length: %d", len(downsampled))
	}

	db := RMSdBFS(downsampled)
	if db < -6.0 || db > -2.0 {
		t.Fatalf("unexpected RMS after round-trip: %.2f dBFS", db)
	}
}

func TestPCMFormatsRoundTrip(t *testing.T) {
	in := []float32{0.0, 0.5, -0.5, 0.25, -0.25}
	for _, fmtType := range []uint32{FormatInt16, FormatInt24, FormatInt32, FormatFloat32} {
		for _, ch := range []uint32{1, 2} {
			encoded := EncodeTCIPCM(in, fmtType, ch, 1.0)
			decoded := DecodeTCIPCM(encoded, fmtType, ch)
			if len(decoded) != len(in) {
				t.Fatalf("fmt=%d ch=%d length mismatch: got %d want %d", fmtType, ch, len(decoded), len(in))
			}
			for i := range in {
				if math.Abs(float64(decoded[i]-in[i])) > 1e-3 {
					t.Fatalf("fmt=%d ch=%d idx=%d mismatch: got %f want %f", fmtType, ch, i, decoded[i], in[i])
				}
			}
		}
	}

	pcm16 := Float32ToInt16LE(in, 1.0)
	back := Int16LEToFloat32(pcm16)
	for i := range in {
		if math.Abs(float64(back[i]-in[i])) > 1e-3 {
			t.Fatalf("int16le mismatch at %d: got %f want %f", i, back[i], in[i])
		}
	}
}
