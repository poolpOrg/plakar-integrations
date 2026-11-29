/*
 * Copyright (c) 2026 Gilles Chehade <gilles@poolp.org>
 *
 * Permission to use, copy, modify, and distribute this software for any
 * purpose with or without fee is hereby granted, provided that the above
 * copyright notice and this permission notice appear in all copies.
 *
 * THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES
 * WITH REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES OF
 * MERCHANTABILITY AND FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR
 * ANY SPECIAL, DIRECT, INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY DAMAGES
 * WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS, WHETHER IN AN
 * ACTION OF CONTRACT, NEGLIGENCE OR OTHER TORTIOUS ACTION, ARISING OUT OF
 * OR IN CONNECTION WITH THE USE OR PERFORMANCE OF THIS SOFTWARE.
 */

// Package initiator is a self-contained iSCSI initiator for plakar.
//
// It speaks enough of RFC 7143 to log in to a target over one TCP (optionally
// TLS) connection and run the SCSI commands a block backup needs: READ CAPACITY,
// READ(16), WRITE(16), SYNCHRONIZE CACHE(16), REPORT LUNS, plus SendTargets
// discovery. One connection per Session (no MC/S); a [Pool] layers concurrency
// on top by holding several Sessions.
//
// Beyond the minimal core it supports:
//   - CRC32C header and data digests (negotiated; off unless asked for).
//   - One-way and mutual CHAP.
//   - NOP-In/NOP-Out keepalive and transparent answering of target NOP pings.
//   - Reconnect + relogin + single-command replay on a dropped connection
//     (command-level ERL-1-lite; the session itself still negotiates ERL 0).
//
// Three SCSI-correctness details, each learned the hard way against a real
// Asustor NAS and against tgt, are load-bearing and must not be "cleaned up":
//
//   - Login PDUs carry the Immediate bit and must NOT advance CmdSN. The first
//     SCSI command has to fall inside the target's CmdSN/MaxCmdSN window or the
//     target silently drops the connection.
//   - The first command on a fresh nexus comes back CHECK CONDITION / UNIT
//     ATTENTION (power-on / reset). We read the sense, recognise sense key 0x06,
//     and retry to clear it.
//   - READ CAPACITY(16) drew CHECK CONDITION on tgt; READ CAPACITY(10) works and
//     covers LUNs up to 2 TiB. We use (10) and fall back to (16) only on the
//     0xffffffff "capacity too large" sentinel.
package initiator

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"sync"
	"time"
)

var debug = os.Getenv("ISCSI_DEBUG") != ""

// iSCSI PDU opcodes (initiator view).
const (
	opNOPOut    = 0x00
	opSCSICmd   = 0x01
	opLoginReq  = 0x03
	opTextReq   = 0x04
	opDataOut   = 0x05
	opLogoutReq = 0x06
	opNOPIn     = 0x20
	opSCSIResp  = 0x21
	opLoginResp = 0x23
	opTextResp  = 0x24
	opDataIn    = 0x25
	opR2T       = 0x31
	opAsyncMsg  = 0x32
	opReject    = 0x3f
)

// DefaultPort is the IANA iSCSI port.
const DefaultPort = "3260"

const (
	defaultMaxRecvDataSegmentLength = 262144 // 256 KiB
	ioTimeout                       = 30 * time.Second
	defaultNOPInterval              = 15 * time.Second
	maxReconnectAttempts            = 3
)

// Config describes how to reach and log in to a target.
type Config struct {
	// Addr is host:port. If the port is omitted, DefaultPort is used.
	Addr string
	// Target is the target IQN. Empty is allowed only for discovery sessions.
	Target string
	// Initiator is our InitiatorName IQN. A default is used when empty.
	Initiator string
	// LUN is the logical unit number to address.
	LUN uint64

	// CHAPUser / CHAPSecret enable CHAP when both are set; the target
	// authenticates us. The secret is best sourced from the environment.
	CHAPUser   string
	CHAPSecret string
	// MutualSecret, when set alongside CHAPUser/CHAPSecret, additionally
	// requires the target to authenticate itself to us (mutual CHAP). We
	// challenge the target and verify its CHAP_R.
	MutualSecret string

	// UseTLS wraps the connection in TLS. TLSInsecure skips certificate
	// verification (test only). Untested against a real TLS target.
	UseTLS      bool
	TLSInsecure bool

	// WantHeaderDigest / WantDataDigest offer CRC32C digests during login.
	// The target may still decline, in which case the session runs without.
	WantHeaderDigest bool
	WantDataDigest   bool

	// NOPInterval is how often to send a keepalive NOP-Out while idle. Zero
	// uses a default; negative disables keepalive.
	NOPInterval time.Duration
}

// Session is one logged-in nexus over one connection. It is not safe for
// concurrent use; serialize calls or use a [Pool].
type Session struct {
	cfg  Config
	conn net.Conn
	br   *bufio.Reader

	isid      [6]byte
	tsih      uint16
	itt       uint32
	cmdSN     uint32
	expStatSN uint32
	lun       uint64

	maxRecvDataSegmentLength uint32
	headerDigest             bool // CRC32C on the 48-byte header
	dataDigest               bool // CRC32C on each data segment

	lastNOP time.Time

	// BlockSize and TotalBlocks are filled in by ReadCapacity.
	BlockSize   uint32
	TotalBlocks uint64

	closed bool
	mu     sync.Mutex // guards reconnect so a NOP and a command don't race
}

