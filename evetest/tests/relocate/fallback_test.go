// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package relocate_test

import (
	"testing"
	"time"

	// revive:disable:dot-imports
	. "github.com/onsi/gomega"

	"github.com/lf-edge/eve/evetest"
)

// TestRelocateFallsBackToSource verifies that a device which moved to a target
// that then never serves it a configuration goes back to the controller it
// came from, by itself, once the request's fallback window has passed.
//
// The target is healthy when the device probes it, so the device commits to
// the move; the target goes away while the device reboots into it. That is
// the case the fallback exists for: a target that worked a moment ago, or one
// whose operator removed the device record meanwhile.
//
// Network model
// -------------
//   - netmodels.SingleEthWithDHCP.
//
// Device configuration
// --------------------
//   - ethernet0 (mgmt+apps, DHCP), plus relocate.target with the shortest
//     fallback window EVE accepts.
//
// Phases
// ------
//  1. Start a target controller, allow the device onto it and set
//     relocate.target. The device probes the target and reboots to move.
//  2. Stop the target as soon as the console shows the device applying the
//     move, before it can reach the target.
//  3. The device reverts after the fallback window, reboots and comes back to
//     the primary controller under its original UUID, reporting the request
//     as failed.
//
// Test params
// -----------
//   - HYPERVISOR (defaults to KVM), FILESYSTEM (defaults to ext4), TPM
//     (defaults to true).
func TestRelocateFallsBackToSource(test *testing.T) {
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

	// Phase 1.
	target := evetest.StartSecondaryController("target", targetPort)
	defer target.Stop()
	onboarded := startOnboarding(t, device, target)
	request := toSecondary(nextCounter(), target)
	request.FallbackMin = minFallbackMin
	device.ApplyConfig(withRelocateTarget(device.GetConfig(), request), true, false)
	awaitRegistered(t, onboarded)
	evetest.Checkpoint("committed")

	// Phase 2.
	awaitConsoleLine(t, device, applyingLine(request.Counter), probeTimeout)
	target.Stop()
	evetest.Logger().Infof("Stopped %s while the device moves to it", target.Name())
	evetest.Checkpoint("target-gone")

	// Phase 3. Out to the target and back again.
	device.ExpectAdditionalReboots(tripReboots)
	fallbackTimeout := time.Duration(minFallbackMin)*time.Minute + moveTimeout
	awaitRelocateStatus(t, updates, fallbackTimeout,
		counterStatus(request.Counter)+" already failed")
	evetest.Checkpoint("back-on-primary")
}
