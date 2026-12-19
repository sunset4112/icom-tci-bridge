package icom

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultRecvTimeout is the maximum time a stream may receive no packets from
// the radio after handshake completion before being considered disconnected.
const DefaultRecvTimeout = 5 * time.Second

// UDPStream manages one ICOM LAN UDP channel (Control, CI-V, or Audio),
// handling ephemeral local port binding, handshake (AYT/IAH/AYR/IAR),
// ping/idle keep-alives, tracked sequence caching, and retransmit requests.
type UDPStream struct {
	name   string
	conn   *net.UDPConn
	remote *net.UDPAddr

	localID  uint32
	remoteID atomic.Uint32

	seqMu         sync.Mutex
	nextSeq       uint16
	sentCache     [1024]cachedPkt
	writeMu       sync.Mutex
	lastSentAt    atomic.Int64 // unix nano
	lastRecvAt    atomic.Int64 // unix nano
	recvTimeout   atomic.Int64 // time.Duration in ns
	handshakeDone atomic.Bool
	writeErrCount atomic.Int32

	onPacket func(pkt []byte)
	onError  func(err error)
	errOnce  sync.Once

	handshakeMu sync.Mutex
	gotIAH      chan struct{}
	gotIAR      chan struct{}
	iahOnce     sync.Once
	iarOnce     sync.Once

	closed atomic.Bool
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type cachedPkt struct {
	seq  uint16
	data []byte
}

// NewUDPStream binds an ephemeral local UDP socket (port :0) matching the address family of remoteHost.
func NewUDPStream(name string, remoteHost string) (*UDPStream, error) {
	network := "udp4"
	ip := net.ParseIP(remoteHost)
	if ip != nil && ip.To4() == nil {
		network = "udp6"
	} else if ip == nil {
		// Resolve hostname to detect IPv4 vs IPv6
		if ips, err := net.LookupIP(remoteHost); err == nil && len(ips) > 0 {
			if ips[0].To4() == nil {
				network = "udp6"
			}
		}
	}

	conn, err := net.ListenUDP(network, &net.UDPAddr{Port: 0})
	if err != nil {
		return nil, fmt.Errorf("%s bind udp: %w", name, err)
	}

	var randBytes [4]byte
	_, _ = rand.Read(randBytes[:])
	localID := binary.LittleEndian.Uint32(randBytes[:])
	if localID == 0 {
		localID = 0x12345678
	}

	s := &UDPStream{
		name:    name,
		conn:    conn,
		localID: localID,
		nextSeq: 1,
		gotIAH:  make(chan struct{}),
		gotIAR:  make(chan struct{}),
	}
	s.recvTimeout.Store(int64(DefaultRecvTimeout))
	return s, nil
}

// LocalPort returns the local ephemeral UDP port bound by this stream.
func (s *UDPStream) LocalPort() int {
	if s.conn == nil {
		return 0
	}
	if addr, ok := s.conn.LocalAddr().(*net.UDPAddr); ok {
		return addr.Port
	}
	return 0
}

// LocalID returns this client's session ID for this stream.
func (s *UDPStream) LocalID() uint32 { return s.localID }

// RemoteID returns the radio's session ID learned from IAH.
func (s *UDPStream) RemoteID() uint32 { return s.remoteID.Load() }

// SetHandlers registers packet and error callbacks before Start.
func (s *UDPStream) SetHandlers(onPacket func([]byte), onError func(error)) {
	s.onPacket = onPacket
	s.onError = onError
}

// SetRecvTimeout configures the post-handshake dead-peer receive timeout.
// A zero or negative value disables the watchdog.
func (s *UDPStream) SetRecvTimeout(d time.Duration) {
	s.recvTimeout.Store(int64(d))
}

func (s *UDPStream) reportError(err error) {
	s.errOnce.Do(func() {
		if s.onError != nil && !s.closed.Load() {
			s.onError(err)
		}
	})
}

// Start begins the background UDP receive loop and keep-alive loop for the given remote address.
func (s *UDPStream) Start(parent context.Context, remoteAddr *net.UDPAddr) {
	s.remote = remoteAddr
	s.lastRecvAt.Store(time.Now().UnixNano())
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel

	s.wg.Add(2)
	go s.readLoop(ctx)
	go s.keepAliveLoop(ctx)
}

// Handshake executes the AYT -> IAH -> AYR -> IAR handshake with retries until ctx expires.
func (s *UDPStream) Handshake(ctx context.Context) error {
	if s.remote == nil {
		return errors.New("udp stream remote address not set")
	}

	// Phase 1: Send AYT (0x03) until IAH (0x04) arrives
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	sendAYT := func() error {
		pkt := BuildControlPacket(PktAYT, 0, s.localID, 0)
		return s.writeRaw(pkt)
	}
	if err := sendAYT(); err != nil {
		return err
	}

waitIAH:
	for {
		select {
		case <-s.gotIAH:
			break waitIAH
		case <-ctx.Done():
			return fmt.Errorf("%s handshake AYT timeout: %w", s.name, ctx.Err())
		case <-ticker.C:
			if err := sendAYT(); err != nil {
				return err
			}
		}
	}

	// Phase 2: Send AYR (0x06) until IAR (0x06) arrives
	sendAYR := func() error {
		pkt := BuildControlPacket(PktAYR, 0, s.localID, s.remoteID.Load())
		return s.writeRaw(pkt)
	}
	if err := sendAYR(); err != nil {
		return err
	}

	for {
		select {
		case <-s.gotIAR:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("%s handshake AYR timeout: %w", s.name, ctx.Err())
		case <-ticker.C:
			if err := sendAYR(); err != nil {
				return err
			}
		}
	}
}

// SendTracked assigns the next tracked sequence number, caches the packet for retransmission, and sends it.
func (s *UDPStream) SendTracked(buildFn func(seq uint16, sentID, rcvdID uint32) []byte) error {
	s.seqMu.Lock()
	seq := s.nextSeq
	s.nextSeq++
	if s.nextSeq == 0 {
		s.nextSeq = 1
	}
	pkt := buildFn(seq, s.localID, s.remoteID.Load())
	// Store copy in 1024-slot retransmit ring
	cp := make([]byte, len(pkt))
	copy(cp, pkt)
	s.sentCache[seq%1024] = cachedPkt{seq: seq, data: cp}
	s.seqMu.Unlock()

	return s.writeRaw(pkt)
}

// SendUntracked sends an untracked packet (seq=0) directly.
func (s *UDPStream) SendUntracked(pkt []byte) error {
	return s.writeRaw(pkt)
}

func (s *UDPStream) writeRaw(pkt []byte) error {
	if s.closed.Load() || s.remote == nil {
		return net.ErrClosed
	}
	s.writeMu.Lock()
	_, err := s.conn.WriteToUDP(pkt, s.remote)
	s.writeMu.Unlock()
	if err == nil {
		s.lastSentAt.Store(time.Now().UnixNano())
	}
	return err
}

func (s *UDPStream) readLoop(ctx context.Context) {
	defer s.wg.Done()
	buf := make([]byte, 4096)
	for {
		if ctx.Err() != nil || s.closed.Load() {
			return
		}
		_ = s.conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, _, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				if s.handshakeDone.Load() && !s.closed.Load() {
					timeout := time.Duration(s.recvTimeout.Load())
					if timeout > 0 {
						last := s.lastRecvAt.Load()
						if last > 0 && time.Since(time.Unix(0, last)) > timeout {
							s.reportError(fmt.Errorf("%s stream timeout (no response from radio for %s)", s.name, timeout))
							return
						}
					}
				}
				continue
			}
			if s.closed.Load() || ctx.Err() != nil {
				return
			}
			s.reportError(err)
			return
		}
		if n < HeaderSize {
			continue
		}
		pkt := make([]byte, n)
		copy(pkt, buf[:n])

		h, err := ParseHeader(pkt)
		if err != nil {
			continue
		}
		if h.Type != PktDisconnect {
			s.lastRecvAt.Store(time.Now().UnixNano())
		}

		switch h.Type {
		case PktIAH:
			if h.SentID != 0 {
				s.remoteID.Store(h.SentID)
			}
			s.iahOnce.Do(func() { close(s.gotIAH) })
		case PktAYR:
			// Radio responded with I Am Ready (type 0x06)
			if h.SentID != 0 {
				s.remoteID.Store(h.SentID)
			}
			s.lastRecvAt.Store(time.Now().UnixNano())
			s.handshakeDone.Store(true)
			s.iarOnce.Do(func() { close(s.gotIAR) })
		case PktPing:
			if n >= LenPing {
				reply, timeMs, perr := ParsePingPacket(pkt)
				if perr == nil && !reply {
					// Radio sent a ping request -> reply immediately echoing timeMs
					resp := BuildPingPacket(h.Seq, s.localID, s.remoteID.Load(), true, timeMs)
					_ = s.writeRaw(resp)
				}
			}
		case PktRetransmit:
			s.handleRetransmit(h, pkt)
		case PktDisconnect:
			s.reportError(fmt.Errorf("%s received disconnect from radio (remoteID=0x%08X)", s.name, s.remoteID.Load()))
			return
		case PktData:
			if n > HeaderSize && s.onPacket != nil {
				s.onPacket(pkt)
			}
		}
	}
}

