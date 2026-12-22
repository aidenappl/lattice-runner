package main

import (
	"sort"
	"strings"
	"sync"

	"github.com/docker/docker/api/types"

	dockerclient "github.com/aidenappl/lattice-runner/docker"
)

// containerInventoryNames is every container on the host (any state), by
// canonical name, sorted and de-duplicated. It is sent once per heartbeat as
// container_inventory after the per-container container_sync messages.
//
// container_sync only describes containers that exist, so on its own it can
// never tell lattice-api that one is gone: a container removed outside a
// deployment (APL-963: geo-api-1/2 and photon-blue/green on 2026-12-22) kept
// showing running/healthy. The inventory is the complete list, so lattice-api
// can mark a container absent from it as missing.
func containerInventoryNames(containers []types.Container) []string {
	seen := make(map[string]bool, len(containers))
	out := make([]string, 0, len(containers))
	for _, c := range containers {
		for _, n := range c.Names {
			trimmed := strings.TrimPrefix(n, "/")
			if trimmed == "" {
				continue
			}
			name := dockerclient.CanonicalContainerName(trimmed)
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
			break
		}
	}
	sort.Strings(out)
	return out
}

// busyTracker counts in-flight operations per canonical container name.
type busyTracker struct {
	mu sync.Mutex
	n  map[string]int
}

// busyContainers are containers a recreate is replacing right now: absent from
// Docker's list for a moment by design, so lattice-api skips them.
var busyContainers = &busyTracker{n: map[string]int{}}

// mark records name as busy and returns the func that clears it.
func (b *busyTracker) mark(name string) func() {
	name = dockerclient.CanonicalContainerName(name)
	b.mu.Lock()
	b.n[name]++
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.n[name]--; b.n[name] <= 0 {
			delete(b.n, name)
		}
	}
}

// names is the sorted list of busy names.
func (b *busyTracker) names() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.n))
	for n := range b.n {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// deployingStackNames is every stack with a deployment in progress on this
// runner. Its containers are removed and recreated as part of the deploy.
func deployingStackNames(mu *sync.RWMutex, states map[int]*deploymentRunState) []string {
	mu.RLock()
	defer mu.RUnlock()
	seen := map[string]bool{}
	out := []string{}
	for _, st := range states {
		if st.InProgress && st.StackName != "" && !seen[st.StackName] {
			seen[st.StackName] = true
			out = append(out, st.StackName)
		}
	}
	sort.Strings(out)
	return out
}
