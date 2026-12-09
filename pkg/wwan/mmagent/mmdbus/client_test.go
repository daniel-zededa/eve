// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package mmdbus

import (
	"testing"

	"github.com/godbus/dbus/v5"
	"github.com/lf-edge/eve/pkg/pillar/types"
)

// expectedBearerPropSignatures lists the D-Bus type that ModemManager expects for each
// bearer property we send (see MMBearerProperties in libmm-glib). ModemManager does
// not reject a value of the wrong type, it logs GLib-CRITICAL and uses the default,
// so a type mismatch silently drops the setting. Every key we send must be listed here.
var expectedBearerPropSignatures = map[string]string{
	"apn":           "s",
	"user":          "s",
	"password":      "s",
	"allowed-auth":  "u", // MMBearerAllowedAuth
	"ip-type":       "u", // MMBearerIpFamily
	"allow-roaming": "b",
}

func checkBearerPropSignatures(t *testing.T, name string, props map[string]interface{}) {
	t.Helper()
	for key, value := range props {
		expSig, known := expectedBearerPropSignatures[key]
		if !known {
			t.Errorf("%s: property %q has no expected D-Bus signature, "+
				"add it to expectedBearerPropSignatures", name, key)
			continue
		}
		sig := dbus.MakeVariant(value).Signature().String()
		if sig != expSig {
			t.Errorf("%s: property %q is sent as D-Bus type %q (Go %T), "+
				"ModemManager expects %q", name, key, sig, value, expSig)
		}
	}
	if sig := dbus.MakeVariant(props).Signature().String(); sig != "a{sv}" {
		t.Errorf("%s: properties are sent as D-Bus type %q, expected a{sv}", name, sig)
	}
}

func TestBearerPropsDBusTypes(t *testing.T) {
	authProtocols := []types.WwanAuthProtocol{
		types.WwanAuthProtocolNone,
		types.WwanAuthProtocolPAP,
		types.WwanAuthProtocolCHAP,
		types.WwanAuthProtocolPAPAndCHAP,
	}
	ipTypes := []types.WwanIPType{
		types.WwanIPTypeUnspecified,
		types.WwanIPTypeIPv4,
		types.WwanIPTypeIPv4AndIPv6,
		types.WwanIPTypeIPv6,
	}
	for _, authProto := range authProtocols {
		for _, ipType := range ipTypes {
			var args ConnectionArgs
			args.APN = "data.apn"
			args.AuthProtocol = authProto
			args.IPType = ipType
			args.AttachAPN = "attach.apn"
			args.AttachAuthProtocol = authProto
			args.AttachIPType = ipType
			args.DecryptedUsername = "user"
			args.DecryptedPassword = "pass" //pragma: allowlist secret
			args.DecryptedAttachUsername = "attach-user"
			args.DecryptedAttachPassword = "attach-pass" //pragma: allowlist secret
			name := string(authProto) + "/" + string(ipType)
			checkBearerPropSignatures(t, "attach "+name, attachBearerProps(args))
			checkBearerPropSignatures(t, "connect "+name, connectBearerProps(args))
		}
	}
}

func TestBearerPropsValues(t *testing.T) {
	var args ConnectionArgs
	args.APN = "data.apn"
	args.AuthProtocol = types.WwanAuthProtocolPAP
	args.IPType = types.WwanIPTypeIPv4AndIPv6
	args.ForbidRoaming = true
	args.DecryptedUsername = "user"
	args.DecryptedPassword = "pass" //pragma: allowlist secret
	args.AttachAPN = "attach.apn"
	args.AttachAuthProtocol = types.WwanAuthProtocolCHAP
	args.AttachIPType = types.WwanIPTypeIPv6

	conn := connectBearerProps(args)
	if conn["apn"] != "data.apn" {
		t.Errorf("connect apn = %v", conn["apn"])
	}
	if conn["allowed-auth"] != uint32(BearerAllowedAuthPap) {
		t.Errorf("connect allowed-auth = %v, expected PAP", conn["allowed-auth"])
	}
	if conn["ip-type"] != uint32(BearerIPFamilyIPv4v6) {
		t.Errorf("connect ip-type = %v, expected IPv4v6", conn["ip-type"])
	}
	if conn["allow-roaming"] != false {
		t.Errorf("connect allow-roaming = %v, expected false", conn["allow-roaming"])
	}
	if conn["user"] != "user" || conn["password"] != "pass" {
		t.Errorf("connect credentials not set: %v", conn)
	}

	attach := attachBearerProps(args)
	if attach["apn"] != "attach.apn" {
		t.Errorf("attach apn = %v", attach["apn"])
	}
	if attach["allowed-auth"] != uint32(BearerAllowedAuthChap) {
		t.Errorf("attach allowed-auth = %v, expected CHAP", attach["allowed-auth"])
	}
	if attach["ip-type"] != uint32(BearerIPFamilyIPv6) {
		t.Errorf("attach ip-type = %v, expected IPv6", attach["ip-type"])
	}
	// No attach credentials provided: they must not be sent.
	if _, ok := attach["user"]; ok {
		t.Errorf("attach user set without credentials: %v", attach)
	}
	if _, ok := attach["password"]; ok {
		t.Errorf("attach password set without credentials: %v", attach)
	}
	// Unspecified IP type: ip-type must be omitted.
	args.IPType = types.WwanIPTypeUnspecified
	if _, ok := connectBearerProps(args)["ip-type"]; ok {
		t.Errorf("connect ip-type set for unspecified IP type")
	}
}

func TestWwanAuthProtocolToBearerAllowedAuth(t *testing.T) {
	tests := map[types.WwanAuthProtocol]uint32{
		types.WwanAuthProtocolNone:       BearerAllowedAuthNone,
		types.WwanAuthProtocolPAP:        BearerAllowedAuthPap,
		types.WwanAuthProtocolCHAP:       BearerAllowedAuthChap,
		types.WwanAuthProtocolPAPAndCHAP: BearerAllowedAuthPap | BearerAllowedAuthChap,
		"bogus":                          BearerAllowedAuthUnknown,
	}
	for authProto, expected := range tests {
		got := wwanAuthProtocolToBearerAllowedAuth(authProto)
		if got != expected {
			t.Errorf("%q: got %d, expected %d", authProto, got, expected)
		}
	}
}
