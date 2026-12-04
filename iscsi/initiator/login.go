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
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"fmt"
)

// --- text key negotiation ------------------------------------------------

func keytext(keys map[string]string, order []string) []byte {
	var b bytes.Buffer
	for _, k := range order {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(keys[k])
		b.WriteByte(0)
	}
	return b.Bytes()
}

func parseKeys(data []byte) map[string]string {
	m := map[string]string{}
	for _, kv := range bytes.Split(data, []byte{0}) {
		if len(kv) == 0 {
			continue
		}
		if i := bytes.IndexByte(kv, '='); i > 0 {
			m[string(kv[:i])] = string(kv[i+1:])
		}
	}
	return m
}

// stageTransit builds the login-flags byte for a stage transition with the T
// (transit) bit set: T | CSG | NSG.
func stageTransit(csg, nsg byte) byte { return 0x80 | (csg << 2) | nsg }

// doLogin runs the two-stage login (security then operational), selecting the
// security exchange based on the configured auth. sessionType is "Normal" or
// "Discovery"; a discovery session skips the operational tuning it does not need.
func (s *Session) doLogin(sessionType string) error {
	sec := map[string]string{
		"InitiatorName": s.cfg.initiatorName(),
		"SessionType":   sessionType,
	}
	secOrder := []string{"InitiatorName", "SessionType", "TargetName", "AuthMethod"}
	if sessionType == "Normal" {
		sec["TargetName"] = s.cfg.Target
	}

	if s.cfg.CHAPUser != "" && s.cfg.CHAPSecret != "" {
		sec["AuthMethod"] = "CHAP"
		if err := s.loginCHAP(sec, secOrder); err != nil {
			return fmt.Errorf("login security (CHAP): %w", err)
		}
	} else {
		sec["AuthMethod"] = "None"
		if err := s.login(stageTransit(0, 1), sec, secOrder); err != nil {
			return fmt.Errorf("login security: %w", err)
		}
	}

	// Operational negotiation -> full feature phase.
	op := map[string]string{
		"HeaderDigest":             digestOffer(s.cfg.WantHeaderDigest),
		"DataDigest":               digestOffer(s.cfg.WantDataDigest),
		"MaxRecvDataSegmentLength": fmt.Sprintf("%d", s.maxRecvDataSegmentLength),
		"DefaultTime2Wait":         "2",
		"DefaultTime2Retain":       "0",
		"ErrorRecoveryLevel":       "0",
	}
	opOrder := []string{"HeaderDigest", "DataDigest", "MaxRecvDataSegmentLength"}
	if sessionType == "Normal" {
		op["MaxBurstLength"] = "262144"
		op["FirstBurstLength"] = "65536"
		op["InitialR2T"] = "Yes"
		op["ImmediateData"] = "No"
		op["MaxConnections"] = "1"
		op["DataPDUInOrder"] = "Yes"
		op["DataSequenceInOrder"] = "Yes"
		op["MaxOutstandingR2T"] = "1"
		opOrder = append(opOrder, "MaxBurstLength", "FirstBurstLength", "InitialR2T",
			"ImmediateData", "MaxConnections", "DataPDUInOrder", "DataSequenceInOrder",
			"MaxOutstandingR2T")
	}
	opOrder = append(opOrder, "DefaultTime2Wait", "DefaultTime2Retain", "ErrorRecoveryLevel")

	resp := map[string]string{}
	if err := s.loginCollect(stageTransit(1, 3), op, opOrder, resp); err != nil {
		return fmt.Errorf("login operational: %w", err)
	}
	// Digests are enabled only if the target also agreed to CRC32C. Enable them
	// strictly after login completes so the login PDUs themselves carry none.
	s.headerDigest = resp["HeaderDigest"] == "CRC32C"
	s.dataDigest = resp["DataDigest"] == "CRC32C"
	return nil
}

func digestOffer(want bool) string {
	if want {
		// Offer CRC32C first but allow None so a target that lacks it still logs in.
		return "CRC32C,None"
	}
	return "None"
}

// login sends one Login Request and drains responses until the T bit settles.
func (s *Session) login(flags byte, keys map[string]string, order []string) error {
	return s.loginExchange(flags, keytext(keys, order), nil, nil)
}

// loginCollect is like login but records the final negotiated keys into out.
func (s *Session) loginCollect(flags byte, keys map[string]string, order []string, out map[string]string) error {
	return s.loginExchange(flags, keytext(keys, order), nil, out)
}