// --- connection / dial ---------------------------------------------------

func normalizeAddr(addr string) string {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return net.JoinHostPort(addr, DefaultPort)
	}
	return addr
}

func (cfg Config) initiatorName() string {
	if cfg.Initiator != "" {
		return cfg.Initiator
	}
	return "iqn.2026-11.io.plakar:initiator"
}

// dialConn opens the TCP (optionally TLS) transport, without logging in.
func dialConn(ctx context.Context, cfg Config) (net.Conn, error) {
	d := net.Dialer{Timeout: ioTimeout}
	conn, err := d.DialContext(ctx, "tcp", normalizeAddr(cfg.Addr))
	if err != nil {
		return nil, err
	}
	if cfg.UseTLS {
		host, _, _ := net.SplitHostPort(normalizeAddr(cfg.Addr))
		tconn := tls.Client(conn, &tls.Config{
			ServerName:         host,
			InsecureSkipVerify: cfg.TLSInsecure,
		})
		if err := tconn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, fmt.Errorf("tls handshake: %w", err)
		}
		return tconn, nil
	}
	return conn, nil
}

// Dial opens a connection and performs a normal (SessionType=Normal) login,
// leaving the session ready for SCSI commands against cfg.LUN.
func Dial(ctx context.Context, cfg Config) (*Session, error) {
	s := &Session{
		cfg:                      cfg,
		lun:                      cfg.LUN << 48, // SAM single-level LUN in the top two bytes
		maxRecvDataSegmentLength: defaultMaxRecvDataSegmentLength,
	}
	if err := s.connectAndLogin(ctx, "Normal"); err != nil {
		return nil, err
	}
	return s, nil
}

// connectAndLogin (re)establishes the transport and runs login. It resets the
// per-connection sequence state; the ISID is stable across reconnects so the
// target treats a reconnect as session reinstatement.
func (s *Session) connectAndLogin(ctx context.Context, sessionType string) error {
	conn, err := dialConn(ctx, s.cfg)
	if err != nil {
		return err
	}
	s.conn = conn
	s.br = bufio.NewReaderSize(conn, 1<<20)
	s.itt = 0
	s.cmdSN = 0
	s.expStatSN = 0
	s.tsih = 0
	s.headerDigest = false
	s.dataDigest = false
	s.lastNOP = time.Now()
	if s.isid == [6]byte{} {
		now := time.Now().UnixNano()
		copy(s.isid[:], []byte{0x80, 0x00, 0x00, byte(now), byte(now >> 8), 0x01})
	}
	if err := s.doLogin(sessionType); err != nil {
		conn.Close()
		return err
	}
	return nil
}

// reconnect tears down the dead connection and logs back in, restoring the
// digest settings negotiated originally. Used by command replay after an I/O
// error. The LUN capacity is already known so we do not re-probe it.
func (s *Session) reconnect() error {
	if s.closed {
		return fmt.Errorf("session closed")
	}
	if s.conn != nil {
		s.conn.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), ioTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		err := s.connectAndLogin(ctx, "Normal")
		if err == nil {
			return nil
		}
		if attempt >= maxReconnectAttempts {
			return fmt.Errorf("reconnect failed after %d attempts: %w", attempt, err)
		}
		time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
	}
}

// --- lifecycle / info ----------------------------------------------------

// Logout sends a session logout and closes the connection.
func (s *Session) Logout() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	bhs := make([]byte, 48)
	bhs[0] = opLogoutReq | 0x40 // Immediate
	bhs[1] = 0x80               // reason: close the session
	s.itt++
	binary.BigEndian.PutUint32(bhs[16:20], s.itt)
	binary.BigEndian.PutUint32(bhs[24:28], s.cmdSN)
	binary.BigEndian.PutUint32(bhs[28:32], s.expStatSN)
	_ = s.sendPDU(bhs, nil) // best-effort
	_, _, _ = s.recvPDURaw()
	return s.conn.Close()
}

// Close tears down the TCP connection without a graceful logout.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.conn == nil {
		return nil
	}
	return s.conn.Close()
}

// Capacity returns the LUN size in bytes.
func (s *Session) Capacity() uint64 { return s.TotalBlocks * uint64(s.BlockSize) }

// HeaderDigest / DataDigest report what was negotiated (for diagnostics).
func (s *Session) HeaderDigest() bool { return s.headerDigest }
func (s *Session) DataDigest() bool   { return s.dataDigest }

// Summary is a short human-readable capacity string.
func (s *Session) Summary() string {
	return fmt.Sprintf("%d blocks x %d = %s", s.TotalBlocks, s.BlockSize, humanBytes(s.Capacity()))
}

func humanBytes(n uint64) string {
	switch {
	case n >= 1<<40:
		return fmt.Sprintf("%.2f TiB", float64(n)/(1<<40))
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.2f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
