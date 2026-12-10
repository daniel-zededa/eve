// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package hypervisor

// Blank volumes of native (HV_NOHYPER) containers.
//
// A container in a shim VM gets its blank volumes as block devices, and the
// shim's mount_disk.sh formats each one as ext4 on first use (when it finds no
// filesystem) and mounts it at the volume's mount path. A native container has
// no shim, and it cannot mount anything itself (no CAP_SYS_ADMIN, no loop
// devices), so before this it only saw the volume's raw image file at
// <mountpath>/<index>, and anything it wrote under <mountpath> went to its
// own rootfs and was lost on purge.
//
// For native containers pillar now does the shim's job on the host: a blank
// RAW volume with a mount path is formatted as ext4 on first use, mounted on
// a loop device under nativeVolumesDir, and that directory is bind-mounted into
// the container at the mount path (see containerd.OCISpec.UpdateMounts).
// Ownership is whatever mke2fs makes, as in the shim: root:root 0755 with
// lost+found.
//
// To stay safe for apps that already write raw data into <mountpath>/<index>,
// only an all-zero (never written) file is formatted, and only a file with an
// ext2/3/4 superblock is mounted. Anything else keeps the old behaviour.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	zconfig "github.com/lf-edge/eve-api/go/config"
	"github.com/lf-edge/eve/pkg/pillar/types"
	"github.com/sirupsen/logrus"
	"golang.org/x/sys/unix"
)

// nativeVolumesDir holds one directory per domain, with the mounted volumes
// in it by disk index. It is on tmpfs, so a reboot leaves nothing behind.
var nativeVolumesDir = "/run/tasks/volumes"

// runCmd runs an external tool; replaced in tests.
var runCmd = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

const (
	extSuperblockOffset = 1024 + 56 // s_magic in the ext2/3/4 superblock
	extMagic            = 0xEF53
)

type volumeContent int

const (
	volumeOther volumeContent = iota // raw data or a non-ext filesystem: leave it alone
	volumeBlank                      // never written: format it
	volumeExt                        // ext2/3/4 filesystem: mount it
)

// nativeMountCandidate tells whether a disk is a blank volume that native
// containers should get as a mounted filesystem. Volumes on ZFS are zvols
// (block devices), not regular files, and are left out.
func nativeMountCandidate(disk types.DiskStatus) bool {
	if disk.Format != zconfig.Format_RAW || disk.MountDir == "" || path.Clean(disk.MountDir) == "/" {
		return false
	}
	fi, err := os.Stat(disk.FileLocation)
	return err == nil && fi.Mode().IsRegular()
}

// classifyVolume looks at a volume image file and decides what to do with it.
func classifyVolume(file string) (volumeContent, error) {
	f, err := os.Open(file)
	if err != nil {
		return volumeOther, err
	}
	defer f.Close()

	magic := make([]byte, 2)
	if _, err := f.ReadAt(magic, extSuperblockOffset); err == nil &&
		binary.LittleEndian.Uint16(magic) == extMagic {
		return volumeExt, nil
	}
	zero, err := allZero(f)
	if err != nil {
		return volumeOther, err
	}
	if zero {
		return volumeBlank, nil
	}
	return volumeOther, nil
}

// allZero reports whether a file holds only zeros. Blank volumes are sparse,
// so it reads only the data regions (SEEK_DATA/SEEK_HOLE), and it stops at the
// first non-zero byte.
func allZero(f *os.File) (bool, error) {
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	size := fi.Size()
	fd := int(f.Fd())
	buf := make([]byte, 1<<20)

	checkRange := func(start, end int64) (bool, error) {
		for off := start; off < end; {
			n := int64(len(buf))
			if end-off < n {
				n = end - off
			}
			got, err := f.ReadAt(buf[:n], off)
			if got > 0 && !isZero(buf[:got]) {
				return false, nil
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return false, err
			}
			if got == 0 {
				break
			}
			off += int64(got)
		}
		return true, nil
	}

	for off := int64(0); off < size; {
		data, err := unix.Seek(fd, off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			return true, nil // only holes from here on
		}
		if err != nil {
			// no SEEK_DATA support: read everything
			return checkRange(off, size)
		}
		hole, err := unix.Seek(fd, data, unix.SEEK_HOLE)
		if err != nil {
			hole = size
		}
		if zero, err := checkRange(data, hole); err != nil || !zero {
			return false, err
		}
		off = hole
	}
	return true, nil
}

