// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package relocate_test

import (
	"testing"

	// revive:disable:dot-imports
	. "github.com/onsi/gomega"

	"github.com/lf-edge/eve/evetest"
)

// TestRelocateSurvivesReset verifies that a device reset while it applies a
// move at boot still completes the move.
//
// The move is applied early in boot, before the vault is opened: the device
// points itself at the target and clears what belonged to the old
// controller. Each step can be repeated, so a device reset part-way through
// redoes the remaining ones on its next boot. The reset is sent as soon as the
// console shows the device applying the move; how far it got by then depends
// on timing, so the test asserts the outcome, and logs whether the reset
// landed before the device finished applying.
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
//  1. Start a target controller, allow the device onto it and set
//     relocate.target. The device probes the target and reboots to move.
//  2. Hard-reset the device as soon as the console shows it applying the move.
//  3. The device comes up reporting to the target, as after an undisturbed
//     move.
//  4. Move it back to the primary controller.
//
// Test params
// -----------
//   - HYPERVISOR (defaults to KVM), FILESYSTEM (defaults to ext4), TPM
//     (defaults to true).
func TestRelocateSurvivesReset(test *testing.T) {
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
	log := evetest.Logger()

	// Phase 1.
	target := evetest.StartSecondaryController("target", targetPort)
	defer target.Stop()
	onboarded := startOnboarding(t, device, target)
	outCounter := nextCounter()
	device.ApplyConfig(withRelocateTarget(device.GetConfig(), toSecondary(outCounter, target)),
		true, false)
	devUUID := awaitRegistered(t, onboarded)
	serveDevice(device, target, devUUID)
	evetest.Checkpoint("committed")

	// Phase 2. Whether the interrupted boot counts as a restart depends on
	// where in it the reset lands, so the reboots of this trip cannot be
	// declared up front.
	device.DisableRebootAccounting("reset at an unpredictable point of a boot")
	line := applyingLine(outCounter)
	awaitConsoleLine(t, device, line, probeTimeout)
	device.HardReboot(false)
	evetest.Checkpoint("reset-during-apply")

	// Phase 3.
	awaitReportingTo(t, target, devUUID)
	if count := awaitConsoleLine(t, device, line, probeTimeout); count > 1 {
		log.Infof("The reset landed before the move was applied: applied %d times", count)
	} else {
		log.Infof("The reset landed after the move was applied")
	}
	evetest.Checkpoint("on-target")

	// Phase 4.
	moveBack(t, device, target, devUUID, outCounter, "already done")
	evetest.Checkpoint("back-on-primary")
}
