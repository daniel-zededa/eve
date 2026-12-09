// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package evetest

import (
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	eveconfig "github.com/lf-edge/eve-api/go/config"
	eveinfo "github.com/lf-edge/eve-api/go/info"
	"github.com/lf-edge/eve/evetest/controller"
	"github.com/lf-edge/eve/evetest/utils"
	uuid "github.com/satori/go.uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// How long a secondary controller may take to start listening.
const secondaryControllerStartTimeout = 30 * time.Second

// SecondaryController is an additional Adam controller, run next to the
// harness's own one for tests that move a device from one controller to
// another, such as a relocation driven by the relocate.target config item.
//
// It listens on the primary controller's addresses and host name
// (GetControllerHostname), on a port of its own, so a device reaches it
// through every network model without any DNS or routing change: its server
// address is Server(). It has a CA of its own, so a device trusts it only
// once it is given RootCertPEM.
//
// The EdgeDevice helpers keep talking to the primary controller. What a
// device reports to a secondary controller is read through this type, under
// the UUID the secondary controller gave the device when it registered.
//
// A secondary controller lives for one test: Close stops whichever the test
// left running. Its database and logs stay in the test's artifact directory,
// under controller-<name>.
type SecondaryController struct {
	th     *TestHarness
	name   string
	port   uint16
	caCert *x509.Certificate
	client *controller.AdamClient

	// configVersion numbers the configurations applied through this
	// controller, independently of the primary controller's.
	configVersion int
}

// StartSecondaryController starts an additional Adam controller named name,
// listening on port. The name must be unique among the controllers the test
// has running, and the port must differ from GetControllerPort and from that
// of every other running secondary controller.
func StartSecondaryController(name string, port uint16) *SecondaryController {
	th := getTestHarness()
	if port == GetControllerPort() {
		th.t.Fatalf("Secondary controller %q: port %d is the primary controller's",
			name, port)
	}

	th.secondaryControllersM.Lock()
	defer th.secondaryControllersM.Unlock()
	for _, sc := range th.secondaryControllers {
		if sc.name == name || sc.port == port {
			th.t.Fatalf("Secondary controller %q (port %d) clashes with "+
				"running secondary controller %q (port %d)",
				name, port, sc.name, sc.port)
		}
	}

	caCert, caKey, err := utils.GenCARoot()
	if err != nil {
		th.t.Fatalf("Secondary controller %q: failed to generate a CA: %v", name, err)
	}
	runDir := filepath.Join(th.test.artifactDir, "controller-"+name)
	if err = os.MkdirAll(runDir, 0o755); err != nil {
		th.t.Fatalf("Secondary controller %q: failed to create %s: %v",
			name, runDir, err)
	}
	certDir := filepath.Join(runDir, "ca-cert")
	if err = os.MkdirAll(certDir, 0o755); err != nil {
		th.t.Fatalf("Secondary controller %q: failed to create %s: %v",
			name, certDir, err)
	}
	err = utils.OutputCertAndKey(caCert, caKey,
		filepath.Join(certDir, "ca.pem"), filepath.Join(certDir, "ca-key.pem"))
	if err != nil {
		th.t.Fatalf("Secondary controller %q: failed to write its CA: %v", name, err)
	}

	listenIPs := []net.IP{GetControllerIPv4(), GetControllerIPv6()}
	client := controller.NewAdamClient(
		th.log.WithField("component", "adam-"+name), runDir,
		GetControllerHostname(), listenIPs, port, caCert, caKey, nil)
	if err = client.Start(); err != nil {
		th.t.Fatalf("Secondary controller %q: failed to start Adam: %v", name, err)
	}
	// Adam takes a moment to start listening; have it ready before a test
	// talks to it, as the primary controller is by the time Setup returns.
	addr := net.JoinHostPort(GetControllerIPv4().String(), strconv.Itoa(int(port)))
	deadline := time.Now().Add(secondaryControllerStartTimeout)
	for {
		conn, dialErr := net.DialTimeout("tcp", addr, time.Second)
		if dialErr == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			_ = client.Stop()
			th.t.Fatalf("Secondary controller %q is not listening on %s: %v",
				name, addr, dialErr)
		}
		time.Sleep(250 * time.Millisecond)
	}
	sc := &SecondaryController{
		th:     th,
		name:   name,
		port:   port,
		caCert: caCert,
		client: client,
	}
	th.secondaryControllers = append(th.secondaryControllers, sc)
	th.log.Infof("Secondary controller %q is serving %s", name, sc.Server())
	return sc
}

// Name returns the name the controller was started with.
func (sc *SecondaryController) Name() string {
	return sc.name
}

// Server returns the controller's address as a device stores it in
// /config/server: host name and port.
func (sc *SecondaryController) Server() string {
	return net.JoinHostPort(GetControllerHostname(), strconv.Itoa(int(sc.port)))
}

