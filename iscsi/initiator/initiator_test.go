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
	"crypto/rand"
	"crypto/sha256"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestInitiatorAgainstTgt exercises login, READ CAPACITY, READ(16) and
// WRITE(16) against a real userspace tgt target on loopback.
//
// tgt needs root and the Linux kernel's loopback, which a developer macOS box
// does not have, so the test runs its real body inside a throwaway Docker
// container (golang + tgt). The outer invocation checks for Docker and the Go
// toolchain, spins the container with the module mounted, starts tgtd, and
// re-runs this same test inside with ISCSI_TEST_INPROC=1 set; that inner run
// does the actual protocol work against 127.0.0.1:3260 (container loopback,
// which sidesteps Docker-for-Mac's port-mapping NAT). When Docker or the image
// is unavailable the test skips with a clear message so `go test` stays green.
func TestInitiatorAgainstTgt(t *testing.T) {
	if os.Getenv("ISCSI_TEST_INPROC") == "1" {
		runInProcAgainstTgt(t)
		return
	}

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not found; skipping iSCSI round-trip test (install Docker to run it)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "info").CombinedOutput(); err != nil {
		t.Skipf("docker not usable (%v); skipping iSCSI round-trip test:\n%s", err, out)
	}
	// The test runs a Linux tgt image, so it needs a Linux Docker daemon. On a
	// Windows runner the daemon defaults to Windows containers and cannot run
	// the golang:bookworm image (docker run exits 125). Skip unless the daemon
	// reports OSType=linux rather than failing there.
	osType, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.OSType}}").Output()
	if err != nil || strings.TrimSpace(string(osType)) != "linux" {
		t.Skipf("docker daemon is not running Linux containers (OSType=%q); skipping iSCSI round-trip test",
			strings.TrimSpace(string(osType)))
	}

	moduleDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// go.mod lives one level up from the initiator package.
	moduleDir = parentDir(moduleDir)

	// Inside the container: start tgtd, create two file-backed LUNs, then run
	// this very test with ISCSI_TEST_INPROC=1. Go caches live under /work so a
	// read-only module mount is fine.
	script := `
set -e
export GOFLAGS=-mod=mod GOCACHE=/tmp/gocache GOMODCACHE=/tmp/gomod
mkdir -p /data
head -c 134217728 /dev/urandom > /data/src.img      # 128 MiB source
head -c 134217728 /dev/zero     > /data/dst.img      # 128 MiB zeroed dest
tgtd -f 2>/dev/null & sleep 2
tgtadm --lld iscsi --op new --mode target --tid 1 -T iqn.2026-11.io.plakar:test.src >/dev/null
tgtadm --lld iscsi --op new --mode logicalunit --tid 1 --lun 1 -b /data/src.img >/dev/null
tgtadm --lld iscsi --op bind --mode target --tid 1 -I ALL >/dev/null
tgtadm --lld iscsi --op new --mode target --tid 2 -T iqn.2026-11.io.plakar:test.dst >/dev/null
tgtadm --lld iscsi --op new --mode logicalunit --tid 2 --lun 1 -b /data/dst.img >/dev/null
tgtadm --lld iscsi --op bind --mode target --tid 2 -I ALL >/dev/null
cd /work
ISCSI_TEST_INPROC=1 go test -count=1 -timeout 90s -run TestInitiatorAgainstTgt -v ./initiator/
`
	args := []string{
		"run", "--rm",
		"-v", moduleDir + ":/work:ro",
		"-w", "/work",
		"golang:1.26-bookworm",
		"bash", "-c",
		"apt-get update >/dev/null 2>&1 && apt-get install -y --no-install-recommends tgt >/dev/null 2>&1 && " + script,
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Run()
	t.Logf("container output:\n%s", out.String())
	if err != nil {
		t.Fatalf("in-container iSCSI test failed: %v", err)
	}
}

