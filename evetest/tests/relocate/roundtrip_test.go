// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package relocate_test

import (
	"testing"

	// revive:disable:dot-imports
	. "github.com/onsi/gomega"

	"github.com/lf-edge/eve/evetest"
)

// TestRelocateRoundTrip verifies that a running, onboarded device moves to
// another controller when its current controller sets relocate.target, and
// back again, without being reinstalled.
//
// The target controller has a CA of its own, which the request carries, so
// the move also proves the device switches the root it trusts. Each move
// starts the device afresh against the new controller: it registers there,
// gets the UUID that controller gives it, opens a new vault and, with a TPM,
// escrows the new vault key there.
//
// Network model
// -------------
//   - netmodels.SingleEthWithDHCP -- both controllers are reached over the
//     management port; nothing in the network changes.
//
// Device configuration
// --------------------
//   - ethernet0 (mgmt+apps, DHCP), plus relocate.target as the test sets it.
//     The target controller serves the same configuration.
//
// Phases
// ------
//  1. Start the target controller and allow the device onto it.
//  2. Set relocate.target on the primary controller. The device probes the
//     target, which registers it there, then reboots and comes up reporting to
//     the target as an online device; with a TPM, it escrows its vault key
//     there.
//  3. Set relocate.target on the target controller, pointing back with the
//     harness CA as the root. The device comes back to the primary controller
//     under its original UUID, and reports the request that sent it away as
//     done.
//
// Test params
// -----------
//   - HYPERVISOR (defaults to KVM), FILESYSTEM (defaults to ext4), TPM
//     (defaults to true).
func TestRelocateRoundTrip(test *testing.T) {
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

	// Phase 1.
	target := evetest.StartSecondaryController("target", targetPort)
	defer target.Stop()

	// Phase 2.
	outCounter := nextCounter()
	devUUID := moveToSecondary(t, device, target, outCounter)
	evetest.Logger().Infof("Device moved to %s as %s", target.Server(), devUUID)
	evetest.Checkpoint("on-target")

	// Phase 3.
	device.ExpectAdditionalReboots(tripReboots)
	moveBack(t, device, target, devUUID, outCounter, "already done")
	evetest.Checkpoint("back-on-primary")
}
