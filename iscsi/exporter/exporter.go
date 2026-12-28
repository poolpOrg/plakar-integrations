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

// Package exporter restores a captured LUN image back onto an iSCSI LUN.
//
// The manifest record is read first and checked against the destination's own
// READ CAPACITY: the restore is refused when the destination is smaller than
// the captured image. Each extent record is then written in place at its byte
// offset with WRITE(16), chunked within one burst and honouring R2T. The
// destination is overwritten; nothing is created.
//
// A single connection, written sequentially, is the step-2 shape; a pooled,
// digested writer is step 3.
package exporter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"

	integration "github.com/PlakarKorp/integration-sdk"
	"github.com/PlakarKorp/integration-sdk/location"
	"golang.org/x/sync/errgroup"

	"github.com/poolpOrg/plakar-integrations/iscsi/common"
	"github.com/poolpOrg/plakar-integrations/iscsi/initiator"
)

type Exporter struct {
	loc         *common.Location
	cfg         initiator.Config
	concurrency int
}

func NewExporter(ctx context.Context, opts *integration.Options, name string, config map[string]string) (integration.Exporter, error) {
	loc, err := common.ParseLocation(config["location"])
	if err != nil {
		return nil, err
	}
	cfg, err := common.InitiatorConfig(loc, config)
	if err != nil {
		return nil, err
	}
	conc := 1
	if opts != nil && opts.MaxConcurrency > 1 {
		conc = opts.MaxConcurrency
	}
	if conc > common.MaxPoolSize {
		conc = common.MaxPoolSize
	}
	return &Exporter{loc: loc, cfg: cfg, concurrency: conc}, nil
}

func (p *Exporter) Origin() string        { return path.Join(p.loc.Addr, p.loc.Target) }
func (p *Exporter) Type() string          { return "iscsi" }
func (p *Exporter) Root() string          { return "/" }
func (p *Exporter) Flags() location.Flags { return 0 }

func (p *Exporter) Ping(ctx context.Context) error {
	sess, err := initiator.Dial(ctx, p.cfg)
	if err != nil {
		return err
	}
	return sess.Logout()
}

func (p *Exporter) Export(ctx context.Context, meta map[string]string, records <-chan *integration.Record, results chan<- *integration.Result) (ret error) {
	defer close(results)

	var (
		pool     *initiator.Pool
		manifest *common.Manifest
		g        *errgroup.Group
		gctx     context.Context
	)
	defer func() {
		if pool != nil {
			pool.Close()
		}
	}()

	for {
		var record *integration.Record
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r, ok := <-records:
			if !ok {
				if manifest == nil {
					return fmt.Errorf("no manifest found in snapshot; not an iscsi image")
				}
				if g != nil {
					if err := g.Wait(); err != nil && ret == nil {
						ret = err
					}
				}
				// Flush the destination's write cache so the restored data is
				// durable rather than sitting in the target's cache.
				if ret == nil {
					ret = p.syncCache(ctx, pool)
				}
				return ret
			}
			record = r
		}

		if record.Err != nil || record.IsXattr {
			results <- record.Ok()
			continue
		}

		name := path.Clean("/" + strings.TrimPrefix(record.Pathname, "/"))

		switch {
		case name == common.ManifestName:
			m, pl, err := p.openTarget(ctx, record)
			if err != nil {
				// A failure to open or validate the destination is fatal; the
				// rest of the records cannot be written.
				results <- record.Error(err)
				return err
			}
			manifest, pool = m, pl
			g, gctx = errgroup.WithContext(ctx)
			g.SetLimit(p.concurrency)
			results <- record.Ok()

		case isExtent(name):
			if manifest == nil || pool == nil {
				results <- record.Error(fmt.Errorf("extent %q arrived before manifest", name))
				continue
			}
			// Each extent is written by its own worker, which streams the
			// record's reader directly to WRITE(16) in bounded chunks (no full
			// buffering). g.Go blocks once p.concurrency workers are busy, so at
			// most that many extents are in flight and memory stays bounded.
			rec := record
			g.Go(func() error {
				err := p.writeExtentPooled(gctx, pool, manifest, name, rec.Reader)
				if err != nil {
					results <- rec.Error(err)
					return err
				}
				results <- rec.Ok()
				return nil
			})

		default:
			// Directory placeholders and anything else: acknowledge and skip.
			results <- record.Ok()
		}
	}
}

func (p *Exporter) Close(ctx context.Context) error { return nil }

// syncCache borrows one session and issues SYNCHRONIZE CACHE for the LUN.
func (p *Exporter) syncCache(ctx context.Context, pool *initiator.Pool) error {
	if pool == nil {
		return nil
	}
	sess, err := pool.Get(ctx)
	if err != nil {
		return fmt.Errorf("sync cache: %w", err)
	}
	err = sess.SynchronizeCache(ctx)
	pool.Put(sess, err == nil)
	if err != nil {
		return fmt.Errorf("synchronize cache: %w", err)
	}
	return nil
}

