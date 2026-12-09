// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package relocate_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	// revive:disable:dot-imports
	. "github.com/onsi/gomega"

	eveconfig "github.com/lf-edge/eve-api/go/config"
	evecommon "github.com/lf-edge/eve-api/go/evecommon"
	eveinfo "github.com/lf-edge/eve-api/go/info"
	"github.com/lf-edge/eve/evetest"
	"github.com/lf-edge/eve/evetest/matchers"
	"github.com/lf-edge/eve/evetest/netmodels"
	uuid "github.com/satori/go.uuid"
)

const (
	devName = "edge-dev"

	// relocateKey is the config item that asks a device to move to another
	// controller. evetest's pinned pillar predates it, hence the literal.
	relocateKey = "relocate.target"

	// Port of the secondary controller every test moves the device to.
	targetPort = 4443

	// The shortest fallback window EVE accepts (types.RelocateMinFallbackMin).
	minFallbackMin = 5

	// How long the device has to act on a relocate.target it was given: it
	// probes the target on its next config poll.
	probeTimeout = 10 * time.Minute

	// How long a move may take, from the probe to the device reporting to the
	// target: a reboot, a fresh vault and onboarding. EVE-k also starts k3s
	// from scratch, but the device reports before that is done.
	moveTimeout = 25 * time.Minute

	// How many reboots a trip to another controller and back adds, as the
	// harness counts them: EVE's restart counter, which survives the move,
	// counts the boot onto the target as well as the one back.
	tripReboots = 2

	// How long a target keeps waiting for the device to register, which
	// covers the longest wait of any test before the device probes.
	onboardingTimeout = 90 * time.Minute
)

// relocateTarget is the value of the relocate.target config item, before it
// is encoded: JSON, then base64.
type relocateTarget struct {
	Counter     uint32 `json:"counter"`
	Server      string `json:"server"`
	RootPEM     string `json:"root_pem,omitempty"`
	FallbackMin int    `json:"fallback_min,omitempty"`
}

