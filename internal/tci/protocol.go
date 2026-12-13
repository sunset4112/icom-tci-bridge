package tci

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// TCI StreamHeader size and stream types.
const (
	StreamHeaderSize = 64

	StreamIQ       uint32 = 0
	StreamRXAudio  uint32 = 1
	StreamTXAudio  uint32 = 2
	StreamTXChrono uint32 = 3
	StreamLineOut  uint32 = 4
)

// TCI sample formats matching audio.Format*.
const (
	SampleInt16   uint32 = 0
	SampleInt24   uint32 = 1
	SampleInt32   uint32 = 2
	SampleFloat32 uint32 = 3
)

// StreamHeader is the 64-byte little-endian binary header for TCI audio/IQ frames.
type StreamHeader struct {
	Receiver   uint32
	SampleRate uint32
	Format     uint32
	Codec      uint32
	CRC        uint32
	Length     uint32
	Type       uint32
	Channels   uint32
	Count      uint32
	Reserved   [7]uint32
}

// Marshal encodes StreamHeader into a 64-byte slice.
func (h StreamHeader) Marshal() []byte {
	buf := make([]byte, StreamHeaderSize)
	h.MarshalInto(buf)
	return buf
}

// MarshalInto encodes StreamHeader into the first 64 bytes of dst.
func (h StreamHeader) MarshalInto(dst []byte) {
	binary.LittleEndian.PutUint32(dst[0:4], h.Receiver)
	binary.LittleEndian.PutUint32(dst[4:8], h.SampleRate)
	binary.LittleEndian.PutUint32(dst[8:12], h.Format)
	binary.LittleEndian.PutUint32(dst[12:16], h.Codec)
	binary.LittleEndian.PutUint32(dst[16:20], h.CRC)
	binary.LittleEndian.PutUint32(dst[20:24], h.Length)
	binary.LittleEndian.PutUint32(dst[24:28], h.Type)
	binary.LittleEndian.PutUint32(dst[28:32], h.Channels)
	binary.LittleEndian.PutUint32(dst[32:36], h.Count)
	for i := 0; i < 7; i++ {
		binary.LittleEndian.PutUint32(dst[36+i*4:40+i*4], h.Reserved[i])
	}
}

// ParseStreamHeader decodes a 64-byte binary TCI stream header.
func ParseStreamHeader(data []byte) (StreamHeader, error) {
	if len(data) < StreamHeaderSize {
		return StreamHeader{}, errors.New("tci stream frame shorter than 64 bytes")
	}
	var h StreamHeader
	h.Receiver = binary.LittleEndian.Uint32(data[0:4])
	h.SampleRate = binary.LittleEndian.Uint32(data[4:8])
	h.Format = binary.LittleEndian.Uint32(data[8:12])
	h.Codec = binary.LittleEndian.Uint32(data[12:16])
	h.CRC = binary.LittleEndian.Uint32(data[16:20])
	h.Length = binary.LittleEndian.Uint32(data[20:24])
	h.Type = binary.LittleEndian.Uint32(data[24:28])
	h.Channels = binary.LittleEndian.Uint32(data[28:32])
	h.Count = binary.LittleEndian.Uint32(data[32:36])
	for i := 0; i < 7; i++ {
		h.Reserved[i] = binary.LittleEndian.Uint32(data[36+i*4 : 40+i*4])
	}
	return h, nil
}

// Command represents a parsed semicolon-delimited TCI text command.
type Command struct {
	Name string
	Args []string
	Raw  string
}

// ParseCommands parses one or more semicolon-delimited TCI commands from a text message.
func ParseCommands(msg string) []Command {
	parts := strings.Split(msg, ";")
	cmds := make([]Command, 0, len(parts))
	for _, raw := range parts {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		colon := strings.IndexByte(raw, ':')
		if colon < 0 {
			cmds = append(cmds, Command{
				Name: strings.ToLower(raw),
				Raw:  raw + ";",
			})
			continue
		}
		name := strings.ToLower(strings.TrimSpace(raw[:colon]))
		argStr := raw[colon+1:]
		var args []string
		if argStr != "" {
			rawArgs := strings.Split(argStr, ",")
			args = make([]string, len(rawArgs))
			for i, a := range rawArgs {
				args[i] = strings.TrimSpace(a)
			}
		}
		cmds = append(cmds, Command{
			Name: name,
			Args: args,
			Raw:  raw + ";",
		})
	}
	return cmds
}

// SampleFormatName returns the TCI string name for a sample format code.
func SampleFormatName(f uint32) string {
	switch f {
	case SampleInt16:
		return "int16"
	case SampleInt24:
		return "int24"
	case SampleInt32:
		return "int32"
	case SampleFloat32:
		return "float32"
	default:
		return "float32"
	}
}

// ParseSampleFormat parses a TCI sample format string ("int16", "int24", "int32", "float32").
func ParseSampleFormat(s string) (uint32, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "int16":
		return SampleInt16, nil
	case "int24":
		return SampleInt24, nil
	case "int32":
		return SampleInt32, nil
	case "float32":
		return SampleFloat32, nil
	default:
		return SampleFloat32, fmt.Errorf("unsupported sample format %q", s)
	}
}
