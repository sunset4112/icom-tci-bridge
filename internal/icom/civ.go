package icom

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// CI-V address and frame delimiter constants.
const (
	CIVPreamble    byte = 0xFE
	CIVTerminator  byte = 0xFD
	CIVAck         byte = 0xFB
	CIVNak         byte = 0xFA
	ControllerAddr byte = 0xE0
	BroadcastAddr  byte = 0x00

	DefaultIC7300MK2Addr byte = 0xB6
	DefaultIC705Addr     byte = 0xA4
	DefaultIC9700Addr    byte = 0xA2
)

// CI-V operating mode codes.
const (
	ModeLSB  byte = 0x00
	ModeUSB  byte = 0x01
	ModeAM   byte = 0x02
	ModeCW   byte = 0x03
	ModeRTTY byte = 0x04
	ModeFM   byte = 0x05
	ModeWFM  byte = 0x06
	ModeCWR  byte = 0x07
)

// EncodeFreqBCD encodes a frequency in Hz (up to 9,999,999,999 Hz) into 5-byte LSB-first BCD.
func EncodeFreqBCD(hz uint64) [5]byte {
	var out [5]byte
	for i := 0; i < 5; i++ {
		low := byte(hz % 10)
		hz /= 10
		high := byte(hz % 10)
		hz /= 10
		out[i] = (high << 4) | low
	}
	return out
}

// DecodeFreqBCD decodes a 5-byte LSB-first BCD frequency into Hz.
func DecodeFreqBCD(b []byte) (uint64, error) {
	if len(b) < 5 {
		return 0, errors.New("frequency BCD must be at least 5 bytes")
	}
	var hz uint64
	var mult uint64 = 1
	for i := 0; i < 5; i++ {
		low := b[i] & 0x0F
		high := (b[i] >> 4) & 0x0F
		if low > 9 || high > 9 {
			return 0, fmt.Errorf("invalid BCD byte 0x%02X", b[i])
		}
		hz += uint64(low) * mult
		mult *= 10
		hz += uint64(high) * mult
		mult *= 10
	}
	return hz, nil
}

// EncodeLevelBCD encodes an integer level 0..255 into 2-byte big-endian BCD (0000..0255).
func EncodeLevelBCD(val int) [2]byte {
	if val < 0 {
		val = 0
	} else if val > 255 {
		val = 255
	}
	hundreds := byte(val / 100)
	tens := byte((val / 10) % 10)
	ones := byte(val % 10)
	return [2]byte{hundreds, (tens << 4) | ones}
}

// DecodeLevelBCD decodes a 2-byte big-endian BCD level (0000..0255) into an integer.
func DecodeLevelBCD(b []byte) (int, error) {
	if len(b) < 2 {
		return 0, errors.New("level BCD must be 2 bytes")
	}
	d3 := (b[0] >> 4) & 0x0F
	d2 := b[0] & 0x0F
	d1 := (b[1] >> 4) & 0x0F
	d0 := b[1] & 0x0F
	if d3 > 9 || d2 > 9 || d1 > 9 || d0 > 9 {
		return 0, fmt.Errorf("invalid level BCD %02X %02X", b[0], b[1])
	}
	return int(d3)*1000 + int(d2)*100 + int(d1)*10 + int(d0), nil
}

// BuildCIVFrame constructs a CI-V frame: FE FE <to> <from> <cmd> <data...> FD.
func BuildCIVFrame(to, from, cmd byte, data ...byte) []byte {
	frame := make([]byte, 0, 6+len(data))
	frame = append(frame, CIVPreamble, CIVPreamble, to, from, cmd)
	frame = append(frame, data...)
	frame = append(frame, CIVTerminator)
	return frame
}

// ExtractCIVFrames scans buf for complete CI-V frames delimited by FE FE ... FD.
// Returns complete frames and any trailing incomplete bytes.
func ExtractCIVFrames(buf []byte) ([][]byte, []byte) {
	var frames [][]byte
	i := 0
	for i < len(buf) {
		// Find preamble 0xFE 0xFE
		start := -1
		for j := i; j+1 < len(buf); j++ {
			if buf[j] == CIVPreamble && buf[j+1] == CIVPreamble {
				start = j
				break
			}
		}
		if start < 0 {
			// Keep trailing single 0xFE if present
			if len(buf) > 0 && buf[len(buf)-1] == CIVPreamble {
				return frames, []byte{CIVPreamble}
			}
			return frames, nil
		}
		// Skip consecutive 0xFE bytes beyond the two-byte preamble if any
		end := -1
		for k := start + 2; k < len(buf); k++ {
			if buf[k] == CIVTerminator {
				end = k
				break
			}
		}
		if end < 0 {
			rem := make([]byte, len(buf)-start)
			copy(rem, buf[start:])
			return frames, rem
		}
		frame := make([]byte, end-start+1)
		copy(frame, buf[start:end+1])
		frames = append(frames, frame)
		i = end + 1
	}
	return frames, nil
}

