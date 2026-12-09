// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package relocate_test

import (
	"net"
	"strconv"
	"testing"
	"time"

	// revive:disable:dot-imports
	. "github.com/onsi/gomega"

	"github.com/lf-edge/eve/evetest"
)

// How long a device keeps retrying a target it cannot use before it gives the
// request up: five probes, two minutes apart, on config polls.
const giveUpTimeout = 15 * time.Minute

// TestRelocateRejectsBadTarget verifies that a device asked to move to a
// target it cannot use stays where it is, and says why through the status of
// relocate.target, for the three ways a request goes wrong in the field:
//
//   - the target cannot be reached;
//   - the target does not chain to the root the request gives;
//   - the target has no record of the device.
//
// The device must not reboot in any of them (Close audits that), and must
// give a request up after a bounded number of attempts.
//
// Network model
// -------------
//   - netmodels.SingleEthWithDHCP.
//
// Device configuration
// --------------------
//   - ethernet0 (mgmt+apps, DHCP), plus relocate.target as the test sets it.
//
// Phases
// ------
//  1. Point relocate.target at a port nothing listens on: the probe fails.
//  2. Start a target controller. Point relocate.target at it with the harness
//     CA as the root, which did not sign it: the probe fails.
//  3. Point relocate.target at it with its own root, without allowing the
//     device onto it: the probe fails, and after the last attempt the device
//     reports the request as failed and ignores it from then on.
//
// Test params
// -----------
//   - HYPERVISOR (defaults to KVM), FILESYSTEM (defaults to ext4), TPM
//     (defaults to true).
func TestRelocateRejectsBadTarget(test *testing.T) {
	evetestT := evetest.Init(test)
	defer evetest.Close()
	t := NewGomegaWithT(evetestT)

	evetest.DefineTestParameters(
		evetest.HypervisorParameter(),
		evetest.FilesystemParameter(),
		evetest.TPMParameter(),
	)
	device := setupDevice()
	device.ApplyConfig(baseConfig(), true, true)
	evetest.Checkpoint("setup-done")

	updates, stop := device.WatchDeviceInfo()
	defer stop()
	request := func(target relocateTarget) {
		device.ApplyConfig(withRelocateTarget(device.GetConfig(), target), true, false)
		awaitRelocateStatus(t, updates, probeTimeout,
			counterStatus(target.Counter)+": probe of "+target.Server+" failed (attempt 1/")
	}

	// Phase 1.
	request(relocateTarget{
		Counter: nextCounter(),
		Server: net.JoinHostPort(evetest.GetControllerHostname(),
			strconv.Itoa(targetPort+1)),
	})
	evetest.Checkpoint("unreachable-rejected")

	// Phase 2.
	target := evetest.StartSecondaryController("target", targetPort)
	defer target.Stop()
	wrongRoot := toSecondary(nextCounter(), target)
	wrongRoot.RootPEM = string(evetest.GetCACertPEM())
	request(wrongRoot)
	evetest.Checkpoint("wrong-root-rejected")

	// Phase 3.
	unknown := toSecondary(nextCounter(), target)
	request(unknown)
	awaitRelocateStatus(t, updates, giveUpTimeout,
		counterStatus(unknown.Counter)+" already failed")
	evetest.Checkpoint("unknown-device-given-up")
}