// RootCertPEM returns the PEM encoding of the controller's own CA: the root a
// device has to trust to talk to it.
func (sc *SecondaryController) RootCertPEM() []byte {
	return utils.CertToPEM(sc.caCert)
}

// OnboardDevice tells the controller to accept the device: it allows the
// device's onboarding certificate and serial number, as a real controller
// does once a device record is created for them, and then blocks until the
// device registers itself with the controller, or ctx expires. It returns the
// UUID the controller gave the device.
//
// Nothing makes the device contact this controller: the caller does that, so
// OnboardDevice is typically run in its own goroutine.
func (sc *SecondaryController) OnboardDevice(ctx context.Context,
	dev *EdgeDevice) (uuid.UUID, error) {
	sc.th.devicesM.Lock()
	devState, found := sc.th.devices[dev.devName]
	if !found {
		sc.th.devicesM.Unlock()
		return uuid.Nil, fmt.Errorf("unknown device %q", dev.devName)
	}
	onboardCert, serial := devState.onboardCert, devState.serial
	sc.th.devicesM.Unlock()
	if onboardCert == nil || serial == "" {
		return uuid.Nil, fmt.Errorf("device %q has no onboarding identity", dev.devName)
	}
	return sc.client.OnboardDevice(ctx, onboardCert, serial)
}

// ApplyConfig publishes config for the device known to this controller as
// devUUID. The configuration is typically a copy of what the primary
// controller serves the device (EdgeDevice.GetConfig), adjusted by the test.
//
// Cipher contexts are dropped: they are bound to the primary controller's
// encryption certificate, which the device cannot use against this one.
func (sc *SecondaryController) ApplyConfig(devUUID uuid.UUID, config *EdgeDeviceConfig) {
	newConfig := config.Clone()
	sc.configVersion++
	newConfig.Id = &eveconfig.UUIDandVersion{
		Uuid:    devUUID.String(),
		Version: strconv.Itoa(sc.configVersion),
	}
	newConfig.ConfigTimestamp = timestamppb.New(time.Now())
	newConfig.setDefaultConfigProperties()
	newConfig.CipherContexts = nil

	ctx, cancel := context.WithTimeout(sc.th.ctx, adamApplyConfigTimeout)
	defer cancel()
	err := sc.client.ApplyDeviceConfig(ctx, devUUID, newConfig.EdgeDevConfig)
	if err != nil {
		sc.th.t.Fatalf("Secondary controller %q: failed to apply configuration "+
			"(version %d) for device %s: %v", sc.name, sc.configVersion, devUUID, err)
	}
}

// WatchDeviceInfo subscribes to the ZInfoDevice messages the device known to
// this controller as devUUID sends to it, starting with the latest one already
// received, if any. Call the returned function to stop watching.
func (sc *SecondaryController) WatchDeviceInfo(devUUID uuid.UUID) (
	updates <-chan *eveinfo.ZInfoDevice, stop func()) {
	rawCh := make(chan *eveinfo.ZInfoMsg, watchChannelBufSize)
	unsub, err := sc.client.SubscribeToDeviceInfoMsgsWithLatest(devUUID,
		func(msg *eveinfo.ZInfoMsg) bool {
			return msg.GetZtype() == eveinfo.ZInfoTypes_ZiDevice
		},
		rawCh,
	)
	if err != nil {
		sc.th.t.Fatalf("Secondary controller %q: failed to subscribe to info "+
			"messages of device %s: %v", sc.name, devUUID, err)
	}
	ch := make(chan *eveinfo.ZInfoDevice, watchChannelBufSize)
	go func() {
		defer close(ch)
		for msg := range rawCh {
			ch <- msg.GetDinfo()
		}
	}()
	return ch, unsub
}

// GetEscrowedStorageKeys returns the vault key the device known to this
// controller as devUUID escrowed with it, or nil if it has not done so.
func (sc *SecondaryController) GetEscrowedStorageKeys(devUUID uuid.UUID) ([]byte, error) {
	return sc.client.GetEscrowedStorageKeys(devUUID)
}

// Stop stops the controller. A device using it can no longer reach it. It is
// safe to call more than once.
func (sc *SecondaryController) Stop() {
	th := sc.th
	th.secondaryControllersM.Lock()
	for i, running := range th.secondaryControllers {
		if running == sc {
			th.secondaryControllers = append(th.secondaryControllers[:i],
				th.secondaryControllers[i+1:]...)
			break
		}
	}
	th.secondaryControllersM.Unlock()
	if err := sc.client.Stop(); err != nil {
		th.log.Warnf("Failed to stop secondary controller %q: %v", sc.name, err)
	}
}

// stopSecondaryControllers stops the secondary controllers the test left
// running.
func (th *TestHarness) stopSecondaryControllers() {
	th.secondaryControllersM.Lock()
	running := append([]*SecondaryController(nil), th.secondaryControllers...)
	th.secondaryControllersM.Unlock()
	for _, sc := range running {
		sc.Stop()
	}
}
