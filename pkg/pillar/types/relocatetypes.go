// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

// RelocateRequest is the decoded value of the relocate.target config item
// asking the node to move to another controller without a reinstall.
// The config item value is base64(JSON) of this struct.
type RelocateRequest struct {
	// Counter triggers the relocation, like the counter of other one-shot
	// commands (reboot, app restart, retry update): the node acts on a
	// value once, and the controller increases it to ask again, e.g. after
	// a failed attempt. The node remembers the last value it handled per
	// controller, as each controller counts on its own. Must be > 0.
	Counter uint32 `json:"counter"`
	// Server is the new controller, as written to /config/server
	// (host, host:port, or either prefixed with https://).
	Server string `json:"server"`
	// RootPEM optionally replaces /config/root-certificate.pem. Empty means
	// the new controller chains to the root the device already trusts.
	RootPEM string `json:"root_pem,omitempty"`
	// FallbackMin is how long the node waits for a config from the new
	// controller after the move before it reverts to the old one.
	FallbackMin int `json:"fallback_min,omitempty"`
}

const (
	// RelocateDefaultFallbackMin is used when fallback_min is not set.
	RelocateDefaultFallbackMin = 20
	// RelocateMinFallbackMin is the shortest accepted fallback window.
	RelocateMinFallbackMin = 5
	// RelocateMaxFallbackMin is the longest accepted fallback window.
	RelocateMaxFallbackMin = 24 * 60
)

var (
	relocateHostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
)

// ParseRelocateTarget decodes and validates a relocate.target value.
func ParseRelocateTarget(value string) (*RelocateRequest, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return nil, fmt.Errorf("relocate.target: not valid base64: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var t RelocateRequest
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("relocate.target: not valid JSON: %w", err)
	}
	if t.Counter == 0 {
		return nil, errors.New("relocate.target: counter must be set and greater than 0")
	}
	if err := validateRelocateServer(t.Server); err != nil {
		return nil, err
	}
	if t.RootPEM != "" {
		if err := validateRelocateRootPEM(t.RootPEM); err != nil {
			return nil, err
		}
	}
	switch {
	case t.FallbackMin == 0:
		t.FallbackMin = RelocateDefaultFallbackMin
	case t.FallbackMin < RelocateMinFallbackMin || t.FallbackMin > RelocateMaxFallbackMin:
		return nil, fmt.Errorf("relocate.target: fallback_min %d out of range [%d, %d]",
			t.FallbackMin, RelocateMinFallbackMin, RelocateMaxFallbackMin)
	}
	return &t, nil
}

func validateRelocateServer(server string) error {
	if server == "" {
		return errors.New("relocate.target: server is empty")
	}
	hostPort := strings.TrimPrefix(server, "https://")
	if strings.ContainsAny(hostPort, "/ \t\n") {
		return fmt.Errorf("relocate.target: server %q must be [https://]host[:port], without path", server)
	}
	host := hostPort
	if strings.Contains(hostPort, ":") {
		h, port, err := net.SplitHostPort(hostPort)
		if err != nil {
			return fmt.Errorf("relocate.target: server %q: %w", server, err)
		}
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("relocate.target: server %q has an invalid port", server)
		}
		host = h
	}
	if !relocateHostRe.MatchString(host) {
		return fmt.Errorf("relocate.target: server host %q is not a valid host name", host)
	}
	return nil
}

func validateRelocateRootPEM(rootPEM string) error {
	rest := []byte(rootPEM)
	count := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return fmt.Errorf("relocate.target: root_pem: %w", err)
		}
		count++
	}
	if count == 0 {
		return errors.New("relocate.target: root_pem holds no certificate")
	}
	return nil
}

// RelocateServerHost strips an optional https:// prefix, for comparing
// /config/server values written with and without a scheme.
func RelocateServerHost(server string) string {
	return strings.TrimPrefix(strings.TrimSpace(server), "https://")
}

// relocateTargetValidator accepts an empty value (no relocation requested)
// or a value ParseRelocateTarget accepts.
func relocateTargetValidator(value string) error {
	if value == "" {
		return nil
	}
	_, err := ParseRelocateTarget(value)
	return err
}
