package icom

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// ICOM LAN UDP transport header size and control packet types.
const (
	HeaderSize = 16

	PktData       uint16 = 0x0000
	PktRetransmit uint16 = 0x0001
	PktAYT        uint16 = 0x0003
	PktIAH        uint16 = 0x0004
	PktDisconnect uint16 = 0x0005
	PktAYR        uint16 = 0x0006 // Are You Ready / I Am Ready
	PktPing       uint16 = 0x0007
)

// Packet length tags for Control channel messages.
const (
	LenControlIdle  = 0x10 // 16
	LenPing         = 0x15 // 21
	LenOpenClose    = 0x16 // 22
	LenToken        = 0x40 // 64
	LenStatus       = 0x50 // 80
	LenLoginReply   = 0x60 // 96
	LenLogin        = 0x80 // 128
	LenConnInfo     = 0x90 // 144
	LenCapabilities = 0xA8 // 168 (minimum for 1 radio entry: 0x42 + 0x66)
)

// Token request types (byte 21 of 0x40 TokenPacket).
const (
	TokenRemove byte = 0x01
	TokenAck    byte = 0x02
	TokenRenew  byte = 0x05
)

// Audio codec flags in ConnInfoPacket.
const (
	CodecULaw1ch   byte = 0x01
	CodecPCM8_1ch  byte = 0x02
	CodecPCM16_1ch byte = 0x04
	CodecPCM8_2ch  byte = 0x08
	CodecPCM16_2ch byte = 0x10
	CodecULaw2ch   byte = 0x20
)

// Header is the 16-byte common ICOM UDP header.
type Header struct {
	Length uint32
	Type   uint16
	Seq    uint16
	SentID uint32
	RcvdID uint32
}

// WriteHeader encodes h into the first 16 bytes of buf.
func WriteHeader(buf []byte, h Header) {
	binary.LittleEndian.PutUint32(buf[0:4], h.Length)
	binary.LittleEndian.PutUint16(buf[4:6], h.Type)
	binary.LittleEndian.PutUint16(buf[6:8], h.Seq)
	binary.LittleEndian.PutUint32(buf[8:12], h.SentID)
	binary.LittleEndian.PutUint32(buf[12:16], h.RcvdID)
}

// ParseHeader decodes the 16-byte common ICOM UDP header from buf.
func ParseHeader(buf []byte) (Header, error) {
	if len(buf) < HeaderSize {
		return Header{}, errors.New("icom packet shorter than 16 bytes")
	}
	return Header{
		Length: binary.LittleEndian.Uint32(buf[0:4]),
		Type:   binary.LittleEndian.Uint16(buf[4:6]),
		Seq:    binary.LittleEndian.Uint16(buf[6:8]),
		SentID: binary.LittleEndian.Uint32(buf[8:12]),
		RcvdID: binary.LittleEndian.Uint32(buf[12:16]),
	}, nil
}

// BuildControlPacket creates a 16-byte control packet (AYT, IAH, AYR, Disconnect, Idle).
func BuildControlPacket(pktType uint16, seq uint16, sentID, rcvdID uint32) []byte {
	buf := make([]byte, HeaderSize)
	WriteHeader(buf, Header{
		Length: HeaderSize,
		Type:   pktType,
		Seq:    seq,
		SentID: sentID,
		RcvdID: rcvdID,
	})
	return buf
}

// BuildPingPacket creates a 21-byte (0x15) ping request or reply packet.
func BuildPingPacket(seq uint16, sentID, rcvdID uint32, reply bool, timeMs uint32) []byte {
	buf := make([]byte, LenPing)
	WriteHeader(buf, Header{
		Length: LenPing,
		Type:   PktPing,
		Seq:    seq,
		SentID: sentID,
		RcvdID: rcvdID,
	})
	if reply {
		buf[16] = 1
	} else {
		buf[16] = 0
	}
	binary.LittleEndian.PutUint32(buf[17:21], timeMs)
	return buf
}