// writeExtentPooled borrows a session from the pool, writes the extent, and
// returns the session.
func (p *Exporter) writeExtentPooled(ctx context.Context, pool *initiator.Pool, m *common.Manifest, name string, reader io.Reader) error {
	sess, err := pool.Get(ctx)
	if err != nil {
		return fmt.Errorf("iscsi session for extent %q: %w", name, err)
	}
	err = p.writeExtent(ctx, sess, m, name, reader)
	pool.Put(sess, err == nil)
	return err
}

// openTarget reads the manifest record, dials the destination, reads its
// capacity, refuses the restore when the destination LUN is smaller than the
// captured image or uses a different block size, and returns a session pool.
func (p *Exporter) openTarget(ctx context.Context, record *integration.Record) (*common.Manifest, *initiator.Pool, error) {
	m, err := readManifest(record)
	if err != nil {
		return nil, nil, err
	}
	pool, sess, err := initiator.NewPool(ctx, p.cfg, p.concurrency)
	if err != nil {
		return nil, nil, fmt.Errorf("iscsi login to %s: %w", p.loc.Addr, err)
	}
	if sess.BlockSize != m.BlockSize {
		pool.Close()
		return nil, nil, fmt.Errorf("destination block size %d does not match image block size %d",
			sess.BlockSize, m.BlockSize)
	}
	if sess.Capacity() < m.Capacity {
		pool.Close()
		return nil, nil, fmt.Errorf("destination LUN is %d bytes, smaller than the image %d bytes; refusing restore",
			sess.Capacity(), m.Capacity)
	}
	// Return the probe session to the pool for the extent writers to reuse.
	pool.Put(sess, true)
	return m, pool, nil
}

// writeExtent streams one extent record back onto the LUN at its offset, in
// block-aligned, burst-sized WRITE(16) pieces. Memory is bounded by one chunk.
func (p *Exporter) writeExtent(ctx context.Context, sess *initiator.Session, m *common.Manifest, name string, reader io.Reader) error {
	idx, err := extentIndex(name)
	if err != nil {
		return err
	}
	offset, length := m.ExtentRange(idx)
	if offset%uint64(m.BlockSize) != 0 {
		return fmt.Errorf("extent %q offset %d not block-aligned", name, offset)
	}

	bs := uint64(m.BlockSize)
	lba := offset / bs
	chunkBlocks := uint64(sess.MaxTransferBlocks())
	chunk := make([]byte, chunkBlocks*bs)

	var written uint64
	for written < length {
		want := length - written
		if want > uint64(len(chunk)) {
			want = uint64(len(chunk))
		}
		// WRITE(16) transfers whole blocks; pad a partial final block with
		// zeros so the write is block-aligned.
		blocks := (want + bs - 1) / bs
		n := blocks * bs
		buf := chunk[:n]
		read, err := io.ReadFull(reader, buf[:want])
		if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
			return fmt.Errorf("read extent %q: %w", name, err)
		}
		if uint64(read) != want {
			return fmt.Errorf("extent %q short: got %d of %d bytes", name, read, want)
		}
		if n > want { // zero the padding tail
			for i := want; i < n; i++ {
				buf[i] = 0
			}
		}
		if err := sess.Write16(ctx, lba, buf); err != nil {
			return fmt.Errorf("write extent %q at lba %d: %w", name, lba, err)
		}
		lba += blocks
		written += want
	}
	return nil
}

func readManifest(record *integration.Record) (*common.Manifest, error) {
	var buf bytes.Buffer
	if record.Reader != nil {
		if _, err := io.Copy(&buf, record.Reader); err != nil {
			return nil, fmt.Errorf("read manifest: %w", err)
		}
	}
	var m common.Manifest
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if m.BlockSize == 0 || m.ExtentSize == 0 {
		return nil, fmt.Errorf("manifest missing block_size or extent_size")
	}
	return &m, nil
}

// isExtent reports whether name looks like "/lun-<n>/<hex>".
func isExtent(name string) bool {
	_, err := extentIndex(name)
	return err == nil
}

// extentIndex parses the extent index out of "/lun-<n>/<8-hex>".
func extentIndex(name string) (uint64, error) {
	parts := strings.Split(strings.TrimPrefix(name, "/"), "/")
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "lun-") {
		return 0, fmt.Errorf("not an extent path: %q", name)
	}
	var idx uint64
	if _, err := fmt.Sscanf(parts[1], "%x", &idx); err != nil {
		return 0, fmt.Errorf("not an extent path: %q", name)
	}
	return idx, nil
}
