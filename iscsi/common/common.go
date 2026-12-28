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

// Package common holds the pieces the iSCSI importer and exporter share: the
// location-URL parser, the on-snapshot manifest, and the extent layout.
package common

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/poolpOrg/plakar-integrations/iscsi/initiator"
)

// ExtentSize is the granularity at which a LUN is sliced into records: 1 GiB.
// A larger extent dedups coarser; a smaller one costs more records. The last
// extent holds the remainder.
const ExtentSize = 1 << 30

// MaxPoolSize caps the number of concurrent iSCSI sessions to one target, so a
// high MaxConcurrency does not open an unreasonable number of connections.
const MaxPoolSize = 8

// ManifestName is the pathname of the manifest record inside a snapshot.
const ManifestName = "/manifest.json"

// Manifest describes a captured LUN. It is stored as a JSON record so the
// exporter can validate the destination and reconstruct the extent layout
// without re-reading every record header.
type Manifest struct {
	Target      string `json:"target"`       // target IQN
	LUN         uint64 `json:"lun"`          // logical unit number
	BlockSize   uint32 `json:"block_size"`   // bytes per block, from READ CAPACITY
	TotalBlocks uint64 `json:"total_blocks"` // block count
	Capacity    uint64 `json:"capacity"`     // TotalBlocks * BlockSize, bytes
	ExtentSize  uint64 `json:"extent_size"`  // bytes per extent record
}

// NumExtents is the number of extent records for this manifest, the last one
// holding the remainder.
func (m *Manifest) NumExtents() uint64 {
	if m.ExtentSize == 0 {
		return 0
	}
	return (m.Capacity + m.ExtentSize - 1) / m.ExtentSize
}

// ExtentName is the record pathname for extent index i, e.g.
// "/lun-0/00000003".
func (m *Manifest) ExtentName(i uint64) string {
	return fmt.Sprintf("/lun-%d/%08x", m.LUN, i)
}

// ExtentRange returns the byte offset and length of extent i within the LUN.
func (m *Manifest) ExtentRange(i uint64) (offset, length uint64) {
	offset = i * m.ExtentSize
	length = m.ExtentSize
	if offset+length > m.Capacity {
		length = m.Capacity - offset
	}
	return offset, length
}

// Location is a parsed iscsi:// location.
type Location struct {
	Addr   string // host:port
	Target string // IQN
	LUN    uint64
}

// ParseLocation parses iscsi://host[:3260]/<iqn>[/<lun>].
//
// The IQN itself contains no slashes, so the path after the host is split on
// the first slash: everything before an optional final "/<digits>" is the IQN,
// and the trailing digits (if present) are the LUN. When no LUN is given it
// defaults to 0.
func ParseLocation(location string) (*Location, error) {
	u, err := url.Parse(location)
	if err != nil {
		return nil, fmt.Errorf("invalid location %q: %w", location, err)
	}
	if u.Scheme != "iscsi" {
		return nil, fmt.Errorf("location %q: expected scheme iscsi://", location)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("location %q: missing host", location)
	}

	addr := u.Host
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, initiator.DefaultPort)
	}

	p := strings.TrimPrefix(u.Path, "/")
	if p == "" {
		return nil, fmt.Errorf("location %q: missing target IQN", location)
	}

	target := p
	lun := uint64(0)
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		head, tail := p[:i], p[i+1:]
		if tail != "" {
			if n, err := strconv.ParseUint(tail, 10, 64); err == nil {
				target = head
				lun = n
			}
			// If the tail is not numeric it is part of the IQN; leave it in.
		}
	}
	if target == "" {
		return nil, fmt.Errorf("location %q: empty target IQN", location)
	}

	return &Location{Addr: addr, Target: target, LUN: lun}, nil
}

// Credentials extracts optional CHAP credentials from the connector config.
// The secret is read from the environment named by chap_secret_env (default
// ISCSI_CHAP_SECRET) in preference to a plaintext chap_secret value, so a
// secret need never appear on a command line or in a config file.
func Credentials(config map[string]string) (user, secret string) {
	user = config["chap_user"]

	env := config["chap_secret_env"]
	if env == "" {
		env = "ISCSI_CHAP_SECRET"
	}
	if v, ok := os.LookupEnv(env); ok && v != "" {
		return user, v
	}
	return user, config["chap_secret"]
}

// mutualSecret reads the optional mutual-CHAP secret (the one the target must
// prove it knows). Preferred from the environment named by
// chap_mutual_secret_env (default ISCSI_CHAP_MUTUAL_SECRET).
func mutualSecret(config map[string]string) string {
	env := config["chap_mutual_secret_env"]
	if env == "" {
		env = "ISCSI_CHAP_MUTUAL_SECRET"
	}
	if v, ok := os.LookupEnv(env); ok && v != "" {
		return v
	}
	return config["chap_mutual_secret"]
}

// InitiatorConfig builds an initiator.Config from a parsed location and the
// connector config map: CHAP (one-way and mutual), TLS, and digest options.
func InitiatorConfig(loc *Location, config map[string]string) (initiator.Config, error) {
	user, secret := Credentials(config)

	cfg := initiator.Config{
		Addr:         loc.Addr,
		Target:       loc.Target,
		LUN:          loc.LUN,
		CHAPUser:     user,
		CHAPSecret:   secret,
		MutualSecret: mutualSecret(config),
	}
	if cfg.MutualSecret != "" && (user == "" || secret == "") {
		return cfg, fmt.Errorf("mutual CHAP requires chap_user and chap_secret as well")
	}

	if v := config["use_tls"]; v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid use_tls value %q", v)
		}
		cfg.UseTLS = b
	}
	if v := config["tls_insecure_no_verify"]; v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid tls_insecure_no_verify value %q", v)
		}
		cfg.TLSInsecure = b
	}
	if v := config["header_digest"]; v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid header_digest value %q", v)
		}
		cfg.WantHeaderDigest = b
	}
	if v := config["data_digest"]; v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid data_digest value %q", v)
		}
		cfg.WantDataDigest = b
	}
	return cfg, nil
}