// ParsePingPacket parses a 21-byte ping packet.
func ParsePingPacket(buf []byte) (reply bool, timeMs uint32, err error) {
	if len(buf) < LenPing {
		return false, 0, errors.New("ping packet too short")
	}
	return buf[16] != 0, binary.LittleEndian.Uint32(buf[17:21]), nil
}

// BuildLoginPacket creates a 128-byte (0x80) login packet.
func BuildLoginPacket(seq uint16, sentID, rcvdID uint32, innerSeq uint16, tokReq [2]byte, user, pass, clientName string) []byte {
	buf := make([]byte, LenLogin)
	WriteHeader(buf, Header{
		Length: LenLogin,
		Type:   PktData,
		Seq:    seq,
		SentID: sentID,
		RcvdID: rcvdID,
	})
	binary.BigEndian.PutUint32(buf[16:20], 0x00000070)
	buf[20] = 0x01
	buf[21] = 0x00
	binary.BigEndian.PutUint16(buf[22:24], innerSeq)
	copy(buf[26:28], tokReq[:])
	// buf[28:32] token = 0

	encUser := EncodePasscode(user)
	encPass := EncodePasscode(pass)
	copy(buf[64:80], encUser[:])
	copy(buf[80:96], encPass[:])

	if clientName == "" {
		clientName = "icom-tci"
	}
	copyNullPadded(buf[96:112], clientName)
	return buf
}

// LoginResponse holds fields parsed from a 96-byte (0x60) login response packet.
type LoginResponse struct {
	TokRequest [2]byte
	Token      [4]byte
	ErrorCode  uint32
	Connection string
}

// ParseLoginResponse parses a 96-byte (0x60) login response packet.
func ParseLoginResponse(buf []byte) (LoginResponse, error) {
	if len(buf) < LenLoginReply {
		return LoginResponse{}, fmt.Errorf("login reply too short: %d", len(buf))
	}
	var resp LoginResponse
	copy(resp.TokRequest[:], buf[26:28])
	copy(resp.Token[:], buf[28:32])
	resp.ErrorCode = binary.LittleEndian.Uint32(buf[48:52])
	resp.Connection = trimNullString(buf[64:80])
	return resp, nil
}

// BuildTokenPacket creates a 64-byte (0x40) token ack/renew/remove packet.
func BuildTokenPacket(seq uint16, sentID, rcvdID uint32, reqType byte, innerSeq uint16, tokReq [2]byte, token [4]byte) []byte {
	buf := make([]byte, LenToken)
	WriteHeader(buf, Header{
		Length: LenToken,
		Type:   PktData,
		Seq:    seq,
		SentID: sentID,
		RcvdID: rcvdID,
	})
	binary.BigEndian.PutUint32(buf[16:20], 0x00000030)
	buf[20] = 0x01
	buf[21] = reqType
	binary.BigEndian.PutUint16(buf[22:24], innerSeq)
	copy(buf[26:28], tokReq[:])
	copy(buf[28:32], token[:])
	if reqType == TokenAck || reqType == TokenRenew {
		binary.BigEndian.PutUint32(buf[36:40], 0x00000007)
	}
	return buf
}

// RadioInfo describes a radio discovered in a Capabilities (0xA8+) or radio ConnInfo (0x90) packet.
type RadioInfo struct {
	GUID    [16]byte
	Name    string
	CIVAddr byte
	HasCIV  bool
}

// ParseCapabilities parses a capabilities packet (len >= 168) sent by the radio.
func ParseCapabilities(buf []byte) ([]RadioInfo, error) {
	if len(buf) < LenCapabilities {
		return nil, fmt.Errorf("capabilities packet too short: %d", len(buf))
	}
	numRadios := int(binary.BigEndian.Uint16(buf[0x40:0x42]))
	if numRadios <= 0 {
		numRadios = 1
	}
	const entrySize = 0x66
	const startOff = 0x42
	var radios []RadioInfo
	for i := 0; i < numRadios; i++ {
		off := startOff + i*entrySize
		if off+entrySize > len(buf) {
			break
		}
		var info RadioInfo
		copy(info.GUID[:], buf[off:off+16])
		info.Name = trimNullString(buf[off+0x10 : off+0x30])
		civ := buf[off+0x52]
		if civ != 0 && civ != 0xFF {
			info.CIVAddr = civ
			info.HasCIV = true
		}
		radios = append(radios, info)
	}
	if len(radios) == 0 {
		return nil, errors.New("no radio entries in capabilities packet")
	}
	return radios, nil
}

