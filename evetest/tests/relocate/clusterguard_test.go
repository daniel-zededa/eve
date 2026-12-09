// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package relocate_test

import (
	"testing"
	"time"

	// revive:disable:dot-imports
	. "github.com/onsi/gomega"

	eveconfig "github.com/lf-edge/eve-api/go/config"
	evecommon "github.com/lf-edge/eve-api/go/evecommon"
	"github.com/lf-edge/eve/evetest"
	"github.com/lf-edge/eve/evetest/netmodels"
)

// How long a single EVE-k node takes to form a cluster, and to leave it again.
const (
	clusterFormTimeout  = 30 * time.Minute
	clusterLeaveTimeout = 30 * time.Minute
)

// TestRelocateWaitsForClusterDeletion verifies that a device in an edge-node
// cluster does not move to another controller while it is in the cluster,
// and moves once the controller has taken it out of the cluster.
//
// A relocation moves a standalone node. A cluster is never moved as a whole:
// the operator deletes it first. A request that arrives while the node is
// still in a cluster, or still leaving one, is therefore not refused for
// good: the device holds it, says why in the status of relocate.target, and
// acts on the same request once the cluster is gone.
//
// EVE-k only: the test skips unless HYPERVISOR is kubevirt.
//
// Network model
// -------------
//   - netmodels.SeparateClusterPort -- a cluster needs a port of its own.
//
// Device configuration
// --------------------
//   - ethernet0 (mgmt+apps, DHCP), ethernet1 (cluster port, no IP).
//   - A single-node cluster, with the device as its bootstrap node.
//   - relocate.target as the test sets it.
//
// Phases
// ------
//  1. Form the single-node cluster.
//  2. Start a target controller, allow the device onto it and set
//     relocate.target. The device reports that it is in a cluster, and does
//     not even probe the target: nothing registers there.
//  3. Withdraw the cluster configuration, keeping relocate.target. The device
//     leaves the cluster, which reboots it, and then moves to the target.
//  4. Move it back to the primary controller.
//
// Test params
// -----------
//   - HYPERVISOR (must be kubevirt), FILESYSTEM (defaults to ext4), TPM
//     (defaults to true).
func TestRelocateWaitsForClusterDeletion(test *testing.T) {
	evetestT := evetest.Init(test)
	defer evetest.Close()
	t := NewGomegaWithT(evetestT)

	evetest.DefineTestParameters(
		evetest.HypervisorParameter(),
		evetest.FilesystemParameter(),
		evetest.TPMParameter(),
	)
	if evetest.GetHypervisorParameterValue() != evetest.HypervisorKubevirt {
		test.Skip("edge-node clusters need EVE-k; set HYPERVISOR to kubevirt")
	}
	evetest.Setup(
		evetest.RequireEdgeDevice{
			Name:              devName,
			WithHypervisor:    evetest.HypervisorKubevirt,
			WithFilesystem:    evetest.GetFilesystemParameterValue(),
			WithTPM:           evetest.GetTPMParameterValue(),
			DeviceReusePolicy: evetest.ResetDeviceConfig,
		},
		evetest.RequireNetworkModel{
			NetworkModel: netmodels.SeparateClusterPort(devName),
		},
	)
	device := evetest.GetEdgeDevice(devName)
	evetest.Checkpoint("setup-done")

	// Phase 1.
	clusterConfig := evetest.NewEdgeClusterConfig(
		eveconfig.ClusterType_CLUSTER_TYPE_REPLICATED_STORAGE,
		evetest.ClusterNode{
			DevName:          devName,
			ClusterIP:        evetest.IPAddressWithPrefix("10.244.244.2/24"),
			ClusterInterface: "ethernet1",
			BootstrapNode:    true,
		},
	)
	dhcpNet := clusterConfig.AddNetwork(evetest.DHCPNetworkConfig{
		NetworkType: evecommon.NetworkType_V4Only,
	})
	noIPNet := clusterConfig.AddNetwork(evetest.NoIPNetworkConfig{})
	clusterConfig.AddNetworkAdapter(evetest.NetworkAdapterConfig{
		LogicalLabel:  "ethernet0",
		PhysicalLabel: "eth0",
		InterfaceName: "eth0",
		NetworkUUID:   dhcpNet,
		Usage:         evecommon.PhyIoMemberUsage_PhyIoUsageMgmtAndApps,
	})
	clusterConfig.AddNetworkAdapter(evetest.NetworkAdapterConfig{
		LogicalLabel:  "ethernet1",
		PhysicalLabel: "eth1",
		InterfaceName: "eth1",
		NetworkUUID:   noIPNet,
		Usage:         evecommon.PhyIoMemberUsage_PhyIoUsageShared,
	})
	cluster := evetest.NewEdgeCluster("relocate-cluster")
	cluster.ApplyConfig(clusterConfig, true, true)
	cluster.WaitUntilNodesAreReady(clusterFormTimeout)
	evetest.Checkpoint("cluster-formed")

	// Phase 2.
	updates, stop := device.WatchDeviceInfo()
	defer stop()
	target := evetest.StartSecondaryController("target", targetPort)
	defer target.Stop()
	onboarded := startOnboarding(t, device, target)
	request := toSecondary(nextCounter(), target)
	device.ApplyConfig(withRelocateTarget(device.GetConfig(), request), true, false)
	awaitRelocateStatus(t, updates, probeTimeout,
		counterStatus(request.Counter)+": node is in cluster", "delete the cluster first")
	// The device checks the request on every config poll; give it a few.
	t.Consistently(onboarded, 3*time.Minute).ShouldNot(Receive(),
		"the device probed the target while in a cluster")
	evetest.Checkpoint("refused-in-cluster")

	// Phase 3. Leaving the cluster reboots the device once.
	leaving := device.GetConfig()
	leaving.Cluster = nil
	device.ExpectAdditionalReboots(1)
	device.ApplyConfig(leaving, true, false)
	evetest.Checkpoint("cluster-withdrawn")
	devUUID := awaitRegisteredWithin(t, onboarded, clusterLeaveTimeout)
	serveDevice(device, target, devUUID)
	awaitReportingTo(t, target, devUUID)
	evetest.Checkpoint("on-target")

	// Phase 4.
	device.ExpectAdditionalReboots(tripReboots)
	moveBack(t, device, target, devUUID, request.Counter, "already done")
	evetest.Checkpoint("back-on-primary")
}
