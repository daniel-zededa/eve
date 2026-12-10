// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package storage_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	// revive:disable:dot-imports
	. "github.com/onsi/gomega"

	eveconfig "github.com/lf-edge/eve-api/go/config"
	"github.com/lf-edge/eve-api/go/evecommon"
	eveinfo "github.com/lf-edge/eve-api/go/info"
	"github.com/lf-edge/eve/evetest"
	"github.com/lf-edge/eve/evetest/matchers"
	"github.com/lf-edge/eve/evetest/netmodels"
	"github.com/lf-edge/eve/pkg/pillar/types"
	uuid "github.com/satori/go.uuid"
)

// TestNativeBlankVolumes verifies that a blank volume with a MountDir behaves
// the same for a native container (VmMode_NOHYPER) as for a container in a
// shim VM (VmMode_HVM): it is formatted as ext4 on first use and mounted at the
// MountDir, so data written under the MountDir lives on the volume. The shim
// does this inside the VM (pkg/pillar/initrd/mount_disk.sh); for a native
// container pillar does it on the host (pkg/pillar/hypervisor/ctrdvolumes.go)
// and bind-mounts the result into the container. It also checks the
// exceptions that keep the old behaviour: a volume without a MountDir, and a
// volume that already holds data and no filesystem, stay a plain file.
//
// Network model
// -------------
//   - netmodels.SingleEthWithDHCP -- one mgmt+app port; also provides
//     Internet access needed to pull the container image.
//
// Device configuration
// --------------------
//   - eth0 as a DHCP mgmt+apps port and a local NI with two port-forwards:
//     2222 -> the native app's sshd, 2223 -> the shim app's sshd.
//   - Four standalone blank volumes: native-data (256 MiB) and native-raw
//     (64 MiB) for the native app, shim-data (256 MiB) and shim-raw (64 MiB)
//     for the shim app. Each app mounts its data volume at /data and attaches
//     its raw volume without a MountDir. The native app's disks are, in order,
//     its root (0), native-data (1) and native-raw (2).
//
// Phases
// ------
//  1. Deploy both apps (lfedge/evetest-ubuntu-ctr:1.4, served from evetest's
//     local registry). In both, /data is an
//     ext4 mount, owned root:root, mode 755, with lost+found (what mke2fs
//     makes). In the native app, /dev/eve/volumes/by-id/1 is the mounted
//     directory and by-id/2 (no MountDir) is still a plain file.
//  2. Write a marker on /data and one on the root filesystem in both apps,
//     and raw bytes at 1 MiB into the native app's by-id/2 file.
//  3. Restart both apps (RebootApplication): all markers are kept.
//  4. Power-cycle the device (HardReboot) while the volumes are mounted: all
//     markers are kept (the native volume is checked with e2fsck and mounted
//     again).
//  5. Purge both apps through a mount change, which keeps every volume
//     whose generation is unchanged -- the root volume as well as the data
//     volumes: the native app's raw volume moves to MountDir /legacy, the
//     shim app's raw volume is detached. Both markers are kept. The
//     native raw volume holds data and no filesystem, so it keeps the old
//     behaviour: /legacy is not a mount and /legacy/2 is a file that still
//     holds the raw bytes.
//  6. Purge both apps with BumpVolumeGeneration, which rebuilds every
//     volume: /data is a fresh, empty ext4 again and the root marker is gone.
//  7. Delete both apps and their volumes. No native volume mount and no loop
//     device is left on the device.
//
// Test params
// -----------
//   - HYPERVISOR: KVM only. Under Kubevirt native apps are pods with their own
//     volume handling, and the test is skipped.
func TestNativeBlankVolumes(test *testing.T) {
	evetestT := evetest.Init(test)
	t := NewGomegaWithT(evetestT)
	defer evetest.Close()

	evetest.DefineTestParameters(
		evetest.HypervisorParameter(),
	)
	hypervisor := evetest.GetHypervisorParameterValue()
	if hypervisor == evetest.HypervisorKubevirt {
		evetestT.Skip("native containers under Kubevirt are pods with their own volume handling")
	}

	devName := "edge-dev"
	evetest.Setup(
		evetest.RequireEdgeDevice{
			Name:              devName,
			WithHypervisor:    hypervisor,
			DeviceReusePolicy: evetest.ResetDeviceConfig,
		},
		evetest.RequireNetworkModel{
			NetworkModel: netmodels.SingleEthWithDHCP,
		},
		evetest.RequireInternetConnectivity{},
	)
	device := evetest.GetEdgeDevice(devName)
	log := evetest.Logger()
	evetest.Checkpoint("setup-done")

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
	device.ApplyConfig(devConfig, true, true)

	niUUID := devConfig.AddNetworkInstance(evetest.LocalNetworkInstanceConfig{
		DisplayName: "nbv-ni",
		Port:        "ethernet0",
		Subnet:      evetest.IPSubnet("10.22.22.0/24"),
		DHCPRange: types.IPRange{
			Start: evetest.IPAddress("10.22.22.2"),
			End:   evetest.IPAddress("10.22.22.254"),
		},
		Gateway: evetest.IPAddress("10.22.22.1"),
		MTU:     1500,
	})

	// ubuntu-ctr 1.4 is the first version whose sshd starts in a native
	// container (it recreates /run/sshd, which the containerd default spec's
	// /run tmpfs hides). Served from evetest's own registry, so the test
	// works with a locally built image before it is published.
	appImage, err := evetest.PushDockerImageToLocalRegistry("lfedge/evetest-ubuntu-ctr:1.4")
	if err != nil {
		evetestT.Fatalf("Failed to publish the test image to evetest's local OCI registry: %v", err)
	}

	nativeData := devConfig.AddBlankVolume("native-data", 256*evetest.MiB, false)
	nativeRaw := devConfig.AddBlankVolume("native-raw", 64*evetest.MiB, false)
	shimData := devConfig.AddBlankVolume("shim-data", 256*evetest.MiB, false)
	shimRaw := devConfig.AddBlankVolume("shim-raw", 64*evetest.MiB, false)

	newApp := func(name string, mode eveconfig.VmMode, sshPort uint16,
		data, raw evetest.MountConfig) evetest.ApplicationInstanceConfig {
		return evetest.ApplicationInstanceConfig{
			DisplayName:        name,
			Activate:           true,
			Image:              appImage,
			VirtualizationMode: mode,
			CPUs:               1,
			MemoryBytes:        512 * evetest.MiB,
			Mounts:             []evetest.MountConfig{data, raw},
			NetworkAdapters: []evetest.AppNetworkAdapter{
				evetest.VirtualNetworkAdapter{
					LogicalLabel:        "vif0",
					NetworkInstanceUUID: niUUID,
					PortFwdRules: []evetest.PortFwdRule{
						{Protocol: evetest.NetworkProtocolTCP, EdgeNodePort: sshPort, AppPort: 22},
					},
				},
			},
		}
	}
	nativeConfig := newApp("nbv-native", eveconfig.VmMode_NOHYPER, 2222,
		evetest.MountConfig{VolumeUUID: nativeData, MountDir: "/data"},
		evetest.MountConfig{VolumeUUID: nativeRaw})
	shimConfig := newApp("nbv-shim", eveconfig.VmMode_HVM, 2223,
		evetest.MountConfig{VolumeUUID: shimData, MountDir: "/data"},
		evetest.MountConfig{VolumeUUID: shimRaw})
	nativeUUID := devConfig.AddApplication(nativeConfig)
	shimUUID := devConfig.AddApplication(shimConfig)

	nativeUpdates, stopNativeWatch := device.WatchAppInfo(nativeUUID)
	defer stopNativeWatch()
	shimUpdates, stopShimWatch := device.WatchAppInfo(shimUUID)
	defer stopShimWatch()
	device.ApplyConfig(devConfig, false, false)
	evetest.Checkpoint("apps-deployed")

	timeout := 15 * time.Minute
	sshTimeout := 20 * time.Second
	polling := 5 * time.Second

	waitRunning := func() {
		device.WaitUntilAppIsRunning(nativeUUID, timeout)
		device.WaitUntilAppIsRunning(shimUUID, timeout)
	}
	// run runs a script inside an app, retrying until its sshd answers.
	run := func(appUUID uuid.UUID, script string) string {
		var out string
		t.Eventually(func() error {
			var err error
			out, _, err = device.RunShellScriptInsideApp(
				appUUID, ubuntuCtrAppAuth, script, sshTimeout, 0)
			return err
		}, timeout, polling).Should(Succeed())
		return strings.TrimSpace(out)
	}
	// eventually retries a script inside an app until its output matches.
	// After a purge the app can report RUNNING before the domain has been
	// recreated, so a single check may still see the old container.
	eventually := func(appUUID uuid.UUID, script string) AsyncAssertion {
		return t.Eventually(func() (string, error) {
			out, _, err := device.RunShellScriptInsideApp(
				appUUID, ubuntuCtrAppAuth, script, sshTimeout, 0)
			return strings.TrimSpace(out), err
		}, timeout, polling)
	}
	both := func(f func(name string, appUUID uuid.UUID)) {
		f("native", nativeUUID)
		f("shim", shimUUID)
	}
	waitPurged := func(updates <-chan *eveinfo.ZInfoApp, name string) {
		t.Eventually(updates, 2*time.Minute).Should(Receive(matchers.SatisfyPredicate(
			name+" enters a transient purge state",
			func(info *eveinfo.ZInfoApp) bool {
				return info.State == eveinfo.ZSwState_PURGING ||
					info.State == eveinfo.ZSwState_HALTING
			}).StopIf(appHasError)))
	}

	// mountOf prints "<fstype> <options>" of the mount at dir, or "none".
	mountOf := func(dir string) string {
		return fmt.Sprintf(
			`awk '$2 == "%s" {print $3, $4; f=1} END {if (!f) print "none"}' /proc/mounts | tail -1`, dir)
	}
	const markers = `for f in /data/marker /root/marker; do printf '%s=' "$f"; cat "$f" 2>/dev/null || echo MISSING; done`

	// Phase 1: both apps see a mounted, freshly formatted ext4 at /data.
	waitRunning()
	evetest.Checkpoint("apps-running")
	both(func(name string, appUUID uuid.UUID) {
		log.Infof("Checking /data in the %s app", name)
		out := run(appUUID, mountOf("/data")+"; stat -c '%U:%G %a' /data; ls -A /data")
		lines := strings.Split(out, "\n")
		t.Expect(lines).To(HaveLen(3), "unexpected output: %q", out)
		t.Expect(lines[0]).To(HavePrefix("ext4 rw"), "%s: /data is not a writable ext4 mount", name)
		t.Expect(lines[1]).To(Equal("root:root 755"))
		t.Expect(lines[2]).To(Equal("lost+found"))
	})
	out := run(nativeUUID, `for i in 1 2; do e=/dev/eve/volumes/by-id/$i; `+
		`if [ -d "$e" ]; then echo "$i dir"; elif [ -f "$e" ]; then echo "$i file"; else echo "$i missing"; fi; done`)
	t.Expect(out).To(Equal("1 dir\n2 file"),
		"native: the mounted volume must be a directory, the volume without MountDir a file")
	evetest.Checkpoint("fresh-volumes-verified")

	// Phase 2: markers on /data and on the root filesystem, raw bytes in the
	// native app's file-mode volume.
	both(func(name string, appUUID uuid.UUID) {
		run(appUUID, fmt.Sprintf(
			"echo data-%s > /data/marker && echo root-%s > /root/marker && sync", name, name))
	})
	run(nativeUUID, "printf legacy-raw | dd of=/dev/eve/volumes/by-id/2 bs=1 seek=1048576 conv=notrunc 2>/dev/null && sync")
	expectMarkers := func(phase string, wantRoot bool) {
		both(func(name string, appUUID uuid.UUID) {
			root := "root-" + name
			if !wantRoot {
				root = "MISSING"
			}
			t.Expect(run(appUUID, markers)).To(Equal(fmt.Sprintf(
				"/data/marker=data-%s\n/root/marker=%s", name, root)),
				"%s: unexpected markers in the %s app", phase, name)
		})
	}

	// Phase 3: app restart keeps everything.
	log.Infof("Restarting both apps")
	device.RebootApplication(nativeUUID, true, timeout)
	device.RebootApplication(shimUUID, true, timeout)
	expectMarkers("after app restart", true)
	evetest.Checkpoint("restart-verified")

	// Phase 4: a power cycle with the volumes mounted keeps everything.
	log.Infof("Power-cycling the device")
	device.HardReboot(true)
	waitRunning()
	expectMarkers("after power cycle", true)
	evetest.Checkpoint("power-cycle-verified")

	// Phase 5: purge through a mount change; the data volumes are kept.
	log.Infof("Purging both apps through a mount change")
	nativeConfig.Mounts[1].MountDir = "/legacy"
	shimConfig.Mounts = shimConfig.Mounts[:1]
	devConfig.UpdateApplication(nativeUUID, nativeConfig)
	devConfig.UpdateApplication(shimUUID, shimConfig)
	device.ApplyConfig(devConfig, false, false)
	waitPurged(nativeUpdates, "nbv-native")
	waitPurged(shimUpdates, "nbv-shim")
	waitRunning()
	expectMarkers("after purge with kept volumes", true)
	eventually(nativeUUID, mountOf("/legacy")+
		"; [ -f /legacy/2 ] && echo file; dd if=/legacy/2 bs=1 skip=1048576 count=10 2>/dev/null; echo").
		Should(Equal("none\nfile\nlegacy-raw"),
			"native: a volume holding data and no filesystem must stay a file at <MountDir>/<index>")
	evetest.Checkpoint("purge-kept-verified")

	// Phase 6: a purge that rebuilds the volumes.
	log.Infof("Purging both apps with new volume generations")
	device.PurgeApplication(nativeUUID, evetest.BumpVolumeGeneration, false, 0)
	waitPurged(nativeUpdates, "nbv-native")
	device.PurgeApplication(shimUUID, evetest.BumpVolumeGeneration, false, 0)
	waitPurged(shimUpdates, "nbv-shim")
	waitRunning()
	both(func(name string, appUUID uuid.UUID) {
		eventually(appUUID, mountOf("/data")+"; ls -A /data; cat /root/marker 2>/dev/null || echo MISSING").
			Should(MatchRegexp(`^ext4 rw\S*\nlost\+found\nMISSING$`),
				"%s: /data must be a fresh, empty ext4 and the rootfs reset after a purge that rebuilds the volumes", name)
	})
	evetest.Checkpoint("purge-rebuild-verified")

	// Phase 7: delete everything; nothing may stay mounted on the device.
	devConfig = device.GetConfig()
	devConfig.DeleteApplication(nativeUUID)
	devConfig.DeleteApplication(shimUUID)
	device.ApplyConfig(devConfig, false, false)
	for _, w := range []struct {
		name    string
		updates <-chan *eveinfo.ZInfoApp
	}{{"nbv-native", nativeUpdates}, {"nbv-shim", shimUpdates}} {
		t.Eventually(w.updates, timeout).Should(Receive(matchers.SatisfyPredicate(
			w.name+" is gone",
			func(info *eveinfo.ZInfoApp) bool {
				return info.State == eveinfo.ZSwState_INVALID
			}).StopIf(appHasError)))
	}
	for _, v := range []uuid.UUID{nativeData, nativeRaw, shimData, shimRaw} {
		devConfig.DeleteVolume(v)
	}
	device.ApplyConfig(devConfig, false, false)
	t.Eventually(func() (string, error) {
		out, _, err := device.RunShellScript(
			"grep -c ' /run/tasks/volumes/' /proc/mounts; cat /sys/block/loop*/loop/backing_file 2>/dev/null | wc -l",
			sshTimeout, 0)
		return strings.Join(strings.Fields(out), " "), err
	}, 2*time.Minute, polling).Should(Equal("0 0"),
		"native volume mounts or loop devices left on the device")
}
