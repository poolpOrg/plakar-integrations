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

func (s *Session) scsiCmd(cdb []byte, read, write bool, expLen uint32) []byte {
	bhs := make([]byte, 48)
	bhs[0] = opSCSICmd
	bhs[1] = 0x80 // F (final)
	if read {
		bhs[1] |= 0x40
	}
	if write {
		bhs[1] |= 0x20
	}
	binary.BigEndian.PutUint64(bhs[8:16], s.lun)
	s.itt++
	binary.BigEndian.PutUint32(bhs[16:20], s.itt)
	binary.BigEndian.PutUint32(bhs[20:24], expLen)
	binary.BigEndian.PutUint32(bhs[24:28], s.cmdSN)
	binary.BigEndian.PutUint32(bhs[28:32], s.expStatSN)
	copy(bhs[32:48], cdb)
	s.cmdSN++
	return bhs
}

// awaitData consumes Data-In PDUs until the SCSI Response.
func (s *Session) awaitData() (data []byte, status uint8, sense []byte, err error) {
	var buf bytes.Buffer
	for {
		rb, seg, e := s.recvPDU()
		if e != nil {
			return nil, 0, nil, e
		}
		switch rb[0] & 0x3f {
		case opDataIn:
			buf.Write(seg)
			s.expStatSN = binary.BigEndian.Uint32(rb[24:28])
			if rb[1]&0x01 != 0 { // S bit: status piggybacked
				s.expStatSN++
				return buf.Bytes(), rb[3], nil, nil
			}
		case opSCSIResp:
			s.expStatSN = binary.BigEndian.Uint32(rb[24:28]) + 1
			return buf.Bytes(), rb[3], seg, nil
		case opReject:
			return nil, 0, nil, fmt.Errorf("reject reason=0x%02x", rb[2])
		default:
			return nil, 0, nil, fmt.Errorf("unexpected opcode 0x%02x", rb[0]&0x3f)
		}
	}
}

func senseKey(sense []byte) uint8 {
	if len(sense) < 3 {
		return 0
	}
	sd := sense
	if sl := int(sense[0])<<8 | int(sense[1]); sl > 0 && sl+2 <= len(sense) {
		sd = sense[2 : 2+sl]
	}
	if len(sd) < 3 {
		return 0
	}
	switch sd[0] & 0x7f {
	case 0x70, 0x71:
		return sd[2] & 0x0f
	case 0x72, 0x73:
		return sd[1] & 0x0f
	}
	return 0
}

// issue sends a non-data or read SCSI command, retrying UNIT ATTENTION and,
// on a connection I/O error, reconnecting and replaying the command once per
// reconnect (command-level recovery). A reconnect resets CmdSN, so the command
// is rebuilt after reconnecting, not reused verbatim.
func (s *Session) issue(cdb []byte, read bool, expLen uint32) ([]byte, error) {
	reconnects := 0
	for try := 0; try < 6; try++ {
		s.keepalive()
		bhs := s.scsiCmd(cdb, read, false, expLen)
		if err := s.sendPDU(bhs, nil); err != nil {
			if reconnects < maxReconnectAttempts {
				if rerr := s.reconnect(); rerr == nil {
					reconnects++
					continue
				}
			}
			return nil, err
		}
		data, status, sense, err := s.awaitData()
		if err != nil {
			if reconnects < maxReconnectAttempts {
				if rerr := s.reconnect(); rerr == nil {
					reconnects++
					continue
				}
			}
			return nil, err
		}
		if status == 0 {
			return data, nil
		}
		if status == 0x02 && senseKey(sense) == 0x06 { // UNIT ATTENTION: clear & retry
			continue
		}
		return nil, fmt.Errorf("scsi status 0x%02x sense-key 0x%02x", status, senseKey(sense))
	}
	return nil, fmt.Errorf("command failed after retries")
}

// --- public SCSI operations ---------------------------------------------

func (s *Session) ReadCapacity(ctx context.Context) error {
	cdb := make([]byte, 16)
	cdb[0] = 0x25 // READ CAPACITY(10)
	data, err := s.issue(cdb, true, 8)
	if err != nil {
		return err
	}
	if len(data) < 8 {
		return fmt.Errorf("short read capacity(10) response (%d bytes)", len(data))
	}
	maxLBA := binary.BigEndian.Uint32(data[0:4])
	s.BlockSize = binary.BigEndian.Uint32(data[4:8])
	if maxLBA != 0xffffffff {
		s.TotalBlocks = uint64(maxLBA) + 1
		return s.validateCapacity()
	}
	return s.readCapacity16(ctx)
}

func (s *Session) readCapacity16(ctx context.Context) error {
	cdb := make([]byte, 16)
	cdb[0] = 0x9e // SERVICE ACTION IN(16)
	cdb[1] = 0x10 // READ CAPACITY(16)
	binary.BigEndian.PutUint32(cdb[10:14], 32)
	data, err := s.issue(cdb, true, 32)
	if err != nil {
		return err
	}
	if len(data) < 12 {
		return fmt.Errorf("short read capacity(16) response (%d bytes)", len(data))
	}
	s.TotalBlocks = binary.BigEndian.Uint64(data[0:8]) + 1
	s.BlockSize = binary.BigEndian.Uint32(data[8:12])
	return s.validateCapacity()
}

func (s *Session) validateCapacity() error {
	if s.BlockSize == 0 {
		return fmt.Errorf("target reported block size 0")
	}
	if s.TotalBlocks == 0 {
		return fmt.Errorf("target reported 0 blocks")
	}
	return nil
}

