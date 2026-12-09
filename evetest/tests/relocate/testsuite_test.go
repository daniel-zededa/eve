// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package relocate_test covers relocation: a running, onboarded device moving
// from one controller to another, without a reinstall, when its controller
// sets the relocate.target config item.
//
// Every test moves the device between the harness's controller and a
// secondary controller with a CA of its own (evetest.StartSecondaryController),
// and those that complete a move bring the device back, so that the next test
// finds it on the primary controller again. Shared helpers are in
// helpers_test.go.
package relocate_test

import (
	"testing"

	"github.com/lf-edge/eve/evetest"
)

// TestRelocateSuite runs the relocation tests.
//
// The tests that use a single DHCP port share one device, first on the
// suite's filesystem (ext4 by default) and then, for the moves themselves, on
// ZFS, where the vault and its datasets have to be recreated rather than
// removed. TestRelocateWaitsForClusterDeletion comes last: it needs a second
// port and EVE-k, and skips unless HYPERVISOR is kubevirt.
//
// Subtests
// --------
//   - TestRelocateRoundTrip -- moves to a target with a CA of its own, and back.
//   - TestRelocateRejectsBadTarget -- stays put when the target is unreachable,
//     untrusted or does not know the device, and gives the request up.
//   - TestRelocateFallsBackToSource -- returns by itself when the target never
//     serves it a configuration.
//   - TestRelocateSurvivesReset -- completes a move it was reset in the middle of.
//   - TestRelocateWaitsForClusterDeletion -- holds the request while in a
//     cluster, and acts on it once the cluster is gone.
func TestRelocateSuite(test *testing.T) {
	evetest.Init(test)
	defer evetest.Close()

	evetest.DefineTestParameters(
		evetest.HypervisorParameter(),
		evetest.FilesystemParameter(),
		evetest.TPMParameter(),
	)

	onZFS := []evetest.TestParameterValue{
		{Key: evetest.FilesystemParameterKey, Value: evetest.FilesystemZFS},
	}
	evetest.RunTestSuite(
		evetest.TestCase{Test: TestRelocateRoundTrip},
		evetest.TestCase{Test: TestRelocateRejectsBadTarget},
		evetest.TestCase{Test: TestRelocateFallsBackToSource},
		evetest.TestCase{Test: TestRelocateSurvivesReset},
		evetest.TestCase{
			Test: TestRelocateRoundTrip,
			Variants: []evetest.TestVariant{
				{Name: "TestRelocateRoundTripOnZFS", Parameters: onZFS},
			},
		},
		evetest.TestCase{
			Test: TestRelocateSurvivesReset,
			Variants: []evetest.TestVariant{
				{Name: "TestRelocateSurvivesResetOnZFS", Parameters: onZFS},
			},
		},
		evetest.TestCase{Test: TestRelocateWaitsForClusterDeletion},
	)
}