func (s *UDPStream) handleRetransmit(h Header, pkt []byte) {
	resend := func(seq uint16) {
		if seq == 0 {
			return
		}
		s.seqMu.Lock()
		entry := s.sentCache[seq%1024]
		s.seqMu.Unlock()
		if entry.seq == seq && len(entry.data) > 0 {
			_ = s.writeRaw(entry.data)
		}
	}

	if len(pkt) == HeaderSize {
		resend(h.Seq)
		return
	}
	seen := make(map[uint16]bool)
	for off := HeaderSize; off+2 <= len(pkt); off += 2 {
		seq := binary.LittleEndian.Uint16(pkt[off : off+2])
		if seq != 0 && !seen[seq] {
			seen[seq] = true
			resend(seq)
		}
	}
}

func (s *UDPStream) keepAliveLoop(ctx context.Context) {
	defer s.wg.Done()

	// Wait for handshake (IAR) before starting ping/idle traffic
	select {
	case <-s.gotIAR:
	case <-ctx.Done():
		return
	}

	pingTicker := time.NewTicker(500 * time.Millisecond)
	idleTicker := time.NewTicker(100 * time.Millisecond)
	defer pingTicker.Stop()
	defer idleTicker.Stop()

	var pingSeq uint16
	for {
		select {
		case <-ctx.Done():
			return
		case <-pingTicker.C:
			if s.remoteID.Load() == 0 {
				continue
			}
			pingSeq++
			nowMs := uint32(time.Now().UnixMilli() & 0xFFFFFFFF)
			pkt := BuildPingPacket(pingSeq, s.localID, s.remoteID.Load(), false, nowMs)
			if err := s.writeRaw(pkt); err != nil {
				if !s.closed.Load() && ctx.Err() == nil && s.writeErrCount.Add(1) >= 5 {
					s.reportError(fmt.Errorf("%s send error: %w", s.name, err))
					return
				}
			} else {
				s.writeErrCount.Store(0)
			}
		case <-idleTicker.C:
			if s.remoteID.Load() == 0 {
				continue
			}
			last := s.lastSentAt.Load()
			if time.Since(time.Unix(0, last)) >= 90*time.Millisecond {
				idle := BuildControlPacket(PktData, 0, s.localID, s.remoteID.Load())
				if err := s.writeRaw(idle); err != nil {
					if !s.closed.Load() && ctx.Err() == nil && s.writeErrCount.Add(1) >= 5 {
						s.reportError(fmt.Errorf("%s send error: %w", s.name, err))
						return
					}
				} else {
					s.writeErrCount.Store(0)
				}
			}
		}
	}
}

// Disconnect sends a disconnect packet and closes the UDP socket and goroutines.
func (s *UDPStream) Disconnect() {
	if s.closed.Swap(true) {
		return
	}
	if s.remote != nil && s.remoteID.Load() != 0 {
		pkt := BuildControlPacket(PktDisconnect, 0, s.localID, s.remoteID.Load())
		s.writeMu.Lock()
		_, _ = s.conn.WriteToUDP(pkt, s.remote)
		s.writeMu.Unlock()
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.conn != nil {
		_ = s.conn.Close()
	}
	s.wg.Wait()
}
