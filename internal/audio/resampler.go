package audio

import (
	"encoding/binary"
	"math"
)

// TCI SampleFormat constants matching ExpertSDR3 TCI specification.
const (
	FormatInt16   uint32 = 0
	FormatInt24   uint32 = 1
	FormatInt32   uint32 = 2
	FormatFloat32 uint32 = 3
)

// Resampler performs streaming linear interpolation between arbitrary sample rates.
// It maintains fractional phase and the previous boundary sample across consecutive chunks.
type Resampler struct {
	inRate     int
	outRate    int
	step       float64
	pos        float64
	lastSample float32
	hasLast    bool
}

// NewResampler creates a streaming resampler from inRate to outRate.
func NewResampler(inRate, outRate int) *Resampler {
	if inRate <= 0 {
		inRate = 48000
	}
	if outRate <= 0 {
		outRate = 48000
	}
	return &Resampler{
		inRate:  inRate,
		outRate: outRate,
		step:    float64(inRate) / float64(outRate),
	}
}

// InRate returns the configured input sample rate.
func (r *Resampler) InRate() int { return r.inRate }

// OutRate returns the configured output sample rate.
func (r *Resampler) OutRate() int { return r.outRate }

// Reset clears the internal phase state.
func (r *Resampler) Reset() {
	r.pos = 0
	r.lastSample = 0
	r.hasLast = false
}

// Process resamples a chunk of mono float32 samples.
func (r *Resampler) Process(in []float32) []float32 {
	if len(in) == 0 {
		return nil
	}
	if r.inRate == r.outRate {
		out := make([]float32, len(in))
		copy(out, in)
		r.lastSample = in[len(in)-1]
		r.hasLast = true
		return out
	}

	if !r.hasLast {
		r.lastSample = in[0]
		r.hasLast = true
	}

	// Estimate output length with a small margin
	estOut := int(math.Ceil(float64(len(in))/r.step)) + 2
	out := make([]float32, 0, estOut)

	n := float64(len(in))
	for r.pos < n {
		idx := int(math.Floor(r.pos))
		frac := float32(r.pos - float64(idx))

		var s0, s1 float32
		if idx < 0 {
			s0 = r.lastSample
			s1 = in[0]
			frac = float32(r.pos + 1.0)
		} else if idx+1 < len(in) {
			s0 = in[idx]
			s1 = in[idx+1]
		} else {
			// Need the first sample of the next chunk to interpolate cleanly
			break
		}

		out = append(out, s0+(s1-s0)*frac)
		r.pos += r.step
	}

	// If pos reached [len(in)-1, len(in)), we keep the negative fractional offset
	// relative to the start of the next chunk, preserving lastSample.
	r.pos -= n
	r.lastSample = in[len(in)-1]
	return out
}

// Int16LEToFloat32 converts little-endian 16-bit signed PCM bytes to normalized [-1, 1] float32 samples.
func Int16LEToFloat32(b []byte) []float32 {
	n := len(b) / 2
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		s := int16(binary.LittleEndian.Uint16(b[i*2 : i*2+2]))
		out[i] = float32(s) / 32768.0
	}
	return out
}

// Float32ToInt16LE converts normalized float32 samples with gain into little-endian 16-bit signed PCM bytes.
func Float32ToInt16LE(samples []float32, gain float32) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		v := s * gain * 32767.0
		if v > 32767.0 {
			v = 32767.0
		} else if v < -32767.0 {
			v = -32767.0
		}
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(int16(math.Round(float64(v)))))
	}
	return out
}

// MonoToStereoFloat32 duplicates mono samples into interleaved L/R stereo.
func MonoToStereoFloat32(mono []float32) []float32 {
	out := make([]float32, len(mono)*2)
	for i, s := range mono {
		out[i*2] = s
		out[i*2+1] = s
	}
	return out
}

// StereoToMonoFloat32 downmixes interleaved L/R stereo into mono by averaging 0.5*(L+R).
func StereoToMonoFloat32(stereo []float32) []float32 {
	n := len(stereo) / 2
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = 0.5 * (stereo[i*2] + stereo[i*2+1])
	}
	return out
}

// ClampSample clamps a float32 audio sample into [-1.0, 1.0].
func ClampSample(v float32) float32 {
	if v > 1.0 {
		return 1.0
	}
	if v < -1.0 {
		return -1.0
	}
	return v
}