// runInProcAgainstTgt is the real test body; it runs inside the container where
// tgt is reachable on loopback. It targets the two LUNs created by the harness.
func runInProcAgainstTgt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	const (
		addr = "127.0.0.1:3260"
		src  = "iqn.2026-11.io.plakar:test.src"
		dst  = "iqn.2026-11.io.plakar:test.dst"
	)

	// --- source: login, capacity, read a region ---------------------------
	ss, err := Dial(ctx, Config{Addr: addr, Target: src, LUN: 1})
	if err != nil {
		t.Fatalf("dial source: %v", err)
	}
	defer ss.Close()
	if err := ss.ReadCapacity(ctx); err != nil {
		t.Fatalf("read capacity source: %v", err)
	}
	t.Logf("source LUN: %s", ss.Summary())
	if ss.BlockSize == 0 || ss.TotalBlocks == 0 {
		t.Fatalf("bad capacity: bs=%d blocks=%d", ss.BlockSize, ss.TotalBlocks)
	}

	// Read the first 16 MiB in MaxTransferBlocks-sized READ(16)s and hash it.
	region := uint64(16 << 20)
	bs := uint64(ss.BlockSize)
	maxBlk := ss.MaxTransferBlocks()
	h := sha256.New()
	var readBytes uint64
	for lba := uint64(0); readBytes < region; {
		blocks := maxBlk
		if uint64(blocks)*bs > region-readBytes {
			blocks = uint32((region - readBytes) / bs)
		}
		data, err := ss.Read16(ctx, lba, blocks, nil)
		if err != nil {
			t.Fatalf("read16 at lba %d: %v", lba, err)
		}
		if len(data) != int(uint64(blocks)*bs) {
			t.Fatalf("short read at lba %d: got %d want %d", lba, len(data), uint64(blocks)*bs)
		}
		h.Write(data)
		lba += uint64(blocks)
		readBytes += uint64(blocks) * bs
	}
	srcHash := h.Sum(nil)

	// --- destination: login, write a known pattern, read it back ----------
	ds, err := Dial(ctx, Config{Addr: addr, Target: dst, LUN: 1})
	if err != nil {
		t.Fatalf("dial dest: %v", err)
	}
	defer ds.Close()
	if err := ds.ReadCapacity(ctx); err != nil {
		t.Fatalf("read capacity dest: %v", err)
	}

	// A block-aligned payload, not a multiple of the transfer size, to exercise
	// the R2T loop and a partial final transfer.
	payload := make([]byte, 1<<20+ds.BlockSize) // 1 MiB + one block
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	// Write it in MaxTransferBlocks chunks starting at LBA 0.
	wlbaStart := uint64(0)
	wbs := uint64(ds.BlockSize)
	wmax := uint64(ds.MaxTransferBlocks()) * wbs
	for off := uint64(0); off < uint64(len(payload)); off += wmax {
		end := off + wmax
		if end > uint64(len(payload)) {
			end = uint64(len(payload))
		}
		chunk := payload[off:end]
		if err := ds.Write16(ctx, wlbaStart+off/wbs, chunk); err != nil {
			t.Fatalf("write16 at off %d: %v", off, err)
		}
	}

	// Read it back and compare.
	readback := make([]byte, len(payload))
	for off := uint64(0); off < uint64(len(payload)); off += wmax {
		end := off + wmax
		if end > uint64(len(payload)) {
			end = uint64(len(payload))
		}
		blocks := uint32((end - off) / wbs)
		data, err := ds.Read16(ctx, wlbaStart+off/wbs, blocks, nil)
		if err != nil {
			t.Fatalf("readback at off %d: %v", off, err)
		}
		copy(readback[off:end], data)
	}
	if !bytes.Equal(readback, payload) {
		t.Fatalf("write/read round-trip mismatch over %d bytes", len(payload))
	}
	t.Logf("source region sha256=%x (16 MiB)", srcHash)
	t.Logf("write/read round-trip of %d bytes: OK", len(payload))

	// --- new-feature coverage against tgt --------------------------------
	checkDigests(t, ctx, addr, src)
	checkPool(t, ctx, addr, src, srcHash, region)
	checkReportLUNs(t, ctx, addr, src)
	checkDiscovery(t, ctx, addr)
	checkSyncCache(t, ctx, addr, dst)
}

