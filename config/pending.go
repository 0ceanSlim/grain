package config

import (
	"sort"
	"sync"
)

// Sections saved through the admin API since this server instance
// started, waiting for Apply (grain_reloadconfig). Kept here rather than
// in the browser so a page reload still shows them.
var (
	pendingMu       sync.Mutex
	pendingSections = map[string]bool{}
)

// MarkPending records that section was saved and waits for a restart.
func MarkPending(section string) {
	pendingMu.Lock()
	pendingSections[section] = true
	pendingMu.Unlock()
}

// PendingSections returns the sections waiting for Apply, sorted.
func PendingSections() []string {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	out := make([]string, 0, len(pendingSections))
	for s := range pendingSections {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// ClearPending forgets pending sections; a new server instance has
// applied them all.
func ClearPending() {
	pendingMu.Lock()
	pendingSections = map[string]bool{}
	pendingMu.Unlock()
}
