// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package relocate moves an onboarded node to another controller without a
// reinstall, on request of the current controller.
//
// The journal is shared with shell code (pkg/pillar/scripts/onboot.sh and
// device-steps.sh), so it is a directory with one small file per field
// rather than a JSON document:
//
//	counter          counter of the relocation request
//	source_key       controller that sent the request (see SourceKey);
//	                 unlike prev_server, not swapped on a revert
//	state            committed | applied | revert | done | failed | stuck
//	target_server    controller to move to
//	target_root.pem  optional new /config/root-certificate.pem
//	prev_server      controller the node was on when it committed
//	prev_root.pem    /config/root-certificate.pem at commit time
//	fallback_min     minutes to wait for a config before reverting
//	committed_at     unix time of the commit
//	applied_at       unix time onboot.sh applied it (written by onboot.sh)
//	is_revert        present while the applied move is a revert
//	handled/<key>    "<counter> <outcome>" (done | failed): the last request
//	                 handled from the controller with that SourceKey;
//	                 never removed, so a replayed config is not acted on
//
// Lifecycle: zedagent probes the target and writes "committed" then reboots;
// onboot.sh rewrites /config, wipes controller-bound state and writes
// "applied"; zedagent writes "done" on the first config from the new
// controller; the device-steps.sh watchdog writes "revert" (swapping target
// and prev) if that does not happen within fallback_min.
package relocate

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lf-edge/eve/pkg/pillar/types"
	fileutils "github.com/lf-edge/eve/pkg/pillar/utils/file"
)

// Dir is the journal directory. A variable so tests can redirect it.
var Dir = types.PersistStatusDir + "/relocate"

// Journal states.
const (
	StateCommitted = "committed"
	StateApplied   = "applied"
	StateRevert    = "revert"
	StateDone      = "done"
	StateFailed    = "failed"
	StateStuck     = "stuck"
)

const handledDir = "handled"

// Journal is the in-memory view of the journal directory.
type Journal struct {
	Counter       uint32
	SourceKey     string
	State         string
	TargetServer  string
	TargetRootPEM string
	PrevServer    string
	PrevRootPEM   string
	FallbackMin   int
	IsRevert      bool
}

func path(name string) string {
	return filepath.Join(Dir, name)
}

func readField(name string) (string, error) {
	b, err := os.ReadFile(path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func writeField(name, value string) error {
	if err := os.MkdirAll(filepath.Dir(path(name)), 0700); err != nil {
		return err
	}
	return fileutils.WriteRename(path(name), []byte(value+"\n"))
}

// Read loads the journal. A missing journal reads as the zero Journal.
func Read() (Journal, error) {
	var j Journal
	var err error
	fields := []struct {
		name string
		dst  *string
	}{
		{"source_key", &j.SourceKey},
		{"state", &j.State},
		{"target_server", &j.TargetServer},
		{"target_root.pem", &j.TargetRootPEM},
		{"prev_server", &j.PrevServer},
		{"prev_root.pem", &j.PrevRootPEM},
	}
	for _, f := range fields {
		if *f.dst, err = readField(f.name); err != nil {
			return j, err
		}
	}
	c, err := readField("counter")
	if err != nil {
		return j, err
	}
	if c != "" {
		n, err := strconv.ParseUint(c, 10, 32)
		if err != nil {
			return j, fmt.Errorf("relocate journal: counter %q: %w", c, err)
		}
		j.Counter = uint32(n)
	}
	fb, err := readField("fallback_min")
	if err != nil {
		return j, err
	}
	if fb != "" {
		if j.FallbackMin, err = strconv.Atoi(fb); err != nil {
			return j, fmt.Errorf("relocate journal: fallback_min %q: %w", fb, err)
		}
	}
	if _, err := os.Stat(path("is_revert")); err == nil {
		j.IsRevert = true
	}
	return j, nil
}

// Commit records a probed relocation. state is written last, so a crash
// part-way leaves the previous state in force.
func Commit(t *types.RelocateRequest, prevServer, prevRootPEM string, now time.Time) error {
	for _, stale := range []string{"is_revert", "applied_at", "target_root.pem"} {
		if err := os.Remove(path(stale)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	fields := [][2]string{
		{"counter", strconv.FormatUint(uint64(t.Counter), 10)},
		{"source_key", SourceKey(prevServer)},
		{"target_server", t.Server},
		{"prev_server", prevServer},
		{"prev_root.pem", prevRootPEM},
		{"fallback_min", strconv.Itoa(t.FallbackMin)},
		{"committed_at", strconv.FormatInt(now.Unix(), 10)},
	}
	if t.RootPEM != "" {
		fields = append(fields, [2]string{"target_root.pem", t.RootPEM})
	}
	for _, f := range fields {
		if err := writeField(f[0], f[1]); err != nil {
			return err
		}
	}
	return writeField("state", StateCommitted)
}

// SourceKey names a controller in handled/: its /config/server value
// without https://, with every character but [A-Za-z0-9.-], and leading
// dots, replaced by _, so that it is always a plain file name.
func SourceKey(server string) string {
	key := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '-':
			return r
		}
		return '_'
	}, types.RelocateServerHost(server))
	trimmed := strings.TrimLeft(key, ".")
	return strings.Repeat("_", len(key)-len(trimmed)) + trimmed
}

// MarkDone records that the node received a config from the controller it
// was moved to. The outcome is only recorded if none exists yet for this
// request, so a revert keeps its "failed" outcome.
func MarkDone(j Journal) error {
	if err := writeField("state", StateDone); err != nil {
		return err
	}
	if j.SourceKey == "" {
		return nil
	}
	if counter, _, ok, err := Handled(j.SourceKey); err != nil || (ok && counter == j.Counter) {
		return err
	}
	return MarkHandled(j.SourceKey, j.Counter, StateDone)
}

// MarkHandled records the outcome of the request with this counter from
// the controller with this SourceKey.
func MarkHandled(sourceKey string, counter uint32, outcome string) error {
	return writeField(filepath.Join(handledDir, sourceKey),
		fmt.Sprintf("%d %s", counter, outcome))
}

// Handled returns the last request handled from the controller with this
// SourceKey: its counter and outcome.
func Handled(sourceKey string) (uint32, string, bool, error) {
	v, err := readField(filepath.Join(handledDir, sourceKey))
	if err != nil || v == "" {
		return 0, "", false, err
	}
	c, outcome, _ := strings.Cut(v, " ")
	n, err := strconv.ParseUint(c, 10, 32)
	if err != nil {
		return 0, "", false, fmt.Errorf("relocate journal: handled/%s %q: %w", sourceKey, v, err)
	}
	return uint32(n), outcome, true, nil
}
