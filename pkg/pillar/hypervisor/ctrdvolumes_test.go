// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package hypervisor

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	zconfig "github.com/lf-edge/eve-api/go/config"
	"github.com/lf-edge/eve/pkg/pillar/types"
	. "github.com/onsi/gomega"
)

// sparseFile makes a volume-like sparse file of size bytes and applies write.
func sparseFile(t *testing.T, size int64, write func(f *os.File)) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "vol.raw")
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if write != nil {
		write(f)
	}
	return name
}

func TestClassifyVolume(t *testing.T) {
	g := NewGomegaWithT(t)
	const size = 64 << 20

	blank := sparseFile(t, size, nil)
	g.Expect(classifyVolume(blank)).To(Equal(volumeBlank))

	ext := sparseFile(t, size, func(f *os.File) {
		magic := make([]byte, 2)
		binary.LittleEndian.PutUint16(magic, extMagic)
		_, _ = f.WriteAt(magic, extSuperblockOffset)
	})
	g.Expect(classifyVolume(ext)).To(Equal(volumeExt))

	// an app wrote raw data deep into the file (as lab apps did at 1 MiB)
	raw := sparseFile(t, size, func(f *os.File) {
		_, _ = f.WriteAt([]byte("vol-data"), 40<<20)
	})
	g.Expect(classifyVolume(raw)).To(Equal(volumeOther))

	// explicit zeros (not holes) are still blank
	zeros := sparseFile(t, size, func(f *os.File) {
		_, _ = f.WriteAt(make([]byte, 4<<20), 8<<20)
	})
	g.Expect(classifyVolume(zeros)).To(Equal(volumeBlank))

	_, err := classifyVolume(filepath.Join(t.TempDir(), "missing"))
	g.Expect(err).To(HaveOccurred())
}

func TestNativeMountCandidate(t *testing.T) {
	g := NewGomegaWithT(t)
	file := sparseFile(t, 1<<20, nil)

	g.Expect(nativeMountCandidate(types.DiskStatus{Format: zconfig.Format_RAW, MountDir: "/data", FileLocation: file})).To(BeTrue())
	// no mount path: raw-device use, keep the file
	g.Expect(nativeMountCandidate(types.DiskStatus{Format: zconfig.Format_RAW, FileLocation: file})).To(BeFalse())
	g.Expect(nativeMountCandidate(types.DiskStatus{Format: zconfig.Format_RAW, MountDir: "/", FileLocation: file})).To(BeFalse())
	// images and container volumes are not blank volumes
	g.Expect(nativeMountCandidate(types.DiskStatus{Format: zconfig.Format_QCOW2, MountDir: "/data", FileLocation: file})).To(BeFalse())
	g.Expect(nativeMountCandidate(types.DiskStatus{Format: zconfig.Format_CONTAINER, MountDir: "/data", FileLocation: file})).To(BeFalse())
	// ZFS volumes are zvols: not a regular file
	g.Expect(nativeMountCandidate(types.DiskStatus{Format: zconfig.Format_RAW, MountDir: "/data", FileLocation: t.TempDir()})).To(BeFalse())
}

func TestPrepareNativeVolumes(t *testing.T) {
	g := NewGomegaWithT(t)
	origDir, origRun := nativeVolumesDir, runCmd
	defer func() { nativeVolumesDir, runCmd = origDir, origRun }()
	nativeVolumesDir = t.TempDir()
	var cmds []string
	runCmd = func(name string, args ...string) ([]byte, error) {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		return nil, nil
	}

	blank := sparseFile(t, 8<<20, nil)
	raw := sparseFile(t, 8<<20, func(f *os.File) { _, _ = f.WriteAt([]byte("x"), 1<<20) })
	blankRO := sparseFile(t, 8<<20, nil)
	disks := []types.DiskStatus{
		{Format: zconfig.Format_CONTAINER, MountDir: "/", FileLocation: "/vol/root"},
		{Format: zconfig.Format_RAW, MountDir: "/data", FileLocation: blank},
		{Format: zconfig.Format_RAW, MountDir: "/legacy", FileLocation: raw},
		{Format: zconfig.Format_RAW, MountDir: "/ro", FileLocation: blankRO, ReadOnly: true},
		{Format: zconfig.Format_RAW, FileLocation: blank},
	}
	mounted, err := prepareNativeVolumes("app.1.1", disks)
	g.Expect(err).ToNot(HaveOccurred())
	dir := filepath.Join(nativeVolumesDir, "app.1.1", "1")
	g.Expect(mounted).To(Equal(map[int]string{1: dir}))
	g.Expect(cmds).To(Equal([]string{
		"mke2fs -q -F -t ext4 " + blank,
		"mount -t ext4 -o loop,rw " + blank + " " + dir,
	}))
	g.Expect(dir).To(BeADirectory())

	// nothing is really mounted here, so teardown only removes the directories
	teardownNativeVolumes("app.1.1")
	g.Expect(filepath.Join(nativeVolumesDir, "app.1.1")).ToNot(BeAnExistingFile())
}