// BytesPerSample returns the byte size of one scalar sample for a TCI SampleFormat.
func BytesPerSample(format uint32) int {
	switch format {
	case FormatInt16:
		return 2
	case FormatInt24:
		return 3
	case FormatInt32, FormatFloat32:
		return 4
	default:
		return 4
	}
}

// EncodeTCIPCM encodes mono float32 samples into TCI binary payload bytes in the requested format and channel count.
func EncodeTCIPCM(mono []float32, format uint32, channels uint32, gain float32) []byte {
	if channels != 1 && channels != 2 {
		channels = 2
	}
	totalSamples := len(mono) * int(channels)
	bps := BytesPerSample(format)
	out := make([]byte, totalSamples*bps)

	writeSample := func(idx int, v float32) {
		v = ClampSample(v * gain)
		off := idx * bps
		switch format {
		case FormatInt16:
			iv := int16(math.Round(float64(v * 32767.0)))
			binary.LittleEndian.PutUint16(out[off:off+2], uint16(iv))
		case FormatInt24:
			iv := int32(math.Round(float64(v * 8388607.0)))
			out[off] = byte(iv)
			out[off+1] = byte(iv >> 8)
			out[off+2] = byte(iv >> 16)
		case FormatInt32:
			iv := int32(math.Round(float64(v * 2147483647.0)))
			binary.LittleEndian.PutUint32(out[off:off+4], uint32(iv))
		case FormatFloat32:
			binary.LittleEndian.PutUint32(out[off:off+4], math.Float32bits(v))
		default:
			binary.LittleEndian.PutUint32(out[off:off+4], math.Float32bits(v))
		}
	}

	if channels == 1 {
		for i, s := range mono {
			writeSample(i, s)
		}
	} else {
		for i, s := range mono {
			writeSample(i*2, s)
			writeSample(i*2+1, s)
		}
	}
	return out
}

// DecodeTCIPCM decodes a TCI binary audio payload (mono or stereo, Int16/Int24/Int32/Float32) into mono float32 samples.
func DecodeTCIPCM(data []byte, format uint32, channels uint32) []float32 {
	if channels == 0 {
		channels = 2
	}
	bps := BytesPerSample(format)
	if bps <= 0 || len(data) < bps*int(channels) {
		return nil
	}
	totalScalars := len(data) / bps
	scalars := make([]float32, totalScalars)

	for i := 0; i < totalScalars; i++ {
		off := i * bps
		switch format {
		case FormatInt16:
			s := int16(binary.LittleEndian.Uint16(data[off : off+2]))
			scalars[i] = float32(s) / 32768.0
		case FormatInt24:
			raw := int32(data[off]) | (int32(data[off+1]) << 8) | (int32(int8(data[off+2])) << 16)
			scalars[i] = float32(raw) / 8388608.0
		case FormatInt32:
			s := int32(binary.LittleEndian.Uint32(data[off : off+4]))
			scalars[i] = float32(float64(s) / 2147483648.0)
		case FormatFloat32:
			scalars[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[off : off+4]))
		default:
			scalars[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[off : off+4]))
		}
	}

	if channels == 1 {
		return scalars
	}
	if channels == 2 {
		return StereoToMonoFloat32(scalars)
	}
	// General N-channel downmix: take first channel or average
	frames := totalScalars / int(channels)
	out := make([]float32, frames)
	for f := 0; f < frames; f++ {
		var sum float32
		for c := 0; c < int(channels); c++ {
			sum += scalars[f*int(channels)+c]
		}
		out[f] = sum / float32(channels)
	}
	return out
}

// RMSdBFS computes the RMS level of samples in dBFS (clamped at -96.0 dBFS for silence).
func RMSdBFS(samples []float32) float64 {
	if len(samples) == 0 {
		return -96.0
	}
	var sumSq float64
	for _, s := range samples {
		v := float64(s)
		sumSq += v * v
	}
	rms := math.Sqrt(sumSq / float64(len(samples)))
	if rms < 1e-5 {
		return -96.0
	}
	db := 20.0 * math.Log10(rms)
	if db < -96.0 {
		return -96.0
	}
	if db > 0.0 {
		return 0.0
	}
	return db
}
