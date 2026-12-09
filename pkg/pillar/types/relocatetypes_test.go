// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"testing"
	"time"
)

func encodeRelocate(t *testing.T, js string) string {
	t.Helper()
	return base64.StdEncoding.EncodeToString([]byte(js))
}

func selfSignedPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "relocate test root"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestParseRelocateTargetValid(t *testing.T) {
	got, err := ParseRelocateTarget(encodeRelocate(t,
		`{"counter":1,"server":"zedcloud.gmwtus.zededa.net"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Counter != 1 || got.Server != "zedcloud.gmwtus.zededa.net" {
		t.Errorf("wrong decode: %+v", got)
	}
	if got.FallbackMin != RelocateDefaultFallbackMin {
		t.Errorf("FallbackMin = %d, want default %d", got.FallbackMin, RelocateDefaultFallbackMin)
	}
}

func TestParseRelocateTargetWithPortAndRoot(t *testing.T) {
	root := selfSignedPEM(t)
	js := `{"counter":4294967295,"server":"controller.example.com:8443","fallback_min":7,"root_pem":` +
		jsonString(root) + `}`
	got, err := ParseRelocateTarget(encodeRelocate(t, js))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.FallbackMin != 7 || got.RootPEM != root {
		t.Errorf("wrong decode: %+v", got)
	}
}

func TestParseRelocateTargetInvalid(t *testing.T) {
	cases := map[string]string{
		"not base64":       "%%%",
		"not json":         encodeRelocate(t, `not json`),
		"unknown field":    encodeRelocate(t, `{"counter":1,"server":"a.b","extra":1}`),
		"missing counter":  encodeRelocate(t, `{"server":"a.b"}`),
		"zero counter":     encodeRelocate(t, `{"counter":0,"server":"a.b"}`),
		"negative counter": encodeRelocate(t, `{"counter":-1,"server":"a.b"}`),
		"counter too big":  encodeRelocate(t, `{"counter":4294967296,"server":"a.b"}`),
		"string counter":   encodeRelocate(t, `{"counter":"1","server":"a.b"}`),
		"old string id":    encodeRelocate(t, `{"id":"r1","server":"a.b"}`),
		"missing server":   encodeRelocate(t, `{"counter":1}`),
		"server http":      encodeRelocate(t, `{"counter":1,"server":"http://a.b"}`),
		"server path":      encodeRelocate(t, `{"counter":1,"server":"a.b/x"}`),
		"server bad port":  encodeRelocate(t, `{"counter":1,"server":"a.b:99999"}`),
		"server bad host":  encodeRelocate(t, `{"counter":1,"server":"-a.b"}`),
		"fallback too low": encodeRelocate(t, `{"counter":1,"server":"a.b","fallback_min":1}`),
		"root not pem":     encodeRelocate(t, `{"counter":1,"server":"a.b","root_pem":"junk"}`),
	}
	for name, value := range cases {
		if _, err := ParseRelocateTarget(value); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestParseRelocateTargetHTTPSPrefix(t *testing.T) {
	got, err := ParseRelocateTarget(encodeRelocate(t,
		`{"counter":1,"server":"https://zedcloud.alpha.zededa.net"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if RelocateServerHost(got.Server) != "zedcloud.alpha.zededa.net" {
		t.Errorf("RelocateServerHost(%q) = %q", got.Server, RelocateServerHost(got.Server))
	}
}

func TestRelocateTargetValidatorAcceptsEmpty(t *testing.T) {
	if err := relocateTargetValidator(""); err != nil {
		t.Errorf("empty value must be accepted: %v", err)
	}
}

// jsonString quotes s as a JSON string literal (PEM contains newlines).
func jsonString(s string) string {
	out := []byte{'"'}
	for _, r := range s {
		switch r {
		case '\n':
			out = append(out, '\\', 'n')
		case '"':
			out = append(out, '\\', '"')
		case '\\':
			out = append(out, '\\', '\\')
		default:
			out = append(out, string(r)...)
		}
	}
	return string(append(out, '"'))
}
