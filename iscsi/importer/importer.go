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

// Package importer backs up a single iSCSI LUN into a kloset snapshot.
//
// A LUN is captured as a manifest record plus one record per fixed-size extent
// (common.ExtentSize). Each extent record carries a lazy reader that borrows a
// session from a shared pool and streams the extent back in
// MaxRecvDataSegmentLength-sized READ(16) pieces, so memory stays bounded by
// the per-reader chunk rather than the size of the LUN.
//
// The session pool amortises login across extents and lets several extents read
// at once (up to MaxConcurrency), while each individual session is still used by
// one reader at a time.
package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"time"

	integration "github.com/PlakarKorp/integration-sdk"
	"github.com/PlakarKorp/integration-sdk/location"

	"github.com/poolpOrg/plakar-integrations/iscsi/common"
	"github.com/poolpOrg/plakar-integrations/iscsi/initiator"
)

type Importer struct {
	loc      *common.Location
	cfg      initiator.Config
	pool     *initiator.Pool
	manifest common.Manifest
	modTime  time.Time
}

// NewImporter dials the target, reads its capacity, prepares the extent layout,
// and opens a session pool sized from MaxConcurrency for the extent readers.
func NewImporter(ctx context.Context, opts *integration.Options, name string, config map[string]string) (integration.Importer, error) {
	loc, err := common.ParseLocation(config["location"])
	if err != nil {
		return nil, err
	}
	cfg, err := common.InitiatorConfig(loc, config)
	if err != nil {
		return nil, err
	}

	size := 1
	if opts != nil && opts.MaxConcurrency > 1 {
		size = opts.MaxConcurrency
	}
	if size > common.MaxPoolSize {
		size = common.MaxPoolSize
	}

	pool, first, err := initiator.NewPool(ctx, cfg, size)
	if err != nil {
		return nil, fmt.Errorf("iscsi login to %s: %w", loc.Addr, err)
	}

	imp := &Importer{
		loc:     loc,
		cfg:     cfg,
		pool:    pool,
		modTime: time.Now(),
		manifest: common.Manifest{
			Target:      loc.Target,
			LUN:         loc.LUN,
			BlockSize:   first.BlockSize,
			TotalBlocks: first.TotalBlocks,
			Capacity:    first.Capacity(),
			ExtentSize:  common.ExtentSize,
		},
	}
	// Return the probe session to the pool for reuse.
	pool.Put(first, true)
	return imp, nil
}

func (p *Importer) Origin() string        { return path.Join(p.loc.Addr, p.loc.Target) }
func (p *Importer) Type() string          { return "iscsi" }
func (p *Importer) Root() string          { return "/" }
func (p *Importer) Flags() location.Flags { return 0 }

func (p *Importer) Ping(ctx context.Context) error {
	sess, err := initiator.Dial(ctx, p.cfg)
	if err != nil {
		return err
	}
	return sess.Logout()
}

func (p *Importer) Import(ctx context.Context, records chan<- *integration.Record, _ <-chan *integration.Result) (map[string]string, error) {
	defer close(records)

	// The manifest record: small, materialized eagerly.
	manifestBytes, err := json.MarshalIndent(&p.manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	records <- integration.NewRecord(
		common.ManifestName, "",
		p.fileInfo(common.ManifestName, int64(len(manifestBytes))),
		nil,
		readerFromBytes(manifestBytes),
	)

	// One record per extent, each a lazy session-backed reader.
	n := p.manifest.NumExtents()
	for i := uint64(0); i < n; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		offset, length := p.manifest.ExtentRange(i)
		name := p.manifest.ExtentName(i)
		read := p.extentReader(ctx, offset, length)
		records <- integration.NewRecord(
			name, "",
			p.fileInfo(name, int64(length)),
			nil,
			read,
		)
	}

	meta := map[string]string{
		"target":    p.manifest.Target,
		"lun":       fmt.Sprintf("%d", p.manifest.LUN),
		"capacity":  fmt.Sprintf("%d", p.manifest.Capacity),
		"blocksize": fmt.Sprintf("%d", p.manifest.BlockSize),
	}
	return meta, nil
}

func (p *Importer) fileInfo(name string, size int64) integration.FileInfo {
	return integration.FileInfo{
		Lname:    path.Base(name),
		Lsize:    size,
		Lmode:    0o600,
		LmodTime: p.modTime,
		Ldev:     1,
		Lnlink:   1,
	}
}

func (p *Importer) Close(ctx context.Context) error {
	if p.pool != nil {
		p.pool.Close()
	}
	return nil
}

// extentReader returns a lazy reader factory for one extent. A session is
// borrowed from the pool only when kloset actually reads the record and
// returned when the read finishes, so memory never holds more than one
// in-flight chunk per concurrently-read extent, and logins are amortised.
func (p *Importer) extentReader(ctx context.Context, offset, length uint64) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		sess, err := p.pool.Get(ctx)
		if err != nil {
			return nil, fmt.Errorf("iscsi session for extent at %d: %w", offset, err)
		}
		if sess.BlockSize != p.manifest.BlockSize {
			p.pool.Put(sess, false)
			return nil, fmt.Errorf("block size changed under us: %d != %d", sess.BlockSize, p.manifest.BlockSize)
		}
		return newExtentStream(ctx, p.pool, sess, offset, length), nil
	}
}

// extentStream streams one extent from a borrowed session using bounded
// READ(16) pieces. It returns the session to the pool when closed.
type extentStream struct {
	ctx    context.Context
	pool   *initiator.Pool
	sess   *initiator.Session
	bs     uint64 // block size
	lba    uint64 // next block to read
	remain uint64 // bytes left in the extent
	buf    []byte // leftover bytes from the last read not yet handed out
	max    uint32 // max blocks per READ(16)
	err    error
	closed bool
}

func newExtentStream(ctx context.Context, pool *initiator.Pool, sess *initiator.Session, offset, length uint64) *extentStream {
	bs := uint64(sess.BlockSize)
	return &extentStream{
		ctx:    ctx,
		pool:   pool,
		sess:   sess,
		bs:     bs,
		lba:    offset / bs,
		remain: length,
		max:    sess.MaxTransferBlocks(),
	}
}

func (r *extentStream) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if len(r.buf) == 0 {
		if r.remain == 0 {
			return 0, io.EOF
		}
		if err := r.ctx.Err(); err != nil {
			r.err = err
			return 0, err
		}
		// Read up to max blocks, but never past the extent's remaining bytes.
		blocks := r.max
		if uint64(blocks)*r.bs > r.remain {
			// The extent length is block-aligned except possibly the final
			// extent, whose tail may be a partial block when the LUN capacity
			// is not a whole number of extents. We read whole blocks and trim.
			blocks = uint32((r.remain + r.bs - 1) / r.bs)
		}
		data, err := r.sess.Read16(r.ctx, r.lba, blocks, nil)
		if err != nil {
			r.err = err
			return 0, err
		}
		got := uint64(len(data))
		if got > r.remain {
			data = data[:r.remain]
			got = r.remain
		}
		r.buf = data
		r.lba += uint64(blocks)
		r.remain -= got
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *extentStream) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	// A reader that hit an error may have left the session mid-exchange; the
	// initiator reconnects on the next command, but returning it as not-ok is
	// safer than reusing a possibly-desynchronised session.
	r.pool.Put(r.sess, r.err == nil)
	return nil
}

// readerFromBytes is a lazy reader factory over an in-memory buffer.
func readerFromBytes(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(b)), nil
	}
}