// ParseRadioConnInfo parses a radio-sent 0x90 ConnInfo packet as a fallback source for GUID and name.
func ParseRadioConnInfo(buf []byte) (RadioInfo, error) {
	if len(buf) < LenConnInfo {
		return RadioInfo{}, fmt.Errorf("radio conninfo packet too short: %d", len(buf))
	}
	var info RadioInfo
	copy(info.GUID[:], buf[0x20:0x30])
	info.Name = trimNullString(buf[0x40:0x60])
	return info, nil
}

// ConnInfoParams configures the client-sent 144-byte (0x90) ConnInfo packet.
type ConnInfoParams struct {
	Seq            uint16
	SentID         uint32
	RcvdID         uint32
	InnerSeq       uint16
	TokRequest     [2]byte
	Token          [4]byte
	RadioGUID      [16]byte
	RadioName      string
	Username       string
	RXEnable       bool
	TXEnable       bool
	RXCodec        byte
	TXCodec        byte
	RXSampleRate   uint32
	TXSampleRate   uint32
	LocalCIVPort   uint32
	LocalAudioPort uint32
	TXBufferMs     uint32
}

// BuildConnInfoPacket creates a 144-byte (0x90) client ConnInfo packet.
func BuildConnInfoPacket(p ConnInfoParams) []byte {
	buf := make([]byte, LenConnInfo)
	WriteHeader(buf, Header{
		Length: LenConnInfo,
		Type:   PktData,
		Seq:    p.Seq,
		SentID: p.SentID,
		RcvdID: p.RcvdID,
	})
	binary.BigEndian.PutUint32(buf[16:20], 0x00000080)
	buf[20] = 0x01
	buf[21] = 0x03
	binary.BigEndian.PutUint16(buf[22:24], p.InnerSeq)
	copy(buf[26:28], p.TokRequest[:])
	copy(buf[28:32], p.Token[:])
	copy(buf[32:48], p.RadioGUID[:])
	copyNullPadded(buf[64:96], p.RadioName)

	encUser := EncodePasscode(p.Username)
	copy(buf[96:112], encUser[:])

	if p.RXEnable {
		buf[112] = 1
	}
	if p.TXEnable {
		buf[113] = 1
	}
	buf[114] = p.RXCodec
	buf[115] = p.TXCodec
	binary.BigEndian.PutUint32(buf[116:120], p.RXSampleRate)
	binary.BigEndian.PutUint32(buf[120:124], p.TXSampleRate)
	binary.BigEndian.PutUint32(buf[124:128], p.LocalCIVPort)
	binary.BigEndian.PutUint32(buf[128:132], p.LocalAudioPort)
	binary.BigEndian.PutUint32(buf[132:136], p.TXBufferMs)
	buf[136] = 1 // convert flag
	return buf
}

// StatusResponse holds fields parsed from an 80-byte (0x50) status packet.
type StatusResponse struct {
	ErrorCode uint32
	CIVPort   uint16
	AudioPort uint16
}

// ParseStatusPacket parses an 80-byte (0x50) status packet.
func ParseStatusPacket(buf []byte) (StatusResponse, error) {
	if len(buf) < LenStatus {
		return StatusResponse{}, fmt.Errorf("status packet too short: %d", len(buf))
	}
	return StatusResponse{
		ErrorCode: binary.LittleEndian.Uint32(buf[48:52]),
		CIVPort:   binary.BigEndian.Uint16(buf[66:68]),
		AudioPort: binary.BigEndian.Uint16(buf[70:72]),
	}, nil
}

