// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package relocate

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	zcert "github.com/lf-edge/eve-api/go/certs"
	eveuuid "github.com/lf-edge/eve-api/go/eveuuid"
	"github.com/lf-edge/eve-api/go/register"
	"github.com/lf-edge/eve/pkg/pillar/base"
	"github.com/lf-edge/eve/pkg/pillar/controllerconn"
	"github.com/lf-edge/eve/pkg/pillar/hardware"
	"github.com/lf-edge/eve/pkg/pillar/types"
	uuid "github.com/satori/go.uuid"
	"google.golang.org/protobuf/proto"
)

const (
	probeRequestTimeout = 30 * time.Second
	probeSendTimeout    = 15 * time.Second
	probeDialTimeout    = 10 * time.Second
)

// ProbeResult describes a target controller that accepted this device.
type ProbeResult struct {
	// UUID is the device UUID the target controller returned.
	UUID uuid.UUID
}

// Probe checks, without changing anything on the device, that the target
// controller would accept it:
//  1. the target's certificate chain verifies against the new root (if
//     the request carries one) or the root the device trusts today;
//  2. the target accepts a registration of this device's certificate
//     (binding it to the device record pre-created by serial);
//  3. the target returns a UUID for the device certificate, in a response
//     signed by the target's signing certificate.
//
// keepAlive is called between steps so the caller's watchdog stays fed.
func Probe(log *base.LogObject, dns *types.DeviceNetworkStatus,
	t *types.RelocateRequest, keepAlive func()) (ProbeResult, error) {

	var res ProbeResult
	rootPEM := []byte(t.RootPEM)
	rootDesc := "the root in the request"
	if len(rootPEM) == 0 {
		b, err := os.ReadFile(types.RootCertFileName)
		if err != nil {
			return res, fmt.Errorf("read current root certificate: %w", err)
		}
		rootPEM = b
		rootDesc = "the current root"
	}

	c := controllerconn.NewClient(log, controllerconn.ClientOptions{
		AgentName:           "relocate",
		DeviceNetworkStatus: dns,
		NetworkSendTimeout:  probeSendTimeout,
		NetworkDialTimeout:  probeDialTimeout,
		DevSerial:           hardware.GetProductSerial(log),
		DevSoftSerial:       hardware.GetSoftSerial(log),
		ExtraRootCAsPEM:     []byte(t.RootPEM),
	})
	devCert, err := controllerconn.GetClientCert()
	if err != nil {
		return res, fmt.Errorf("load device certificate: %w", err)
	}
	devTLS, err := c.GetTLSConfig(&devCert)
	if err != nil {
		return res, fmt.Errorf("device TLS config: %w", err)
	}

	// 1. Certificate chain.
	c.TLSConfig = devTLS
	rv, err := send(c, controllerconn.URLPathString(t.Server, uuid.Nil, "certs"), nil)
	if code := httpCode(rv); code != http.StatusOK {
		return res, fmt.Errorf("GET certs from %s: HTTP %d: %v", t.Server, code, err)
	}
	if err := c.RemoveAndVerifyAuthContainer(&rv, true); err != nil {
		return res, fmt.Errorf("certs from %s: %w", t.Server, err)
	}
	var certs zcert.ZControllerCert
	if err := proto.Unmarshal(rv.RespContents, &certs); err != nil {
		return res, fmt.Errorf("certs from %s: %w", t.Server, err)
	}
	signer, err := controllerconn.VerifyLeavesCertChainWithRootPEM(log,
		certs.GetCerts(), true, rootPEM)
	if err != nil {
		return res, fmt.Errorf("certificate chain of %s does not verify against %s: %w",
			t.Server, rootDesc, err)
	}
	if err := c.StoreServerSigningCert(signer); err != nil {
		return res, fmt.Errorf("signing certificate of %s: %w", t.Server, err)
	}
	log.Noticef("RELOCATE: probe %s: certificate chain verifies against %s",
		t.Server, rootDesc)
	keepAlive()

	// 2. Register the device certificate (TLS with the onboarding cert,
	// as client selfRegister does).
	obCert, err := tls.LoadX509KeyPair(types.OnboardCertName, types.OnboardKeyName)
	if err != nil {
		return res, fmt.Errorf("load onboarding certificate: %w", err)
	}
	obTLS, err := c.GetTLSConfig(&obCert)
	if err != nil {
		return res, fmt.Errorf("onboarding TLS config: %w", err)
	}
	devPEM, err := os.ReadFile(types.DeviceCertName)
	if err != nil {
		return res, fmt.Errorf("read device certificate: %w", err)
	}
	regBody, err := proto.Marshal(&register.ZRegisterMsg{
		PemCert:    []byte(base64.StdEncoding.EncodeToString(devPEM)),
		Serial:     strings.TrimSpace(c.DevSerial),
		SoftSerial: strings.TrimSpace(c.DevSoftSerial),
	})
	if err != nil {
		return res, err
	}
	c.TLSConfig = obTLS
	rv, err = send(c, controllerconn.URLPathString(t.Server, uuid.Nil, "register"),
		bytes.NewBuffer(regBody))
	// A controller that already knows this device may refuse to register it
	// again, with 409 or 304 but also with 403 (Adam does). As in the
	// client's onboarding, a failed register is therefore not final: the
	// uuid call below decides, and the register error is reported only if
	// that fails too.
	var regErr error
	switch code := httpCode(rv); code {
	case http.StatusOK, http.StatusCreated:
		log.Noticef("RELOCATE: probe %s: registered serial %q", t.Server, c.DevSerial)
	case http.StatusForbidden:
		regErr = fmt.Errorf("%s has no device record for serial %q / soft serial %q (HTTP 403)",
			t.Server, c.DevSerial, c.DevSoftSerial)
	default:
		regErr = fmt.Errorf("register at %s: HTTP %d: %v", t.Server, code, err)
	}
	if regErr != nil {
		log.Noticef("RELOCATE: probe %s: %v; checking whether it knows this device already",
			t.Server, regErr)
	}
	keepAlive()

	// 3. UUID for the device certificate.
	uuidBody, err := proto.Marshal(&eveuuid.UuidRequest{})
	if err != nil {
		return res, err
	}
	c.TLSConfig = devTLS
	rv, err = send(c, controllerconn.URLPathString(t.Server, uuid.Nil, "uuid"),
		bytes.NewBuffer(uuidBody))
	if code := httpCode(rv); code != http.StatusOK {
		if regErr != nil {
			return res, regErr
		}
		return res, fmt.Errorf("%s returned no UUID for this device certificate: HTTP %d: %v",
			t.Server, code, err)
	}
	if err := c.RemoveAndVerifyAuthContainer(&rv, false); err != nil {
		return res, fmt.Errorf("uuid response from %s not signed by its signing certificate: %w",
			t.Server, err)
	}
	var ur eveuuid.UuidResponse
	if err := proto.Unmarshal(rv.RespContents, &ur); err != nil {
		return res, fmt.Errorf("uuid response from %s: %w", t.Server, err)
	}
	res.UUID, err = uuid.FromString(strings.TrimSpace(ur.GetUuid()))
	if err != nil {
		return res, fmt.Errorf("uuid response from %s: %w", t.Server, err)
	}
	log.Noticef("RELOCATE: probe %s: device UUID there is %s", t.Server, res.UUID)
	return res, nil
}

func send(c *controllerconn.Client, url string, body *bytes.Buffer) (
	controllerconn.SendRetval, error) {
	ctx, cancel := context.WithTimeout(context.Background(), probeRequestTimeout)
	defer cancel()
	return c.SendOnAllIntf(ctx, url, body, controllerconn.RequestOptions{
		BailOnHTTPErr: true,
	})
}

func httpCode(rv controllerconn.SendRetval) int {
	if rv.HTTPResp != nil {
		return rv.HTTPResp.StatusCode
	}
	return rv.LastHTTPStatusCode
}
