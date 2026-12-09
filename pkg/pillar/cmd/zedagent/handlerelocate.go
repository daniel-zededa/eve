// Copyright (c) 2026 Zededa, Inc.
// SPDX-License-Identifier: Apache-2.0

package zedagent

// Relocate this node to another controller when the current
// controller sets the relocate.target config item. See pkg/pillar/relocate.

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/lf-edge/eve/pkg/pillar/relocate"
	"github.com/lf-edge/eve/pkg/pillar/types"
)

const (
	relocateMaxAttempts   = 5
	relocateRetryInterval = 2 * time.Minute
)

// relocateAttempts tracks probe attempts for the current request counter.
// Only touched from the config task goroutine.
var relocateAttempts struct {
	counter     uint32
	count       int
	lastAttempt time.Time
}

// relocateTick runs after every config poll (configTimerTask), in the same
// goroutine that parses config items. It
//   - marks an applied relocation done once the new controller serves config,
//   - acts on a relocate.target request: probe the target, then commit and
//     reboot so that onboot.sh applies the move.
func relocateTick(getconfigCtx *getconfigContext) {
	ctx := getconfigCtx.zedagentCtx
	j, err := relocate.Read()
	if err != nil {
		log.Errorf("RELOCATE: reading journal: %v", err)
		return
	}
	switch j.State {
	case relocate.StateApplied:
		if getconfigCtx.configGetStatus == types.ConfigGetSuccess {
			if err := relocate.MarkDone(j); err != nil {
				log.Errorf("RELOCATE: marking counter %d done: %v", j.Counter, err)
			} else {
				what := "relocation"
				if j.IsRevert {
					what = "revert"
				}
				log.Noticef("RELOCATE: counter %d: %s to %s done: config received",
					j.Counter, what, j.TargetServer)
			}
		}
		return
	case relocate.StateCommitted, relocate.StateRevert:
		// A reboot is pending; onboot.sh applies it.
		return
	}

	value := ctx.globalConfig.GlobalValueString(types.RelocateTarget)
	if value == "" {
		relocateAttempts.counter = 0
		return
	}
	target, err := types.ParseRelocateTarget(value)
	if err != nil {
		// The validator already reports this on the config item.
		return
	}
	if target.Counter != relocateAttempts.counter {
		relocateAttempts.counter = target.Counter
		relocateAttempts.count = 0
		relocateAttempts.lastAttempt = time.Time{}
	}

	current, err := os.ReadFile(types.ServerFileName)
	if err != nil {
		log.Errorf("RELOCATE: reading %s: %v", types.ServerFileName, err)
		return
	}
	currentServer := strings.TrimSpace(string(current))
	// Counters belong to the controller that sends them, so the last
	// handled one is kept per controller.
	sourceKey := relocate.SourceKey(currentServer)
	if counter, outcome, ok, err := relocate.Handled(sourceKey); err != nil {
		log.Errorf("RELOCATE: reading last handled request: %v", err)
		return
	} else if ok && counter == target.Counter {
		setRelocateStatus(ctx, value, fmt.Sprintf(
			"counter %d already %s; ignoring (increase the counter to retry)",
			target.Counter, outcome))
		return
	}
	if types.RelocateServerHost(currentServer) == types.RelocateServerHost(target.Server) {
		if err := relocate.MarkHandled(sourceKey, target.Counter, relocate.StateDone); err != nil {
			log.Errorf("RELOCATE: %v", err)
		}
		setRelocateStatus(ctx, value,
			fmt.Sprintf("counter %d: already managed by %s; nothing to do", target.Counter, target.Server))
		return
	}

	// A node is relocated only on its own: the controller deletes any
	// cluster it is in first. Wait (without using up attempts) until it
	// has left.
	if reason := relocateClusterBlocker(currentClusterConfig(ctx),
		getconfigCtx.clusterDeparting); reason != "" {
		setRelocateStatus(ctx, value, fmt.Sprintf("counter %d: %s", target.Counter, reason))
		return
	}

	if relocateAttempts.count >= relocateMaxAttempts {
		return
	}
	// Right after boot the management ports may not have an address yet;
	// a probe then fails for a reason unrelated to the target, so wait
	// without using up an attempt.
	if types.CountLocalAddrAnyNoLinkLocal(*deviceNetworkStatus) == 0 {
		return
	}
	if !relocateAttempts.lastAttempt.IsZero() &&
		time.Since(relocateAttempts.lastAttempt) < relocateRetryInterval {
		return
	}
	relocateAttempts.count++
	relocateAttempts.lastAttempt = time.Now()
	setRelocateStatus(ctx, value, fmt.Sprintf("counter %d: probing %s (attempt %d/%d)",
		target.Counter, target.Server, relocateAttempts.count, relocateMaxAttempts))

	wdName := agentName + "config"
	keepAlive := func() { ctx.ps.StillRunning(wdName, warningTime, errorTime) }
	dns := *deviceNetworkStatus
	res, err := relocate.Probe(log, &dns, target, keepAlive)
	keepAlive()
	if err != nil {
		msg := fmt.Sprintf("counter %d: probe of %s failed (attempt %d/%d): %v",
			target.Counter, target.Server, relocateAttempts.count, relocateMaxAttempts, err)
		if relocateAttempts.count >= relocateMaxAttempts {
			msg += "; giving up"
			if err := relocate.MarkHandled(sourceKey, target.Counter, relocate.StateFailed); err != nil {
				log.Errorf("RELOCATE: %v", err)
			}
		}
		setRelocateStatus(ctx, value, msg)
		return
	}

	prevRoot, err := os.ReadFile(types.RootCertFileName)
	if err != nil {
		setRelocateStatus(ctx, value,
			fmt.Sprintf("counter %d: reading current root certificate: %v", target.Counter, err))
		return
	}
	if err := relocate.Commit(target, currentServer, string(prevRoot), time.Now()); err != nil {
		setRelocateStatus(ctx, value,
			fmt.Sprintf("counter %d: committing: %v", target.Counter, err))
		return
	}
	setRelocateStatus(ctx, value, fmt.Sprintf(
		"counter %d: probe ok (device UUID at %s is %s); committed, rebooting to move",
		target.Counter, target.Server, res.UUID))
	handleDeviceOperationCmd(ctx,
		fmt.Sprintf("relocate %d: moving to %s", target.Counter, target.Server),
		types.DeviceOperationReboot)
}

