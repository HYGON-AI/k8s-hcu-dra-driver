// Copyright (c) 2026 Hygon Information Technology Co., Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"fmt"
	"strings"
	"time"

	dcgm "github.com/HYGON-AI/hcu-dcgm/v3/pkg/dcgm"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

// monitorMaxFailStreak is the number of consecutive sampling failures after
// which a device is marked Unhealthy (the card may be offline or the driver
// unresponsive).
const monitorMaxFailStreak = 3

// reasonDeviceUnhealthy is the Event reason used when a device is evicted from
// ResourceSlice on behalf of the ResourceClaims still allocated to it.
const reasonDeviceUnhealthy = "DeviceUnhealthy"

// healthTransition records a verdict change detected during one sampling round.
// Collected under s.mu but acted on (API calls) after the lock is released.
type healthTransition struct {
	DeviceName string
	DvInd      int
	Prev       DeviceHealthStatus
	Next       DeviceHealthStatus
	TempC      float64
	FailStreak int
}

// reason explains the Unhealthy verdict in human-readable form.
func (t healthTransition) reason() string {
	if t.TempC >= DeviceMonitorMaxTempC {
		return fmt.Sprintf("board temperature %.1fC >= threshold %.0fC", t.TempC, DeviceMonitorMaxTempC)
	}
	return fmt.Sprintf("%d consecutive sampling failures", t.FailStreak)
}

// DeviceHealthStatus is the tri-state health verdict for one physical HCU.
type DeviceHealthStatus string

const (
	DeviceHealthy   DeviceHealthStatus = "Healthy"
	DeviceUnhealthy DeviceHealthStatus = "Unhealthy"
	DeviceUnknown   DeviceHealthStatus = "Unknown"
)

// DeviceHealthInfo holds the latest metrics snapshot and health verdict for one device.
type DeviceHealthInfo struct {
	DeviceName   string // canonical ResourceSlice device name (PCI-based)
	DvInd        int
	PciBusNumber string

	// Latest metrics snapshot (best-effort; zero values when the query failed).
	TemperatureC   float64
	PowerUsageW    int64
	MemoryUsedMiB  float64
	MemoryTotalMiB float64
	UtilPercent    int

	Health      DeviceHealthStatus
	LastUpdated time.Time
	FailStreak  int // consecutive sampling failures; >= monitorMaxFailStreak marks Unhealthy
}

// sampleDeviceMetrics collects one metrics snapshot for alloc via dcgm.
// Metric fields stay at their zero values when the individual query fails;
// err is non-nil when a baseline query (temperature or utilization) failed.
func sampleDeviceMetrics(alloc *AllocatableDevice) (*DeviceHealthInfo, error) {
	info := &DeviceHealthInfo{
		DeviceName:   alloc.Name,
		DvInd:        alloc.DvInd,
		PciBusNumber: alloc.PciBusNumber,
		LastUpdated:  time.Now(),
	}

	var firstErr error
	markErr := func(what string, err error) {
		if err == nil || firstErr != nil {
			return
		}
		firstErr = fmt.Errorf("%s: %w", what, err)
	}

	temp, err := dcgm.BoardTemperature(alloc.DvInd)
	markErr("temperature", err)
	info.TemperatureC = temp

	util, err := dcgm.HCUUse(alloc.DvInd)
	markErr("utilization", err)
	info.UtilPercent = util

	if power, err := dcgm.Power(alloc.DvInd); err == nil {
		info.PowerUsageW = power
	}
	if total, err := dcgm.MemoryTotal(alloc.DvInd); err == nil {
		info.MemoryTotalMiB = total / (1024 * 1024)
	}
	if used, err := dcgm.MemoryUsed(alloc.DvInd); err == nil {
		info.MemoryUsedMiB = used / (1024 * 1024)
	}

	return info, firstErr
}

// evaluateHealth folds the sample result into the device verdict.
// A sampling failure keeps the previous verdict until the fail streak reaches
// monitorMaxFailStreak, so a transient dcgm error does not flap the device.
func evaluateHealth(info *DeviceHealthInfo, sampleErr error) DeviceHealthStatus {
	if sampleErr != nil {
		info.FailStreak++
		if info.FailStreak >= monitorMaxFailStreak {
			return DeviceUnhealthy
		}
		if info.Health == "" {
			return DeviceUnknown
		}
		return info.Health
	}

	info.FailStreak = 0
	if info.TemperatureC >= DeviceMonitorMaxTempC {
		return DeviceUnhealthy
	}
	return DeviceHealthy
}