// ICOMModeToTCI converts an ICOM CI-V mode byte and DATA flag into a TCI modulation string.
func ICOMModeToTCI(mode byte, dataMode bool) string {
	switch mode {
	case ModeLSB:
		if dataMode {
			return "DIGL"
		}
		return "LSB"
	case ModeUSB:
		if dataMode {
			return "DIGU"
		}
		return "USB"
	case ModeAM:
		return "AM"
	case ModeCW, ModeCWR:
		return "CW"
	case ModeRTTY:
		return "RTTY"
	case ModeFM:
		if dataMode {
			return "NFM"
		}
		return "NFM"
	case ModeWFM:
		return "WFM"
	default:
		return "USB"
	}
}

// TCIModeToICOM converts a TCI modulation string into an ICOM CI-V mode byte and DATA flag.
func TCIModeToICOM(tciMode string) (mode byte, dataMode bool, ok bool) {
	switch strings.ToUpper(strings.TrimSpace(tciMode)) {
	case "LSB":
		return ModeLSB, false, true
	case "DIGL", "PKTLSB":
		return ModeLSB, true, true
	case "USB":
		return ModeUSB, false, true
	case "DIGU", "PKTUSB":
		return ModeUSB, true, true
	case "AM":
		return ModeAM, false, true
	case "CW":
		return ModeCW, false, true
	case "RTTY":
		return ModeRTTY, false, true
	case "NFM", "FM":
		return ModeFM, false, true
	case "WFM":
		return ModeWFM, false, true
	default:
		return ModeUSB, false, false
	}
}

// SMeterToDBm converts an ICOM CI-V 0x15 0x02 S-meter raw value (0..241) to approximate dBm (-127..-13).
// On Icom radios: 0 = S0 (-127 dBm), 120 = S9 (-73 dBm), 241 = S9+60dB (-13 dBm).
func SMeterToDBm(raw int) int {
	if raw <= 0 {
		return -127
	}
	if raw >= 241 {
		return -13
	}
	if raw <= 120 {
		// 0..120 maps linearly to -127..-73 (54 dB span)
		return int(math.Round(-127.0 + (float64(raw)/120.0)*54.0))
	}
	// 120..241 maps linearly to -73..-13 (60 dB span)
	return int(math.Round(-73.0 + (float64(raw-120)/121.0)*60.0))
}

// PercentToCIVLevel converts 0..100% into 0..255 ICOM CI-V level.
func PercentToCIVLevel(pct int) int {
	if pct <= 0 {
		return 0
	}
	if pct >= 100 {
		return 255
	}
	return int(math.Round(float64(pct) * 255.0 / 100.0))
}

// CIVLevelToPercent converts 0..255 ICOM CI-V level into 0..100%.
func CIVLevelToPercent(val int) int {
	if val <= 0 {
		return 0
	}
	if val >= 255 {
		return 100
	}
	return int(math.Round(float64(val) * 100.0 / 255.0))
}

// PoMeterToPercent converts an ICOM CI-V 0x15 0x11 Po meter raw value (0..212+) to 0..100%.
// Standard ICOM calibration: 0 = 0%, 143 = 50%, 212 = 100%.
func PoMeterToPercent(raw int) float64 {
	if raw <= 0 {
		return 0.0
	}
	if raw <= 143 {
		return (float64(raw) / 143.0) * 50.0
	}
	if raw <= 212 {
		return 50.0 + (float64(raw-143)/69.0)*50.0
	}
	return 100.0
}

// MaxPowerWatts returns the nominal maximum RF output power in Watts for a transceiver model and frequency.
func MaxPowerWatts(model string, vfoHz uint64) float64 {
	switch strings.ToUpper(strings.TrimSpace(model)) {
	case "IC-705":
		return 10.0
	case "IC-9700":
		if vfoHz >= 1000000000 {
			return 10.0 // 23cm
		}
		if vfoHz >= 400000000 {
			return 75.0 // 70cm
		}
		return 100.0 // 2m
	case "IC-7300MK2":
		return 100.0
	default:
		return 100.0
	}
}

// SWRMeterToRatio converts an ICOM CI-V 0x15 0x12 SWR meter raw value (0..255) to SWR ratio (1.0..9.9).
// Standard ICOM calibration: 0 = 1.0, 48 = 1.5, 80 = 2.0, 120 = 3.0.
func SWRMeterToRatio(raw int) float64 {
	if raw <= 0 {
		return 1.0
	}
	if raw <= 48 {
		return 1.0 + (float64(raw)/48.0)*0.5
	}
	if raw <= 80 {
		return 1.5 + (float64(raw-48)/32.0)*0.5
	}
	if raw <= 120 {
		return 2.0 + (float64(raw-80)/40.0)*1.0
	}
	v := 3.0 + (float64(raw-120)/135.0)*7.0
	if v > 9.9 {
		return 9.9
	}
	return v
}