// loginExchange is the low-level login request/response loop. cont, if set,
// handles multi-PDU text exchanges (CHAP). Negotiated keys from every response
// are merged into out when out != nil.
func (s *Session) loginExchange(flags byte, data []byte, cont func(resp map[string]string) ([]byte, byte, error), out map[string]string) error {
	for {
		bhs := make([]byte, 48)
		bhs[0] = opLoginReq | 0x40 // Immediate
		bhs[1] = flags
		bhs[2], bhs[3] = 0x00, 0x00 // version-max, version-min
		copy(bhs[8:14], s.isid[:])
		binary.BigEndian.PutUint16(bhs[14:16], s.tsih)
		binary.BigEndian.PutUint32(bhs[16:20], s.itt)
		binary.BigEndian.PutUint32(bhs[24:28], s.cmdSN)
		binary.BigEndian.PutUint32(bhs[28:32], s.expStatSN)
		if err := s.sendPDU(bhs, data); err != nil {
			return err
		}

		rb, resp, err := s.recvPDURaw()
		if err != nil {
			return err
		}
		if rb[0]&0x3f == opReject {
			return fmt.Errorf("reject reason=0x%02x", rb[2])
		}
		if rb[0]&0x3f != opLoginResp {
			return fmt.Errorf("unexpected opcode 0x%02x", rb[0]&0x3f)
		}
		if status := uint16(rb[36])<<8 | uint16(rb[37]); status != 0 {
			return fmt.Errorf("login status 0x%04x", status)
		}
		s.tsih = binary.BigEndian.Uint16(rb[14:16])
		s.expStatSN = binary.BigEndian.Uint32(rb[24:28]) + 1
		keys := parseKeys(resp)
		if out != nil {
			for k, v := range keys {
				out[k] = v
			}
		}

		if rb[1]&0x80 != 0 { // transit bit set: stage done
			return nil // login PDUs are Immediate; they do not consume CmdSN
		}
		if cont == nil {
			return fmt.Errorf("login stalled: target did not transit")
		}
		next, nextFlags, err := cont(keys)
		if err != nil {
			return err
		}
		data = next
		flags = nextFlags
	}
}

// --- CHAP ----------------------------------------------------------------

// loginCHAP runs the security stage with CHAP. One-way by default; when
// cfg.MutualSecret is set we also challenge the target and verify its response.
func (s *Session) loginCHAP(sec map[string]string, order []string) error {
	stay := stageTransit(0, 1) &^ 0x80 // CSG0, NSG1, transit clear
	user := s.cfg.CHAPUser
	secret := s.cfg.CHAPSecret
	mutual := s.cfg.MutualSecret != ""

	var ourID byte
	var ourChallenge []byte
	step := 0
	cont := func(resp map[string]string) ([]byte, byte, error) {
		switch step {
		case 0:
			step = 1
			return keytext(map[string]string{"CHAP_A": "5"}, []string{"CHAP_A"}), stay, nil
		case 1:
			id, challenge, err := parseChallenge(resp)
			if err != nil {
				return nil, 0, err
			}
			respHash := chapResponse(id, secret, challenge)
			kv := map[string]string{
				"CHAP_N": user,
				"CHAP_R": "0x" + hex.EncodeToString(respHash),
			}
			order := []string{"CHAP_N", "CHAP_R"}
			if mutual {
				// Challenge the target in the same PDU.
				ourID = randByte()
				ourChallenge = randBytes(16)
				kv["CHAP_I"] = fmt.Sprintf("%d", ourID)
				kv["CHAP_C"] = "0x" + hex.EncodeToString(ourChallenge)
				order = append(order, "CHAP_I", "CHAP_C")
				step = 2
				// Stay in CSG0 (no transit yet): the target must still prove itself.
				return keytext(kv, order), stay, nil
			}
			step = 3
			return keytext(kv, order), stageTransit(0, 1), nil
		case 2:
			// Mutual: verify the target's CHAP_R against our challenge.
			tr, ok := resp["CHAP_R"]
			if !ok {
				return nil, 0, fmt.Errorf("mutual CHAP: target sent no CHAP_R")
			}
			got, err := decodeHexKey(tr)
			if err != nil {
				return nil, 0, fmt.Errorf("mutual CHAP: bad CHAP_R: %w", err)
			}
			want := chapResponse(ourID, s.cfg.MutualSecret, ourChallenge)
			if subtle.ConstantTimeCompare(got, want) != 1 {
				return nil, 0, fmt.Errorf("mutual CHAP: target authentication FAILED")
			}
			step = 3
			// Nothing more to send; transit to operational. The target already
			// has our response; send an empty transit PDU.
			return nil, stageTransit(0, 1), nil
		default:
			return nil, 0, fmt.Errorf("CHAP: unexpected extra exchange")
		}
	}
	return s.loginExchange(stay, keytext(sec, order), cont, nil)
}

func parseChallenge(resp map[string]string) (id byte, challenge []byte, err error) {
	idStr, ok := resp["CHAP_I"]
	if !ok {
		return 0, nil, fmt.Errorf("CHAP: missing CHAP_I")
	}
	chStr, ok := resp["CHAP_C"]
	if !ok {
		return 0, nil, fmt.Errorf("CHAP: missing CHAP_C")
	}
	if _, e := fmt.Sscanf(idStr, "%d", &id); e != nil {
		b, he := decodeHexKey(idStr)
		if he != nil || len(b) != 1 {
			return 0, nil, fmt.Errorf("CHAP: bad CHAP_I %q", idStr)
		}
		id = b[0]
	}
	challenge, err = decodeHexKey(chStr)
	if err != nil {
		return 0, nil, fmt.Errorf("CHAP: bad CHAP_C: %w", err)
	}
	return id, challenge, nil
}

func decodeHexKey(v string) ([]byte, error) {
	if len(v) >= 2 && (v[:2] == "0x" || v[:2] == "0X") {
		return hex.DecodeString(v[2:])
	}
	return hex.DecodeString(v)
}

func chapResponse(id byte, secret string, challenge []byte) []byte {
	h := md5.New()
	h.Write([]byte{id})
	h.Write([]byte(secret))
	h.Write(challenge)
	return h.Sum(nil)
}

func randByte() byte {
	var b [1]byte
	_, _ = rand.Read(b[:])
	return b[0]
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}
