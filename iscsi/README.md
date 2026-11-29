# iSCSI Integration

## Overview

**iSCSI** carries SCSI storage commands over TCP/IP, exposing a remote block
device (a *LUN*) on a *target* as if it were a local disk. This integration
backs up and restores iSCSI LUNs directly: it speaks the iSCSI protocol itself
over a plain TCP connection, so it needs **no kernel iSCSI initiator, no
`open-iscsi`, and no agent** on either side.

This integration allows:

* **Block-level backup of a LUN into a Kloset repository:**
  The LUN is read over iSCSI and captured as a manifest plus a series of
  fixed-size extents, which deduplicate naturally across snapshots.

* **Restoration of a snapshot back onto an iSCSI LUN:**
  Each extent is written back in place at its original offset. The restore is
  refused if the destination LUN is smaller than the captured image.

The initiator is an in-house, ISC-licensed implementation. One connection per
session (concurrency comes from a pool of sessions, not MC/S) and
ErrorRecoveryLevel 0, with command-level reconnect/replay and NOP keepalive on
top. It supports `READ CAPACITY(10)` (falling back to `(16)` for LUNs beyond
2 TiB), `READ(16)`, `WRITE(16)`, `SYNCHRONIZE CACHE(16)`, `REPORT LUNS`,
SendTargets discovery, optional CRC32C header/data digests, and one-way or
mutual CHAP.

> **Caution:** backing up a LUN that is actively mounted and being written
> produces a crash-consistent image, not an application-consistent one.
> Restoring overwrites the destination LUN in place — make sure nothing else
> is using it.

## Configuration

- `location` (required): the LUN to read or write, as
  `iscsi://<host>[:3260]/<target-iqn>[/<lun>]`. The port defaults to `3260`
  and the LUN defaults to `0`.
- `chap_user` (optional): CHAP username (the target authenticates the initiator).
- `chap_secret` (optional): CHAP secret. Prefer `chap_secret_env` so the secret
  is not stored in configuration or passed on a command line.
- `chap_secret_env` (optional): name of the environment variable holding the
  CHAP secret (default `ISCSI_CHAP_SECRET`).
- `chap_mutual_secret` (optional): secret the target must prove it knows (mutual
  CHAP). Requires `chap_user`/`chap_secret` too. Prefer `chap_mutual_secret_env`.
- `chap_mutual_secret_env` (optional): environment variable for the mutual-CHAP
  secret (default `ISCSI_CHAP_MUTUAL_SECRET`).
- `header_digest` / `data_digest` (optional, default `false`): offer CRC32C
  header / data digests during login. The target may decline, in which case the
  session runs without them.
- `use_tls` (optional, default `false`): wrap the connection in TLS. Requires a
  TLS-capable target; **untested** — most targets serve cleartext on 3260.
- `tls_insecure_no_verify` (optional, default `false`): skip TLS certificate
  verification (testing only).

Backup opens up to `MaxConcurrency` sessions (capped at 8) and reads extents
concurrently; restore writes them concurrently and then issues SYNCHRONIZE
CACHE so the data is durable on the target. A dropped connection is
re-established and the command replayed. `iscsi` can also discover targets
(SendTargets) and enumerate LUNs (REPORT LUNS) at the initiator-library level.

## Examples

```bash
# Configure an iSCSI source (LUN 0 of target001 on a NAS)
$ plakar source add myLun iscsi://192.168.1.253:3260/iqn.2011-08.com.asustor:fs6812x-43d636.target001/0

# Back up the LUN
$ plakar at /tmp/example backup @myLun

# Configure an iSCSI destination
$ plakar destination add myLunDst iscsi://192.168.1.253:3260/iqn.2011-08.com.asustor:fs6812x-43d636.target001/0

# Restore a snapshot back onto the LUN
$ plakar at /tmp/example restore -to @myLunDst <snapid>
```

With CHAP, export the secret in the environment rather than writing it down:

```bash
$ export ISCSI_CHAP_SECRET=...
$ plakar source add myLun iscsi://host/iqn.example:target/0 chap_user=alice
```

## Snapshot layout

A captured LUN is one `/manifest.json` record (target IQN, LUN, block size,
capacity, extent size) and one record per extent, named `/lun-<lun>/<8-hex>`.
Each extent is `extent_size` bytes (1 GiB) except the last, which holds the
remainder. Extents are read and written lazily in `READ(16)`/`WRITE(16)`
chunks, so memory stays bounded regardless of LUN size.

## Testing

`go test ./...` runs the initiator against a userspace `tgt` target on
loopback, inside a throwaway Docker container (image `golang:1.26-bookworm`
plus `tgt`). When Docker or the image is unavailable the test **skips** with a
clear message, so the suite stays green without it.