func (r relocateTarget) value() string {
	raw, err := json.Marshal(r)
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// lastCounter is the last relocation counter handed out; it starts at the
// time the suite starts, so that a device reused from an earlier run, which
// remembers the last counter it handled per controller, still acts on the
// next one.
var lastCounter = uint32(time.Now().Unix())

// nextCounter returns a relocation counter higher than any handed out
// before, as a controller would set it.
func nextCounter() uint32 {
	return atomic.AddUint32(&lastCounter, 1)
}

// counterStatus is how the device prefixes the relocate.target status of
// the request with this counter.
func counterStatus(counter uint32) string {
	return fmt.Sprintf("counter %d", counter)
}

// primaryServer is the primary controller's address as a device stores it.
func primaryServer() string {
	return net.JoinHostPort(evetest.GetControllerHostname(),
		strconv.Itoa(int(evetest.GetControllerPort())))
}

// backToPrimary is the request that moves a device to the primary controller.
func backToPrimary(counter uint32) relocateTarget {
	return relocateTarget{
		Counter: counter,
		Server:  primaryServer(),
		RootPEM: string(evetest.GetCACertPEM()),
	}
}

// toSecondary is the request that moves a device to target.
func toSecondary(counter uint32, target *evetest.SecondaryController) relocateTarget {
	return relocateTarget{
		Counter: counter,
		Server:  target.Server(),
		RootPEM: string(target.RootCertPEM()),
	}
}

// setupDevice sets up the single device every test but the cluster one uses,
// with the suite's hypervisor, filesystem and TPM, on one DHCP port.
func setupDevice() *evetest.EdgeDevice {
	evetest.Setup(
		evetest.RequireEdgeDevice{
			Name:              devName,
			WithHypervisor:    evetest.GetHypervisorParameterValue(),
			WithFilesystem:    evetest.GetFilesystemParameterValue(),
			WithTPM:           evetest.GetTPMParameterValue(),
			DeviceReusePolicy: evetest.ResetDeviceConfig,
		},
		evetest.RequireNetworkModel{NetworkModel: netmodels.SingleEthWithDHCP},
	)
	return evetest.GetEdgeDevice(devName)
}

// baseConfig is a device configuration with eth0 as the DHCP management port.
func baseConfig() *evetest.EdgeDeviceConfig {
	devConfig := evetest.NewEdgeDeviceConfig(devName)
	dhcpNet := devConfig.AddNetwork(evetest.DHCPNetworkConfig{
		NetworkType: evecommon.NetworkType_V4Only,
	})
	devConfig.AddNetworkAdapter(evetest.NetworkAdapterConfig{
		LogicalLabel:  "ethernet0",
		PhysicalLabel: "eth0",
		InterfaceName: "eth0",
		NetworkUUID:   dhcpNet,
		Usage:         evecommon.PhyIoMemberUsage_PhyIoUsageMgmtAndApps,
	})
	return devConfig
}

// withRelocateTarget returns config with relocate.target set to target, in
// place of any value it had.
func withRelocateTarget(config *evetest.EdgeDeviceConfig,
	target relocateTarget) *evetest.EdgeDeviceConfig {
	return withConfigItem(config, relocateKey, target.value())
}

// withoutRelocateTarget returns config without relocate.target.
func withoutRelocateTarget(config *evetest.EdgeDeviceConfig) *evetest.EdgeDeviceConfig {
	return withConfigItem(config, relocateKey, "")
}

// withConfigItem returns a copy of config with key set to value, or removed
// when value is empty.
func withConfigItem(config *evetest.EdgeDeviceConfig,
	key, value string) *evetest.EdgeDeviceConfig {
	newConfig := config.Clone()
	items := make([]*eveconfig.ConfigItem, 0, len(newConfig.ConfigItems)+1)
	for _, item := range newConfig.ConfigItems {
		if item.GetKey() != key {
			items = append(items, item)
		}
	}
	if value != "" {
		items = append(items, &eveconfig.ConfigItem{Key: key, Value: value})
	}
	newConfig.ConfigItems = items
	return newConfig
}

// relocateStatus returns what the device reports about relocate.target: EVE
// reports progress and outcome of a request as the item's error, prefixed with
// "RELOCATE: ". Empty when the device reports nothing for it.
func relocateStatus(info *eveinfo.ZInfoDevice) string {
	return info.GetConfigItemStatus().GetConfigItems()[relocateKey].GetError()
}

// awaitRelocateStatus waits for a ZInfoDevice on updates whose relocate.target
// status contains every one of parts.
func awaitRelocateStatus(t *WithT, updates <-chan *eveinfo.ZInfoDevice,
	timeout time.Duration, parts ...string) {
	log := evetest.Logger()
	desc := fmt.Sprintf("relocate.target status containing %q", parts)
	var last string
	t.Eventually(updates, timeout).Should(Receive(matchers.SatisfyPredicate(desc,
		func(info *eveinfo.ZInfoDevice) bool {
			status := relocateStatus(info)
			if status != last {
				// Each step of a request shows here, which is what tells why
				// one that never completes got stuck.
				log.Infof("relocate.target status: %q", status)
				last = status
			}
			for _, part := range parts {
				if !strings.Contains(status, part) {
					return false
				}
			}
			return true
		})))
}

// startOnboarding allows the device onto target in the background, the way a
// device record created in the target cluster does. The returned channel
// yields the UUID target gives the device once the device registers there,
// which it does when it probes target.
func startOnboarding(t *WithT, device *evetest.EdgeDevice,
	target *evetest.SecondaryController) <-chan uuid.UUID {
	ch := make(chan uuid.UUID, 1)
	ctx, cancel := context.WithTimeout(context.Background(), onboardingTimeout)
	go func() {
		defer cancel()
		devUUID, err := target.OnboardDevice(ctx, device)
		if err != nil {
			evetest.Logger().Errorf("Device never registered with %s: %v",
				target.Name(), err)
			close(ch)
			return
		}
		ch <- devUUID
	}()
	return ch
}

// awaitRegistered waits for the device to register with the target that
// onboarded was returned for, and returns the UUID it got there.
func awaitRegistered(t *WithT, onboarded <-chan uuid.UUID) uuid.UUID {
	return awaitRegisteredWithin(t, onboarded, probeTimeout)
}

// awaitRegisteredWithin is awaitRegistered with a timeout of the caller's.
func awaitRegisteredWithin(t *WithT, onboarded <-chan uuid.UUID,
	timeout time.Duration) uuid.UUID {
	var devUUID uuid.UUID
	t.Eventually(onboarded, timeout).Should(Receive(&devUUID),
		"the device did not register with the target")
	t.Expect(devUUID).NotTo(Equal(uuid.Nil), "the device did not register with the target")
	return devUUID
}

// moveToSecondary asks the device, through the primary controller, to move to
// target, and waits until it reports to target. It returns the UUID the
// device has there.
func moveToSecondary(t *WithT, device *evetest.EdgeDevice,
	target *evetest.SecondaryController, counter uint32) uuid.UUID {
	onboarded := startOnboarding(t, device, target)
	device.ApplyConfig(withRelocateTarget(device.GetConfig(), toSecondary(counter, target)),
		true, false)
	devUUID := awaitRegistered(t, onboarded)
	serveDevice(device, target, devUUID)
	awaitReportingTo(t, target, devUUID)
	return devUUID
}

// serveDevice gives target a configuration for the device known to it as
// devUUID: the one the primary controller serves, without the request to
// move. A real target serves the configuration of the device record created
// for the device; without one, the device would wait for it, and fall back.
func serveDevice(device *evetest.EdgeDevice, target *evetest.SecondaryController,
	devUUID uuid.UUID) {
	target.ApplyConfig(devUUID, withoutRelocateTarget(device.GetConfig()))
}

// awaitReportingTo waits until the device known to target as devUUID reports
// to it, which it does only once it has rebooted, opened a fresh vault and
// fetched its configuration from target. With a TPM, it also waits for the
// device to escrow the new vault key with target.
func awaitReportingTo(t *WithT, target *evetest.SecondaryController, devUUID uuid.UUID) {
	updates, stop := target.WatchDeviceInfo(devUUID)
	defer stop()
	t.Eventually(updates, moveTimeout).Should(Receive(matchers.SatisfyPredicate(
		fmt.Sprintf("device %s reporting to %s", devUUID, target.Name()),
		func(info *eveinfo.ZInfoDevice) bool {
			return info.GetState() == eveinfo.ZDeviceState_ZDEVICE_STATE_ONLINE
		})))
	if !evetest.GetTPMParameterValue() {
		return
	}
	t.Eventually(func() []byte {
		keys, _ := target.GetEscrowedStorageKeys(devUUID)
		return keys
	}, 10*time.Minute, 10*time.Second).ShouldNot(BeEmpty(),
		"the device did not escrow its vault key with %s", target.Name())
}

// moveBack asks the device, through target, to move back to the primary
// controller, and waits until it reports there again. The caller declares
// the reboots of the trip (tripReboots). A device back on the
// primary controller fetches the configuration that sent it away, whose
// counter it has handled: wantStatus is how it reports that, e.g. "already done".
func moveBack(t *WithT, device *evetest.EdgeDevice, target *evetest.SecondaryController,
	devUUID uuid.UUID, outCounter uint32, wantStatus string) {
	updates, stop := device.WatchDeviceInfo()
	defer stop()
	targetUpdates, stopTarget := target.WatchDeviceInfo(devUUID)
	defer stopTarget()
	backCounter := nextCounter()
	target.ApplyConfig(devUUID,
		withRelocateTarget(device.GetConfig(), backToPrimary(backCounter)))
	// The device says on the target how the request goes, up to leaving it.
	awaitRelocateStatus(t, targetUpdates, probeTimeout, counterStatus(backCounter)+": probe ok")
	awaitRelocateStatus(t, updates, moveTimeout, counterStatus(outCounter), wantStatus)
}

// awaitConsoleLine waits until the device's serial console shows line, and
// returns how many times it does.
func awaitConsoleLine(t *WithT, device *evetest.EdgeDevice, line string,
	timeout time.Duration) int {
	var count int
	t.Eventually(func() int {
		out, err := device.ConsoleOutput()
		if err != nil {
			return 0
		}
		count = strings.Count(out, line)
		return count
	}, timeout, time.Second).Should(BeNumerically(">", 0),
		"the console never showed %q", line)
	return count
}

// applyingLine is what onboot.sh prints when it applies a committed move.
func applyingLine(counter uint32) string {
	return fmt.Sprintf("RELOCATE: counter %d: applying committed", counter)
}