// RefreshDeviceHealth samples all allocatable devices and updates health state.
// Returns non-nil when at least one device sampling failed; per-device failures
// only grow that device's fail streak without failing the whole round.
// Unhealthy transitions emit Warning events on the ResourceClaims still
// allocated to the evicted device.
func (s *DeviceState) RefreshDeviceHealth(ctx context.Context) error {
	s.mu.Lock()
	transitions, err := s.refreshDeviceHealth()
	s.mu.Unlock()

	s.emitUnhealthyEvents(ctx, transitions)
	return err
}

// refreshDeviceHealth samples health for every allocatable device and prunes
// health entries for devices that are no longer enumerated.
// Caller must hold s.mu. Returns verdict transitions so events can be emitted
// without holding the lock.
func (s *DeviceState) refreshDeviceHealth() ([]healthTransition, error) {
	var firstErr error
	var transitions []healthTransition
	changed := false

	for _, alloc := range s.allocatable {
		sampled, sampleErr := sampleDeviceMetrics(alloc)
		if sampleErr != nil {
			if firstErr == nil {
				firstErr = sampleErr
			}
			streak := 0
			if existing := s.health[alloc.Name]; existing != nil {
				streak = existing.FailStreak
			}
			klog.Warningf("health sampling failed device=%s dvInd=%d streak=%d: %v",
				alloc.Name, alloc.DvInd, streak+1, sampleErr)
		}

		info := s.health[alloc.Name]
		if info == nil {
			info = &DeviceHealthInfo{Health: DeviceUnknown}
		}

		// Refresh the metrics snapshot only on success so LastUpdated reflects
		// the last good reading; the verdict always runs against the latest info.
		if sampleErr == nil {
			info.DeviceName = sampled.DeviceName
			info.DvInd = sampled.DvInd
			info.PciBusNumber = sampled.PciBusNumber
			info.TemperatureC = sampled.TemperatureC
			info.PowerUsageW = sampled.PowerUsageW
			info.MemoryUsedMiB = sampled.MemoryUsedMiB
			info.MemoryTotalMiB = sampled.MemoryTotalMiB
			info.UtilPercent = sampled.UtilPercent
			info.LastUpdated = sampled.LastUpdated
		}

		prev := info.Health
		info.Health = evaluateHealth(info, sampleErr)
		if prev != info.Health {
			changed = true
			klog.Infof("device health changed: device=%s dvInd=%d %s -> %s (temp=%.1fC util=%d%% memUsed=%.0fMiB)",
				alloc.Name, alloc.DvInd, prev, info.Health, info.TemperatureC, info.UtilPercent, info.MemoryUsedMiB)
			// Start the NoExecute escalation clock at the actual verdict change
			// so escalation timing does not depend on when PublishResources runs.
			if prev != DeviceUnhealthy && info.Health == DeviceUnhealthy {
				s.taints.markIsolated(alloc.Name, time.Now())
			}
			transitions = append(transitions, healthTransition{
				DeviceName: alloc.Name,
				DvInd:      alloc.DvInd,
				Prev:       prev,
				Next:       info.Health,
				TempC:      info.TemperatureC,
				FailStreak: info.FailStreak,
			})
		}
		s.health[alloc.Name] = info
	}

	// Prune entries for devices that disappeared from the last enumeration so
	// the gRPC snapshot and publish filtering do not leak stale cards.
	for name := range s.health {
		if _, ok := s.allocatable[name]; !ok {
			delete(s.health, name)
			changed = true
		}
	}

	if changed {
		s.notifyHealthChangedLocked()
		// Persist isolation timing so NoExecute escalation survives a restart.
		// Only written on transitions to avoid touching disk every sample round.
		if err := s.saveTaintState(); err != nil {
			// Non-fatal: a missed save only risks an inaccurate escalation clock.
			klog.Warningf("save taint state: %v", err)
		}
	}
	return transitions, firstErr
}

// notifyHealthChangedLocked hints listeners that at least one health verdict changed.
// Caller must hold s.mu.
func (s *DeviceState) notifyHealthChangedLocked() {
	select {
	case s.healthCh <- struct{}{}:
	default:
	}
}

// HealthSnapshot returns a copy of the current health map for external
// consumers (health gRPC stream, publish filtering).
func (s *DeviceState) HealthSnapshot() map[string]*DeviceHealthInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := make(map[string]*DeviceHealthInfo, len(s.health))
	for name, info := range s.health {
		cp := *info
		snapshot[name] = &cp
	}
	return snapshot
}

