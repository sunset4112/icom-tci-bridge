package ws

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// WebSocket opcodes (RFC 6455).
const (
	OpContinuation byte = 0x0
	OpText         byte = 0x1
	OpBinary       byte = 0x2
	OpClose        byte = 0x8
	OpPing         byte = 0x9
	OpPong         byte = 0xA
)

// Conn represents an upgraded RFC 6455 WebSocket connection.
type Conn struct {
	netConn  net.Conn
	br       *bufio.Reader
	isServer bool

	writeMu sync.Mutex
	closed  atomic.Bool
}

// Upgrade upgrades an HTTP request to an RFC 6455 WebSocket connection.
func Upgrade(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	if !headersContainToken(r.Header.Values("Connection"), "upgrade") ||
		!headersContainToken(r.Header.Values("Upgrade"), "websocket") {
		http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
		return nil, errors.New("missing websocket upgrade headers")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key")
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return nil, errors.New("http.Hijacker not supported")
	}

	netConn, brw, err := hijacker.Hijack()
	if err != nil {
		return nil, fmt.Errorf("hijack failed: %w", err)
	}

	accept := computeAcceptKey(key)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"

	if _, err := netConn.Write([]byte(resp)); err != nil {
		_ = netConn.Close()
		return nil, fmt.Errorf("write handshake: %w", err)
	}

	return &Conn{
		netConn:  netConn,
		br:       brw.Reader,
		isServer: true,
	}, nil
}

// Dial connects as an RFC 6455 WebSocket client to a ws://host:port/path URL (useful for testing and probing).
func Dial(hostPort string, path string) (*Conn, error) {
	if path == "" {
		path = "/"
	}
	netConn, err := net.Dial("tcp", hostPort)
	if err != nil {
		return nil, err
	}

	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, hostPort, key)
	if _, err := netConn.Write([]byte(req)); err != nil {
		_ = netConn.Close()
		return nil, err
	}

	br := bufio.NewReader(netConn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		_ = netConn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = netConn.Close()
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	expected := computeAcceptKey(key)
	if strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")) != expected {
		_ = netConn.Close()
		return nil, errors.New("invalid Sec-WebSocket-Accept")
	}

	return &Conn{
		netConn:  netConn,
		br:       br,
		isServer: false,
	}, nil
}

// RemoteAddr returns the remote network address of the connection.
func (c *Conn) RemoteAddr() net.Addr {
	return c.netConn.RemoteAddr()
}

// ReadMessage reads a complete WebSocket message (handling fragmented frames and control frames).
// Returns OpText or OpBinary and the reassembled payload.
func (c *Conn) ReadMessage() (byte, []byte, error) {
	var msgOp byte
	var msgBuf []byte

	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}

		switch op {
		case OpPing:
			_ = c.writeFrame(OpPong, payload)
			continue
		case OpPong:
			continue
		case OpClose:
			_ = c.writeFrame(OpClose, nil)
			_ = c.Close()
			return OpClose, nil, io.EOF
		case OpText, OpBinary:
			if fin && len(msgBuf) == 0 {
				return op, payload, nil
			}
			msgOp = op
			msgBuf = append(msgBuf, payload...)
			if fin {
				return msgOp, msgBuf, nil
			}
		case OpContinuation:
			if msgOp == 0 {
				return 0, nil, errors.New("unexpected continuation frame")
			}
			msgBuf = append(msgBuf, payload...)
			if fin {
				return msgOp, msgBuf, nil
			}
		default:
			return 0, nil, fmt.Errorf("unsupported websocket opcode 0x%X", op)
		}
	}
}

// WriteText sends a text WebSocket frame.
func (c *Conn) WriteText(payload []byte) error {
	return c.writeFrame(OpText, payload)
}

// WriteBinary sends a binary WebSocket frame.
func (c *Conn) WriteBinary(payload []byte) error {
	return c.writeFrame(OpBinary, payload)
}

// WritePing sends a ping control frame.
func (c *Conn) WritePing() error {
	return c.writeFrame(OpPing, nil)
}

// Close closes the underlying socket.
func (c *Conn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	return c.netConn.Close()
}

func (c *Conn) readFrame() (bool, byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin := (hdr[0] & 0x80) != 0
	op := hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	plen := uint64(hdr[1] & 0x7F)

	switch plen {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		plen = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		plen = binary.BigEndian.Uint64(ext[:])
	}

	if plen > 16*1024*1024 {
		return false, 0, nil, fmt.Errorf("websocket frame too large: %d", plen)
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}

	payload := make([]byte, plen)
	if plen > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
	}
	return fin, op, payload, nil
}

func (c *Conn) writeFrame(op byte, payload []byte) error {
	if c.closed.Load() {
		return net.ErrClosed
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if c.closed.Load() {
		return net.ErrClosed
	}

	plen := len(payload)
	var hdr [14]byte
	hdr[0] = 0x80 | (op & 0x0F)
	hdrLen := 2

	maskBit := byte(0)
	if !c.isServer {
		maskBit = 0x80
	}

	switch {
	case plen <= 125:
		hdr[1] = maskBit | byte(plen)
	case plen <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(plen))
		hdrLen = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(plen))
		hdrLen = 10
	}

	if c.isServer {
		totalLen := hdrLen + plen
		if totalLen <= 4096 {
			var frame [4096]byte
			copy(frame[:hdrLen], hdr[:hdrLen])
			copy(frame[hdrLen:totalLen], payload)
			_, err := c.netConn.Write(frame[:totalLen])
			return err
		}
		frame := make([]byte, totalLen)
		copy(frame[:hdrLen], hdr[:hdrLen])
		copy(frame[hdrLen:], payload)
		_, err := c.netConn.Write(frame)
		return err
	}

	// Client frames must be masked per RFC 6455
	var maskKey [4]byte
	_, _ = rand.Read(maskKey[:])
	copy(hdr[hdrLen:hdrLen+4], maskKey[:])
	hdrLen += 4

	frame := make([]byte, hdrLen+plen)
	copy(frame[:hdrLen], hdr[:hdrLen])
	for i := 0; i < plen; i++ {
		frame[hdrLen+i] = payload[i] ^ maskKey[i%4]
	}
	_, err := c.netConn.Write(frame)
	return err
}

func computeAcceptKey(key string) string {
	h := sha1.New()
	_, _ = h.Write([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func headersContainToken(values []string, token string) bool {
	for _, headerVal := range values {
		for _, part := range strings.Split(headerVal, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}