// setRelocateStatus reports progress through the relocate.target config
// item status in the device info message, which the controller exposes.
// The map is copied rather than mutated, as reportinfo reads it concurrently.
func setRelocateStatus(ctx *zedagentContext, value, msg string) {
	key := string(types.RelocateTarget)
	full := "RELOCATE: " + msg
	if cur, ok := ctx.globalStatus.ConfigItems[key]; ok && cur.Err != nil &&
		cur.Err.Error() == full {
		return
	}
	log.Noticef("%s", full)
	newStatus := types.GlobalStatus{
		ConfigItems:        make(map[string]types.ConfigItemStatus, len(ctx.globalStatus.ConfigItems)+1),
		UnknownConfigItems: ctx.globalStatus.UnknownConfigItems,
	}
	for k, v := range ctx.globalStatus.ConfigItems {
		newStatus.ConfigItems[k] = v
	}
	newStatus.ConfigItems[key] = types.ConfigItemStatus{Value: value, Err: errors.New(full)}
	ctx.globalStatus = newStatus
	triggerPublishDevInfo(ctx)
}

// currentClusterConfig returns the published edge-node cluster config, or
// nil if there is none.
func currentClusterConfig(ctx *zedagentContext) *types.EdgeNodeClusterConfig {
	item, err := ctx.pubEdgeNodeClusterConfig.Get("global")
	if err != nil || item == nil {
		return nil
	}
	encc, ok := item.(types.EdgeNodeClusterConfig)
	if !ok {
		return nil
	}
	return &encc
}

// relocateClusterBlocker returns why the node cannot be relocated now, or
// "" if it can. Relocation moves a standalone node only: a node in any
// cluster (single- or multi-node), or still leaving one, must wait until
// the controller has deleted the cluster.
func relocateClusterBlocker(encc *types.EdgeNodeClusterConfig, departing bool) string {
	if departing {
		return "node is still leaving its cluster; waiting"
	}
	if encc != nil && encc.Valid {
		return fmt.Sprintf("node is in cluster %s (%s); delete the cluster first",
			encc.ClusterName, encc.ClusterID.UUID)
	}
	return ""
}
