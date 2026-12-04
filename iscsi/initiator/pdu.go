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

package initiator

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"time"
)

// crc32cTable is the Castagnoli (CRC32C) table iSCSI digests use.
var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

func crc32c(b []byte) uint32 { return crc32.Checksum(b, crc32cTable) }

func put24(b []byte, v uint32) { b[0] = byte(v >> 16); b[1] = byte(v >> 8); b[2] = byte(v) }
func dsl(bhs []byte) int       { return int(bhs[5])<<16 | int(bhs[6])<<8 | int(bhs[7]) }
func pad4(n int) int           { return (4 - n%4) % 4 }

// sendPDU writes a 48-byte BHS and optional data segment, inserting CRC32C
// header/data digests when negotiated. The data-segment length field is filled
// in here from len(data).
func (s *Session) sendPDU(bhs []byte, data []byte) error {
	if len(bhs) != 48 {
		return fmt.Errorf("bhs must be 48 bytes, got %d", len(bhs))
	}
	put24(bhs[5:8], uint32(len(data)))
	if err := s.conn.SetWriteDeadline(time.Now().Add(ioTimeout)); err != nil {
		return err
	}
	if debug {
		fmt.Fprintf(os.Stderr, "SEND op=0x%02x dslen=%d hd=%v dd=%v\n", bhs[0]&0x3f, len(data), s.headerDigest, s.dataDigest)
	}
	if _, err := s.conn.Write(bhs); err != nil {
		return err
	}
	if s.headerDigest {
		var d [4]byte
		// iSCSI carries the CRC32C digest in little-endian byte order on the wire.
		binary.LittleEndian.PutUint32(d[:], crc32c(bhs))
		if _, err := s.conn.Write(d[:]); err != nil {
			return err
		}
	}
	if len(data) > 0 {
		if _, err := s.conn.Write(data); err != nil {
			return err
		}
		if p := pad4(len(data)); p > 0 {
			if _, err := s.conn.Write(make([]byte, p)); err != nil {
				return err
			}
		}
		if s.dataDigest {
			// The digest covers the data plus its pad bytes, carried little-endian.
			var d [4]byte
			padded := data
			if p := pad4(len(data)); p > 0 {
				padded = append(append([]byte(nil), data...), make([]byte, p)...)
			}
			binary.LittleEndian.PutUint32(d[:], crc32c(padded))
			if _, err := s.conn.Write(d[:]); err != nil {
				return err
			}
		}
	}
	s.lastNOP = time.Now()
	return nil
}

// recvPDURaw reads exactly one PDU (header, optional digests, data segment),
// verifying digests when negotiated. It does not handle NOP-In or async PDUs;
// callers that want keepalive handling use recvPDU.
func (s *Session) recvPDURaw() (bhs [48]byte, data []byte, err error) {
	if err = s.conn.SetReadDeadline(time.Now().Add(ioTimeout)); err != nil {
		return
	}
	if _, err = io.ReadFull(s.br, bhs[:]); err != nil {
		return
	}
	if s.headerDigest {
		var d [4]byte
		if _, err = io.ReadFull(s.br, d[:]); err != nil {
			return
		}
		if got := binary.LittleEndian.Uint32(d[:]); got != crc32c(bhs[:]) {
			err = fmt.Errorf("header digest mismatch: got 0x%08x want 0x%08x", got, crc32c(bhs[:]))
			return
		}
	}
	n := dsl(bhs[:])
	if n > 0 {
		padded := make([]byte, n+pad4(n))
		if _, err = io.ReadFull(s.br, padded); err != nil {
			return
		}
		if s.dataDigest {
			var d [4]byte
			if _, err = io.ReadFull(s.br, d[:]); err != nil {
				return
			}
			if got := binary.LittleEndian.Uint32(d[:]); got != crc32c(padded) {
				err = fmt.Errorf("data digest mismatch: got 0x%08x want 0x%08x", got, crc32c(padded))
				return
			}
		}
		data = padded[:n]
	}
	if debug {
		fmt.Fprintf(os.Stderr, "RECV op=0x%02x dslen=%d\n", bhs[0]&0x3f, n)
	}
	return
}

// recvPDU reads the next PDU meaningful to the caller, transparently answering
// target NOP-In pings and skipping async messages so keepalive and
// housekeeping do not leak into command handling.
func (s *Session) recvPDU() (bhs [48]byte, data []byte, err error) {
	for {
		bhs, data, err = s.recvPDURaw()
		if err != nil {
			return
		}
		switch bhs[0] & 0x3f {
		case opNOPIn:
			// A NOP-In with a real TTT (not 0xffffffff) is a ping we must
			// answer with a NOP-Out echoing TTT and the LUN/ITT fields.
			ttt := binary.BigEndian.Uint32(bhs[20:24])
			s.expStatSN = binary.BigEndian.Uint32(bhs[24:28]) + 1
			if ttt != 0xffffffff {
				_ = s.sendNOPOut(0xffffffff, ttt, bhs[8:16], nil)
			}
			continue
		case opAsyncMsg:
			// Informational (e.g. logout request, parameter change). We do not
			// act on it here; keep reading for the caller's PDU.
			continue
		default:
			return
		}
	}
}

// sendNOPOut sends a NOP-Out. When ttt is 0xffffffff this is our own ping (we
// supply a fresh ITT); otherwise it echoes a target NOP-In's TTT (ITT must be
// 0xffffffff). lun may be nil.
func (s *Session) sendNOPOut(itt, ttt uint32, lun []byte, ping []byte) error {
	bhs := make([]byte, 48)
	bhs[0] = opNOPOut | 0x40 // Immediate
	bhs[1] = 0x80            // F
	if len(lun) == 8 {
		copy(bhs[8:16], lun)
	} else {
		binary.BigEndian.PutUint64(bhs[8:16], s.lun)
	}
	if itt == 0xffffffff {
		s.itt++
		itt = s.itt
	}
	binary.BigEndian.PutUint32(bhs[16:20], itt)
	binary.BigEndian.PutUint32(bhs[20:24], ttt)
	binary.BigEndian.PutUint32(bhs[24:28], s.cmdSN)
	binary.BigEndian.PutUint32(bhs[28:32], s.expStatSN)
	return s.sendPDU(bhs, ping)
}

// keepalive sends our own NOP-Out ping if the connection has been idle longer
// than the configured interval, then drains the matching NOP-In. Called before
// issuing a command so a long gap between extents does not let the target drop
// us. Best-effort: a keepalive failure surfaces on the command itself.
func (s *Session) keepalive() {
	interval := s.cfg.NOPInterval
	if interval == 0 {
		interval = defaultNOPInterval
	}
	if interval < 0 {
		return
	}
	if time.Since(s.lastNOP) < interval {
		return
	}
	if err := s.sendNOPOut(0xffffffff, 0xffffffff, nil, []byte("plakar")); err != nil {
		return
	}
	// Read until we see the NOP-In reply to our own ping.
	for {
		bhs, _, err := s.recvPDURaw()
		if err != nil {
			return
		}
		if bhs[0]&0x3f == opNOPIn {
			s.expStatSN = binary.BigEndian.Uint32(bhs[24:28]) + 1
			return
		}
	}
}