// checkDigests logs in with CRC32C header+data digests and reads a region,
// confirming the digest framing round-trips (tgt supports CRC32C).
func checkDigests(t *testing.T, ctx context.Context, addr, target string) {
	s, err := Dial(ctx, Config{Addr: addr, Target: target, LUN: 1,
		WantHeaderDigest: true, WantDataDigest: true})
	if err != nil {
		t.Fatalf("dial with digests: %v", err)
	}
	defer s.Close()
	if err := s.ReadCapacity(ctx); err != nil {
		t.Fatalf("read capacity with digests: %v", err)
	}
	if _, err := s.Read16(ctx, 0, 8, nil); err != nil {
		t.Fatalf("read16 with digests: %v", err)
	}
	t.Logf("digests negotiated: header=%v data=%v (read OK)", s.HeaderDigest(), s.DataDigest())
	if !s.HeaderDigest() || !s.DataDigest() {
		t.Logf("note: target declined one or both digests; framing still OK")
	}
}

// checkPool reads the same region through a pool of sessions and verifies the
// hash matches the single-session read.
func checkPool(t *testing.T, ctx context.Context, addr, target string, wantHash []byte, region uint64) {
	pool, first, err := NewPool(ctx, Config{Addr: addr, Target: target, LUN: 1}, 4)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	defer pool.Close()
	bs := uint64(first.BlockSize)
	maxBlk := first.MaxTransferBlocks()
	pool.Put(first, true)

	h := sha256.New()
	for off := uint64(0); off < region; {
		s, err := pool.Get(ctx)
		if err != nil {
			t.Fatalf("pool get: %v", err)
		}
		blocks := maxBlk
		if uint64(blocks)*bs > region-off {
			blocks = uint32((region - off) / bs)
		}
		data, err := s.Read16(ctx, off/bs, blocks, nil)
		pool.Put(s, err == nil)
		if err != nil {
			t.Fatalf("pool read16: %v", err)
		}
		h.Write(data)
		off += uint64(blocks) * bs
	}
	if !bytes.Equal(h.Sum(nil), wantHash) {
		t.Fatalf("pool read hash != single-session hash")
	}
	t.Logf("pool read of %d bytes matches single-session hash", region)
}

func checkReportLUNs(t *testing.T, ctx context.Context, addr, target string) {
	s, err := Dial(ctx, Config{Addr: addr, Target: target, LUN: 1})
	if err != nil {
		t.Fatalf("dial for report luns: %v", err)
	}
	defer s.Close()
	luns, err := s.ReportLUNs(ctx)
	if err != nil {
		t.Fatalf("report luns: %v", err)
	}
	t.Logf("REPORT LUNS: %v", luns)
	found := false
	for _, l := range luns {
		if l == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("REPORT LUNS did not include LUN 1: %v", luns)
	}
}

func checkDiscovery(t *testing.T, ctx context.Context, addr string) {
	targets, err := Discover(ctx, Config{Addr: addr})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	t.Logf("SendTargets found %d target(s)", len(targets))
	var names []string
	for _, tg := range targets {
		names = append(names, tg.IQN)
	}
	joined := strings.Join(names, ",")
	if !strings.Contains(joined, "test.src") || !strings.Contains(joined, "test.dst") {
		t.Fatalf("discovery missing expected targets: %v", names)
	}
}

func checkSyncCache(t *testing.T, ctx context.Context, addr, target string) {
	s, err := Dial(ctx, Config{Addr: addr, Target: target, LUN: 1})
	if err != nil {
		t.Fatalf("dial for sync cache: %v", err)
	}
	defer s.Close()
	if err := s.ReadCapacity(ctx); err != nil {
		t.Fatalf("read capacity for sync cache: %v", err)
	}
	if err := s.SynchronizeCache(ctx); err != nil {
		t.Fatalf("synchronize cache: %v", err)
	}
	t.Logf("SYNCHRONIZE CACHE: OK")
}

func parentDir(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return p
}