func isZero(b []byte) bool {
	return len(bytes.Trim(b, "\x00")) == 0
}

func nativeVolumeDir(domainName string, index int) string {
	return filepath.Join(nativeVolumesDir, domainName, strconv.Itoa(index))
}

// prepareNativeVolumes formats (on first use) and mounts the blank volumes of
// a native container. It returns the mounted directory per disk index, for
// UpdateMounts. Disks it does not handle keep the old file behaviour.
func prepareNativeVolumes(domainName string, disks []types.DiskStatus) (map[int]string, error) {
	// a previous run of this domain that was not torn down
	teardownNativeVolumes(domainName)

	mounted := map[int]string{}
	for i, disk := range disks {
		if !nativeMountCandidate(disk) {
			continue
		}
		content, err := classifyVolume(disk.FileLocation)
		if err != nil {
			teardownNativeVolumes(domainName)
			return nil, fmt.Errorf("volume %s: %w", disk.FileLocation, err)
		}
		switch {
		case content == volumeBlank && !disk.ReadOnly:
			logrus.Infof("prepareNativeVolumes(%s): creating ext4 on %s", domainName, disk.FileLocation)
			if out, err := runCmd("mke2fs", "-q", "-F", "-t", "ext4", disk.FileLocation); err != nil {
				teardownNativeVolumes(domainName)
				return nil, fmt.Errorf("mke2fs %s: %v: %s", disk.FileLocation, err, out)
			}
		case content == volumeExt:
			if !disk.ReadOnly {
				if err := fsckVolume(disk.FileLocation); err != nil {
					teardownNativeVolumes(domainName)
					return nil, err
				}
			}
		default:
			logrus.Infof("prepareNativeVolumes(%s): %s is not blank and has no ext filesystem; giving it to the container as a file",
				domainName, disk.FileLocation)
			continue
		}

		dir := nativeVolumeDir(domainName, i)
		if err := os.MkdirAll(dir, 0700); err != nil {
			teardownNativeVolumes(domainName)
			return nil, err
		}
		opts := "loop,rw"
		if disk.ReadOnly {
			opts = "loop,ro"
		}
		if out, err := runCmd("mount", "-t", "ext4", "-o", opts, disk.FileLocation, dir); err != nil {
			teardownNativeVolumes(domainName)
			return nil, fmt.Errorf("mount %s on %s: %v: %s", disk.FileLocation, dir, err, out)
		}
		logrus.Infof("prepareNativeVolumes(%s): %s mounted on %s for %s", domainName, disk.FileLocation, dir, disk.MountDir)
		mounted[i] = dir
	}
	return mounted, nil
}

// fsckVolume repairs what it can; it fails only on errors e2fsck could not fix.
func fsckVolume(file string) error {
	out, err := runCmd("e2fsck", "-p", file)
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	// 1: errors corrected, 2: corrected, reboot advised (not relevant for an
	// image file that is not mounted)
	if errors.As(err, &exitErr) && exitErr.ExitCode() <= 2 {
		logrus.Warnf("fsckVolume: e2fsck corrected errors on %s: %s", file, out)
		return nil
	}
	return fmt.Errorf("e2fsck %s: %v: %s", file, err, out)
}

// teardownNativeVolumes unmounts everything prepareNativeVolumes mounted for a
// domain. The loop devices go away with the unmount (mount -o loop sets
// autoclear). Safe to call when nothing is mounted.
func teardownNativeVolumes(domainName string) {
	domainDir := filepath.Join(nativeVolumesDir, domainName)
	entries, err := os.ReadDir(domainDir)
	if err != nil {
		return
	}
	mounts := mountPoints()
	for _, e := range entries {
		dir := filepath.Join(domainDir, e.Name())
		if mounts[dir] {
			if out, err := runCmd("umount", dir); err != nil {
				logrus.Errorf("teardownNativeVolumes(%s): umount %s: %v: %s", domainName, dir, err, out)
				continue
			}
		}
		if err := os.Remove(dir); err != nil {
			logrus.Warnf("teardownNativeVolumes(%s): %v", domainName, err)
		}
	}
	_ = os.Remove(domainDir)
}

// mountPoints returns the set of mount points in pillar's mount namespace.
func mountPoints() map[string]bool {
	set := map[string]bool{}
	data, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return set
	}
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) > 1 {
			set[fields[1]] = true
		}
	}
	return set
}
