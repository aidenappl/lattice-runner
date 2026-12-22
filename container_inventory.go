package main

import (
	"sort"
	"strings"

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