// BuildOpenClosePacket creates a 22-byte (0x16) CI-V serial stream open/close packet.
func BuildOpenClosePacket(seq uint16, sentID, rcvdID uint32, sendSeq uint16, open bool) []byte {
	buf := make([]byte, LenOpenClose)
	WriteHeader(buf, Header{
		Length: LenOpenClose,
		Type:   PktData,
		Seq:    seq,
		SentID: sentID,
		RcvdID: rcvdID,
	})
	buf[16] = 0xC0
	binary.LittleEndian.PutUint16(buf[17:19], 0x0001)
	binary.BigEndian.PutUint16(buf[19:21], sendSeq)
	if open {
		buf[21] = 0x04
	} else {
		buf[21] = 0x00
	}
	return buf
}

// BuildCIVDataPacket wraps raw CI-V frame bytes inside a port-50002 UDP packet.
func BuildCIVDataPacket(seq uint16, sentID, rcvdID uint32, sendSeq uint16, civ []byte) []byte {
	totalLen := 21 + len(civ)
	buf := make([]byte, totalLen)
	WriteHeader(buf, Header{
		Length: uint32(totalLen),
		Type:   PktData,
		Seq:    seq,
		SentID: sentID,
		RcvdID: rcvdID,
	})
	buf[16] = 0xC1
	binary.LittleEndian.PutUint16(buf[17:19], uint16(len(civ)))
	binary.BigEndian.PutUint16(buf[19:21], sendSeq)
	copy(buf[21:], civ)
	return buf
}

// ParseCIVDataPacket extracts the raw CI-V payload from a port-50002 data packet.
func ParseCIVDataPacket(buf []byte) ([]byte, uint16, bool) {
	if len(buf) < 22 || buf[16] != 0xC1 {
		return nil, 0, false
	}
	dataLen := int(binary.LittleEndian.Uint16(buf[17:19]))
	sendSeq := binary.BigEndian.Uint16(buf[19:21])
	if 21+dataLen > len(buf) {
		// Fall back to remaining bytes if dataLen exceeds buffer
		return buf[21:], sendSeq, true
	}
	return buf[21 : 21+dataLen], sendSeq, true
}

// BuildAudioPacket wraps PCM audio bytes inside a port-50003 UDP audio packet.
func BuildAudioPacket(seq uint16, sentID, rcvdID uint32, sendSeq uint16, pcm []byte) []byte {
	totalLen := 24 + len(pcm)
	buf := make([]byte, totalLen)
	WriteHeader(buf, Header{
		Length: uint32(totalLen),
		Type:   PktData,
		Seq:    seq,
		SentID: sentID,
		RcvdID: rcvdID,
	})
	binary.LittleEndian.PutUint16(buf[16:18], 0x0080)
	binary.BigEndian.PutUint16(buf[18:20], sendSeq)
	binary.LittleEndian.PutUint16(buf[20:22], 0x0000)
	binary.BigEndian.PutUint16(buf[22:24], uint16(len(pcm)))
	copy(buf[24:], pcm)
	return buf
}

// ParseAudioPacket extracts PCM audio bytes from a port-50003 UDP audio packet.
func ParseAudioPacket(buf []byte) ([]byte, uint16, bool) {
	if len(buf) <= 24 {
		return nil, 0, false
	}
	ident := binary.LittleEndian.Uint16(buf[16:18])
	if ident != 0x0080 && buf[16] != 0x00 {
		// Some firmware variants use ident 0x0080; allow if datalen matches buffer
	}
	sendSeq := binary.BigEndian.Uint16(buf[18:20])
	dataLen := int(binary.BigEndian.Uint16(buf[22:24]))
	if dataLen <= 0 || 24+dataLen > len(buf) {
		return nil, 0, false
	}
	return buf[24 : 24+dataLen], sendSeq, true
}

func copyNullPadded(dst []byte, s string) {
	for i := range dst {
		dst[i] = 0
	}
	copy(dst, []byte(s))
}

func trimNullString(b []byte) string {
	if idx := bytes.IndexByte(b, 0); idx >= 0 {
		b = b[:idx]
	}
	return strings.TrimSpace(string(b))
}