func (s *Session) MaxTransferBlocks() uint32 {
	if s.BlockSize == 0 {
		return 1
	}
	n := s.maxRecvDataSegmentLength / s.BlockSize
	if n == 0 {
		return 1
	}
	return n
}

// Read16 reads blocks*BlockSize bytes starting at lba. If dst is non-nil the
// data is copied into it (which must be large enough) and the returned slice
// aliases dst.
func (s *Session) Read16(ctx context.Context, lba uint64, blocks uint32, dst []byte) ([]byte, error) {
	cdb := make([]byte, 16)
	cdb[0] = 0x88 // READ(16)
	binary.BigEndian.PutUint64(cdb[2:10], lba)
	binary.BigEndian.PutUint32(cdb[10:14], blocks)
	data, err := s.issue(cdb, true, blocks*s.BlockSize)
	if err != nil {
		return nil, err
	}
	if dst != nil {
		if len(data) > len(dst) {
			return nil, fmt.Errorf("read returned %d bytes, buffer is %d", len(data), len(dst))
		}
		copy(dst, data)
		return dst[:len(data)], nil
	}
	return data, nil
}

// Write16 writes data (a multiple of BlockSize) at lba, honouring R2T. On a
// connection error it reconnects and replays the whole write.
func (s *Session) Write16(ctx context.Context, lba uint64, data []byte) error {
	if s.BlockSize == 0 {
		return fmt.Errorf("block size unknown; call ReadCapacity first")
	}
	if uint32(len(data))%s.BlockSize != 0 {
		return fmt.Errorf("write length %d is not a multiple of block size %d", len(data), s.BlockSize)
	}
	reconnects := 0
	for {
		err := s.write16Once(lba, data)
		if err == nil {
			return nil
		}
		if isConnErr(err) && reconnects < maxReconnectAttempts {
			if rerr := s.reconnect(); rerr == nil {
				reconnects++
				continue
			}
		}
		return err
	}
}

func (s *Session) write16Once(lba uint64, data []byte) error {
	s.keepalive()
	blocks := uint32(len(data)) / s.BlockSize
	cdb := make([]byte, 16)
	cdb[0] = 0x8a // WRITE(16)
	binary.BigEndian.PutUint64(cdb[2:10], lba)
	binary.BigEndian.PutUint32(cdb[10:14], blocks)
	bhs := s.scsiCmd(cdb, false, true, uint32(len(data)))
	itt := s.itt
	if err := s.sendPDU(bhs, nil); err != nil {
		return connErr{err}
	}
	for {
		rb, _, err := s.recvPDU()
		if err != nil {
			return connErr{err}
		}
		switch rb[0] & 0x3f {
		case opR2T:
			off := binary.BigEndian.Uint32(rb[40:44])
			length := binary.BigEndian.Uint32(rb[44:48])
			ttt := binary.BigEndian.Uint32(rb[20:24])
			if int(off+length) > len(data) {
				return fmt.Errorf("R2T requests bytes [%d,%d) beyond %d", off, off+length, len(data))
			}
			if err := s.sendDataOut(itt, ttt, off, data[off:off+length]); err != nil {
				return connErr{err}
			}
		case opSCSIResp:
			s.expStatSN = binary.BigEndian.Uint32(rb[24:28]) + 1
			if rb[3] != 0 {
				return fmt.Errorf("write status 0x%02x", rb[3])
			}
			return nil
		case opReject:
			return fmt.Errorf("reject reason=0x%02x", rb[2])
		default:
			return fmt.Errorf("unexpected opcode 0x%02x", rb[0]&0x3f)
		}
	}
}

func (s *Session) sendDataOut(itt, ttt, offset uint32, chunk []byte) error {
	bhs := make([]byte, 48)
	bhs[0] = opDataOut
	bhs[1] = 0x80 // F
	binary.BigEndian.PutUint64(bhs[8:16], s.lun)
	binary.BigEndian.PutUint32(bhs[16:20], itt)
	binary.BigEndian.PutUint32(bhs[20:24], ttt)
	binary.BigEndian.PutUint32(bhs[28:32], s.expStatSN)
	binary.BigEndian.PutUint32(bhs[40:44], offset)
	return s.sendPDU(bhs, chunk)
}

// SynchronizeCache flushes the LUN's write cache to stable storage. Called
// after a restore so written data is durable rather than sitting in the
// target's cache. A target that does not support it returns CHECK CONDITION /
// ILLEGAL REQUEST, which we treat as success (nothing to flush we can force).
func (s *Session) SynchronizeCache(ctx context.Context) error {
	cdb := make([]byte, 16)
	cdb[0] = 0x91 // SYNCHRONIZE CACHE(16)
	// LBA 0, number of blocks 0 => flush the whole LUN.
	_, err := s.issue(cdb, false, 0)
	if err != nil && isIllegalRequest(err) {
		return nil
	}
	return err
}

// connErr marks a transport-level error eligible for reconnect+replay.
type connErr struct{ err error }

func (e connErr) Error() string { return e.err.Error() }
func (e connErr) Unwrap() error { return e.err }

func isConnErr(err error) bool {
	_, ok := err.(connErr)
	return ok
}

func isIllegalRequest(err error) bool {
	// "scsi status 0x02 sense-key 0x05" is ILLEGAL REQUEST.
	return err != nil && bytes.Contains([]byte(err.Error()), []byte("sense-key 0x05"))
}
