// Copyright (c) 2026 Hygon Information Technology Co., Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"sync/atomic"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"
)

// DeviceTaint key/value published to mark an HCU device unhealthy. Devices that
// recover get the taint removed; a NoExecute effect additionally evicts already
// running pods whose claims do not tolerate the taint.
const (
	taintKeyHealth       = "dra.hygon.com/health"
	taintValueNoSchedule = "unschedulable"
	taintValueNoExecute  = "evict"
)

// taintState is the reconciler's per-device bookkeeping.
// Not safe for concurrent use; the caller (DeviceState.mu) serializes access.
type taintState struct {
	// isolatedSince records when the device first became Unhealthy and got a
	// NoSchedule taint. Used to decide NoExecute escalation. Zero means not isolated.
	isolatedSince time.Time
	// escalated is true once the device has been promoted to NoExecute, so a
	// still-Unhealthy device does not flap back to NoSchedule before recovery.
	escalated bool
}

// taintReconciler computes desired DeviceTaints from health snapshots and
// tracks per-device isolation timing. It is owned by DeviceState and guarded by
// DeviceState.mu except for taintsDisabled, which is atomic: it is set from
// HandleError on the kubeletplugin background goroutine, concurrent with
// PublishResources running on the main goroutine.
type taintReconciler struct {
	// taintsDisabled is set when the apiserver rejected DRADeviceTaints (feature
	// gate off); once true, taints are never published and unhealthy devices
	// fall back to being omitted from the ResourceSlice.
	taintsDisabled atomic.Bool

	states map[string]*taintState
}

// newTaintReconciler returns a reconciler with empty per-device state.
func newTaintReconciler() *taintReconciler {
	return &taintReconciler{states: make(map[string]*taintState)}
}

// markIsolated records the moment a device transitions into Unhealthy, so the
// NoExecute escalation clock starts from the actual verdict change rather than
// from whenever PublishResources next runs. No-op if the device is already
// tracked (e.g. Unhealthy -> Unknown -> Unhealthy within the dwell time must
// not reset the clock).
//
// Caller must hold s.mu.
func (r *taintReconciler) markIsolated(name string, now time.Time) {
	if r.taintsDisabled.Load() {
		return
	}
	if _, ok := r.states[name]; !ok {
		r.states[name] = &taintState{isolatedSince: now}
	}
}

// desiredTaints returns the taints a device should carry given its health
// verdict, or nil when no taint is desired. It advances the per-device
// isolation state in place.
//
// Caller must hold s.mu.
func (r *taintReconciler) desiredTaints(name string, health DeviceHealthStatus, now time.Time) []resourceapi.DeviceTaint {
	if r.taintsDisabled.Load() {
		return nil
	}

	switch health {
	case DeviceHealthy:
		// Recovery: clear isolation bookkeeping so a future Unhealthy streak
		// restarts the escalation clock from zero.
		delete(r.states, name)
		return nil
	case DeviceUnknown:
		// Absence of data is not recovery: keep whatever taint was already
		// published so the device is not prematurely re-admitted.
		if st, ok := r.states[name]; ok {
			return currentTaint(st)
		}
		return nil
	case DeviceUnhealthy:
		st := r.states[name]
		if st == nil {
			// Fallback: markIsolated should have run during sampling, but a
			// restart or a missed transition must still isolate the device.
			st = &taintState{isolatedSince: now}
			r.states[name] = st
		}
		// Escalate to NoExecute after the configured dwell time. Once escalated,
		// stay escalated until recovery to avoid NoSchedule<->NoExecute flapping.
		if !st.escalated && DeviceTaintEscalateSec > 0 &&
			now.Sub(st.isolatedSince) >= time.Duration(DeviceTaintEscalateSec)*time.Second {
			st.escalated = true
			klog.Infof("device taint escalated to NoExecute: device=%s after %ds unhealthy",
				name, DeviceTaintEscalateSec)
		}
		return currentTaint(st)
	}
	return nil
}

// currentTaint renders the taint slice for an isolated device. The controller
// fills TimeAdded on create/update, so the driver only sets key/value/effect.
func currentTaint(st *taintState) []resourceapi.DeviceTaint {
	if st.escalated {
		return []resourceapi.DeviceTaint{{
			Key:    taintKeyHealth,
			Value:  taintValueNoExecute,
			Effect: resourceapi.DeviceTaintEffectNoExecute,
		}}
	}
	return []resourceapi.DeviceTaint{{
		Key:    taintKeyHealth,
		Value:  taintValueNoSchedule,
		Effect: resourceapi.DeviceTaintEffectNoSchedule,
	}}
}

// disableOnDroppedFields marks taint publishing disabled. Called from
// HandleError when the apiserver drops the DRADeviceTaints field. Idempotent:
// the fallback is logged only once.
func (r *taintReconciler) disableOnDroppedFields() {
	if r.taintsDisabled.CompareAndSwap(false, true) {
		klog.Warningf("DRADeviceTaints disabled by apiserver; falling back to omitting unhealthy devices from ResourceSlice")
	}
}
