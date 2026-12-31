// Copyright (c) 2026 Hygon Information Technology Co., Ltd.
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"k8s.io/klog/v2"
)

const taintStateFileName = "hcu-dra-driver-taint-state.state"

// persistedTaintState is the on-disk representation of per-device isolation
// timing, so NoExecute escalation survives a driver restart.
type persistedTaintState struct {
	States map[string]persistedTaintEntry `json:"states"`
}

// persistedTaintEntry mirrors taintState fields that must survive a restart.
type persistedTaintEntry struct {
	IsolatedSince time.Time `json:"isolatedSince"`
	Escalated     bool      `json:"escalated"`
}

// taintStateFilePath returns the full path to the taint state file.
func taintStateFilePath(cdiRoot string) string {
	return filepath.Join(cdiRoot, taintStateFileName)
}

// saveTaintState writes the reconciler state to disk atomically.
// Caller must hold s.mu.
func (s *DeviceState) saveTaintState() error {
	out := persistedTaintState{States: make(map[string]persistedTaintEntry, len(s.taints.states))}
	for name, st := range s.taints.states {
		out.States[name] = persistedTaintEntry{IsolatedSince: st.isolatedSince, Escalated: st.escalated}
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal taint state: %w", err)
	}

	// Write to a temp file first and rename for atomicity.
	tmpPath := s.taintStateFile + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return fmt.Errorf("write taint state tmp: %w", err)
	}
	if err := os.Rename(tmpPath, s.taintStateFile); err != nil {
		return fmt.Errorf("rename taint state: %w", err)
	}
	return nil
}

// loadTaintState restores the reconciler state from disk.
// Returns an empty reconciler when the file does not exist; a corrupt file is
// discarded and replaced with an empty state so isolation restarts fresh
// rather than blocking publishing with stale bookkeeping.
func loadTaintState(stateFile string) *taintReconciler {
	r := newTaintReconciler()
	data, err := os.ReadFile(stateFile)
	if err != nil {
		if !os.IsNotExist(err) {
			klog.Warningf("read taint state %s: %v", stateFile, err)
		}
		return r
	}
	if len(data) == 0 {
		return r
	}

	var ps persistedTaintState
	if err := json.Unmarshal(data, &ps); err != nil {
		klog.Warningf("corrupt taint state file %s, starting fresh: %v", stateFile, err)
		return r
	}
	for name, e := range ps.States {
		r.states[name] = &taintState{isolatedSince: e.IsolatedSince, escalated: e.Escalated}
	}
	return r
}