// IsDeviceUnhealthy reports whether a device must be excluded from publishing.
// Unknown devices stay published: absence of data must not pull a working card.
func (s *DeviceState) IsDeviceUnhealthy(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.health[name]
	return ok && info.Health == DeviceUnhealthy
}

// deviceHealthOf returns the verdict for a device from a health snapshot,
// defaulting to Unknown when no sample has been collected yet. The snapshot is
// assumed to be already copied (see HealthSnapshot); the caller controls locking.
func deviceHealthOf(health map[string]*DeviceHealthInfo, name string) DeviceHealthStatus {
	if info, ok := health[name]; ok {
		return info.Health
	}
	return DeviceUnknown
}

// HealthChanges returns the channel hinted on health transitions.
func (s *DeviceState) HealthChanges() <-chan struct{} {
	return s.healthCh
}

// emitUnhealthyEvents reports Unhealthy transitions on the ResourceClaims still
// allocated to the affected device. With DRADeviceTaints enabled the device is
// published with a NoSchedule taint (new allocations blocked, already-allocated
// claims still resolve); with taints disabled the device is omitted from the
// ResourceSlice, so a pod restart leaves the claim unschedulable until the
// device recovers. Events are emitted after the state lock is released;
// failures are logged and never block sampling.
func (s *DeviceState) emitUnhealthyEvents(ctx context.Context, transitions []healthTransition) {
	taintsDisabled := s.taints.taintsDisabled.Load()
	// isolation describes what happened to the device; pendingNote explains the
	// pod-restart risk, which only applies when the device is omitted (taints
	// disabled), not when it is merely tainted.
	isolation := "tainted NoSchedule in ResourceSlice"
	pendingNote := ""
	if taintsDisabled {
		isolation = "removed from ResourceSlice"
		pendingNote = " The allocation of this claim no longer resolves, so its pod will stay Pending after a restart until the device becomes healthy and is republished."
	}

	for _, t := range transitions {
		if t.Next != DeviceUnhealthy {
			continue
		}
		claims, err := s.claimsAllocatedToDevice(ctx, t.DeviceName)
		if err != nil {
			// The claim list is unknown, so we cannot tell whether any claim
			// is affected. Say so explicitly instead of claiming there are none.
			klog.Warningf("device %s (dvInd=%d) %s (%s); unable to determine affected claims: %v",
				t.DeviceName, t.DvInd, isolation, t.reason(), err)
			continue
		}
		if len(claims) == 0 {
			klog.Warningf("device %s (dvInd=%d) %s (%s); no allocated claims on this node are affected",
				t.DeviceName, t.DvInd, isolation, t.reason())
			continue
		}

		names := make([]string, 0, len(claims))
		for _, claim := range claims {
			names = append(names, claim.Namespace+"/"+claim.Name)
		}
		klog.Warningf("device %s (dvInd=%d) %s (%s); affected claims: %s",
			t.DeviceName, t.DvInd, isolation, t.reason(), strings.Join(names, ", "))

		if s.recorder == nil {
			continue
		}
		for _, claim := range claims {
			s.recorder.Eventf(claim, corev1.EventTypeWarning, reasonDeviceUnhealthy,
				"HCU device %s on node %s was marked Unhealthy (%s) and %s.%s Affected claims: %s",
				t.DeviceName, s.nodeName, t.reason(), isolation, pendingNote, strings.Join(names, ", "))
		}
	}
}

// claimsAllocatedToDevice returns ResourceClaims whose allocation still binds
// this node's copy of the given device, whether or not they were prepared yet.
// A non-nil error means the claim list is unknown (API failure or timeout); a
// nil error with an empty slice means the list was fetched and nothing matches.
func (s *DeviceState) claimsAllocatedToDevice(ctx context.Context, deviceName string) ([]*resourceapi.ResourceClaim, error) {
	if s.clientset == nil {
		return nil, nil
	}
	// Bound the API call: this runs on the sampling loop, which must not stall
	// on an unresponsive API server.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	list, err := s.clientset.ResourceV1().ResourceClaims("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list ResourceClaims for device %s: %w", deviceName, err)
	}

	var affected []*resourceapi.ResourceClaim
	for i := range list.Items {
		claim := &list.Items[i]
		if claim.Status.Allocation == nil {
			continue
		}
		for _, result := range claim.Status.Allocation.Devices.Results {
			if result.Driver == DriverName && result.Pool == s.nodeName && result.Device == deviceName {
				affected = append(affected, claim)
				break
			}
		}
	}
	return affected, nil
}
