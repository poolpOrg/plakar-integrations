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
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
)

// DiscoveredTarget is one target (and its portals) returned by SendTargets.
type DiscoveredTarget struct {
	IQN     string
	Portals []string // host:port addresses the target is reachable at
}

// Discover opens a discovery-session login to the portal in cfg.Addr and runs
// SendTargets=All, returning the advertised targets. cfg.Target is ignored.
func Discover(ctx context.Context, cfg Config) ([]DiscoveredTarget, error) {
	s := &Session{
		cfg:                      cfg,
		maxRecvDataSegmentLength: defaultMaxRecvDataSegmentLength,
	}
	if err := s.connectAndLogin(ctx, "Discovery"); err != nil {
		return nil, fmt.Errorf("discovery login: %w", err)
	}
	defer s.Close()

	resp, err := s.textExchange([]byte("SendTargets=All\x00"))
	if err != nil {
		return nil, err
	}
	return parseSendTargets(resp), nil
}

// textExchange sends a Text Request and gathers the (possibly multi-PDU) Text
// Response until the F (final) bit is set.
func (s *Session) textExchange(payload []byte) ([]byte, error) {
	var out bytes.Buffer
	ttt := uint32(0xffffffff)
	first := true
	for {
		bhs := make([]byte, 48)
		bhs[0] = opTextReq | 0x40 // Immediate
		bhs[1] = 0x80             // F (final request)
		binary.BigEndian.PutUint64(bhs[8:16], 0)
		s.itt++
		binary.BigEndian.PutUint32(bhs[16:20], s.itt)
		binary.BigEndian.PutUint32(bhs[20:24], ttt)
		binary.BigEndian.PutUint32(bhs[24:28], s.cmdSN)
		binary.BigEndian.PutUint32(bhs[28:32], s.expStatSN)
		var send []byte
		if first {
			send = payload
			first = false
		}
		if err := s.sendPDU(bhs, send); err != nil {
			return nil, err
		}
		rb, data, err := s.recvPDU()
		if err != nil {
			return nil, err
		}
		if rb[0]&0x3f != opTextResp {
			return nil, fmt.Errorf("discovery: unexpected opcode 0x%02x", rb[0]&0x3f)
		}
		s.expStatSN = binary.BigEndian.Uint32(rb[24:28]) + 1
		out.Write(data)
		if rb[1]&0x80 != 0 { // F bit: response complete
			break
		}
		ttt = binary.BigEndian.Uint32(rb[20:24]) // continue with target's TTT
	}
	return out.Bytes(), nil
}

// parseSendTargets turns the key=value stream (TargetName=... / TargetAddress=...)
// into targets. A TargetAddress belongs to the most recent TargetName.
func parseSendTargets(data []byte) []DiscoveredTarget {
	var targets []DiscoveredTarget
	cur := -1
	for _, kv := range bytes.Split(data, []byte{0}) {
		if len(kv) == 0 {
			continue
		}
		i := bytes.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		key := string(kv[:i])
		val := string(kv[i+1:])
		switch key {
		case "TargetName":
			targets = append(targets, DiscoveredTarget{IQN: val})
			cur = len(targets) - 1
		case "TargetAddress":
			if cur >= 0 {
				// Form is host:port,portal-group-tag — keep host:port.
				addr := val
				if c := bytes.IndexByte([]byte(val), ','); c >= 0 {
					addr = val[:c]
				}
				targets[cur].Portals = append(targets[cur].Portals, addr)
			}
		}
	}
	return targets
}

// ReportLUNs issues REPORT LUNS and returns the logical unit numbers the target
// exposes (single-level LUNs; multi-level addressing is flattened to the LUN's
// second-level byte pair's number where applicable).
func (s *Session) ReportLUNs(ctx context.Context) ([]uint64, error) {
	cdb := make([]byte, 16)
	cdb[0] = 0xa0 // REPORT LUNS
	alloc := uint32(16384)
	binary.BigEndian.PutUint32(cdb[6:10], alloc)
	data, err := s.issue(cdb, true, alloc)
	if err != nil {
		return nil, err
	}
	if len(data) < 8 {
		return nil, fmt.Errorf("short REPORT LUNS response (%d bytes)", len(data))
	}
	listLen := binary.BigEndian.Uint32(data[0:4])
	n := int(listLen) / 8
	var luns []uint64
	for i := 0; i < n; i++ {
		off := 8 + i*8
		if off+8 > len(data) {
			break
		}
		luns = append(luns, decodeLUN(data[off:off+8]))
	}
	return luns, nil
}

// decodeLUN extracts a LUN number from an 8-byte SAM LUN structure. We handle
// the common peripheral/flat addressing where the number sits in the first two
// bytes; this matches how we encode LUNs on the wire (lun << 48).
func decodeLUN(b []byte) uint64 {
	method := (b[0] >> 6) & 0x3
	switch method {
	case 0: // peripheral device addressing: bus 0, LUN in b[1]
		return uint64(b[1])
	case 1: // flat space addressing: 14-bit LUN in b[0:2]
		return uint64(b[0]&0x3f)<<8 | uint64(b[1])
	default:
		// Extended / logical-unit addressing: fall back to the first two bytes.
		return uint64(b[0])<<8 | uint64(b[1])
	}
}
