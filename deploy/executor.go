package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"syscall"
	"time"

	dockerclient "github.com/aidenappl/lattice-runner/docker"
	"github.com/aidenappl/lattice-runner/telemetry"
)

// shellMetaChars contains characters that could be used for shell injection.
const shellMetaChars = ";$`|&"

// validContainerName checks that a container name is safe to use.
// Allows alphanumeric, hyphens, underscores, dots, and forward slashes (for compose prefixes).
func validContainerName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for _, c := range name {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '/') {
			return false
		}
	}
	return true
}

// Validate checks the deployment spec for safety and sanity limits.
func (s *DeploymentSpec) Validate() error {
	if len(s.Containers) > 100 {
		return fmt.Errorf("too many containers: %d (max 100)", len(s.Containers))
	}
	if len(s.Networks) > 50 {
		return fmt.Errorf("too many networks: %d (max 50)", len(s.Networks))
	}
	if len(s.Volumes) > 50 {
		return fmt.Errorf("too many volumes: %d (max 50)", len(s.Volumes))
	}
	for i, c := range s.Containers {
		if !validContainerName(c.Name) {
			return fmt.Errorf("container[%d]: invalid name %q", i, c.Name)
		}
		if c.Image == "" {
			return fmt.Errorf("container[%d] %q: image is required", i, c.Name)
		}
		imageRef := c.Image
		if c.Tag != "" {
			imageRef += ":" + c.Tag
		}
		if strings.ContainsAny(imageRef, shellMetaChars) {
			return fmt.Errorf("container[%d] %q: image ref contains shell metacharacters", i, c.Name)
		}
	}
	return nil
}

// DeploymentSpec is the deployment specification received from the orchestrator.
type DeploymentSpec struct {
	DeploymentID int    `json:"deployment_id"`
	StackName    string `json:"stack_name"`
	Strategy     string `json:"strategy"`
	Targeted     bool   `json:"targeted"`
	Force        bool   `json:"force"`
	// PruneStale is lattice-api saying "this spec is the whole stack": remove
	// labelled stack containers it doesn't name even when the spec adds no new
	// name. Without it, an untargeted spec whose names are a strict subset of
	// the stack's running containers is treated as a subset sent without
	// "targeted" and nothing is removed (APL-965). Older APIs never send it.
	PruneStale bool            `json:"prune_stale"`
	Containers []ContainerSpec `json:"containers"`
	Networks   []NetworkSpec   `json:"networks"`
	Volumes    []VolumeSpec    `json:"volumes"`
	// ImagePrune is the stack's post-deploy image prune setting; nil (an
	// older lattice-api) means enabled, keep DEFAULT_IMAGE_KEEP.
	ImagePrune *ImagePruneSpec `json:"image_prune,omitempty"`
}

type ContainerSpec struct {
	ID             int               `json:"id"`
	Name           string            `json:"name"`
	Image          string            `json:"image"`
	Tag            string            `json:"tag"`
	PortMappings   []PortMapping     `json:"port_mappings"`
	EnvVars        map[string]string `json:"env_vars"`
	Volumes        map[string]string `json:"volumes"`
	CPULimit       float64           `json:"cpu_limit"`
	MemoryLimit    int64             `json:"memory_limit"`
	Replicas       int               `json:"replicas"`
	RestartPolicy  string            `json:"restart_policy"`
	Command        []string          `json:"command"`
	Entrypoint     []string          `json:"entrypoint"`
	Networks       []string          `json:"networks"`
	NetworkAliases []string          `json:"network_aliases,omitempty"`
	HealthCheck    *HealthCheck      `json:"health_check,omitempty"`
	Ulimits        []Ulimit          `json:"ulimits,omitempty"`
	RegistryAuth   *RegistryAuth     `json:"registry_auth,omitempty"`
	DependsOn      []string          `json:"depends_on,omitempty"`
}

type HealthCheck struct {
	Test        []string `json:"test"`
	Interval    string   `json:"interval"`
	Timeout     string   `json:"timeout"`
	Retries     int      `json:"retries"`
	StartPeriod string   `json:"start_period"`
}

func (h *HealthCheck) UnmarshalJSON(data []byte) error {
	// Use an alias to avoid infinite recursion
	type Alias HealthCheck
	raw := struct {
		Alias
		Test json.RawMessage `json:"test"`
	}{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*h = HealthCheck(raw.Alias)

	if len(raw.Test) == 0 {
		return nil
	}

	// Try []string first
	var arr []string
	if err := json.Unmarshal(raw.Test, &arr); err == nil {
		h.Test = arr
		return nil
	}

	// Fall back to bare string → ["CMD-SHELL", "command"]
	var s string
	if err := json.Unmarshal(raw.Test, &s); err == nil && s != "" {
		h.Test = []string{"CMD-SHELL", s}
	}

	return nil
}

type PortMapping struct {
	HostPort      string `json:"host_port"`
	ContainerPort string `json:"container_port"`
	Protocol      string `json:"protocol"`
}

type NetworkSpec struct {
	Name   string `json:"name"`
	Driver string `json:"driver"`
}

type VolumeSpec struct {
	Name   string `json:"name"`
	Driver string `json:"driver"`
}

type RegistryAuth struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// ProgressCallback reports deployment progress back to the orchestrator.
type ProgressCallback func(deploymentID int, status string, message string, payload map[string]any)

// Executor handles deployment execution across strategies.
type Executor struct {
	Docker   *dockerclient.Client
	Progress ProgressCallback
}

func NewExecutor(docker *dockerclient.Client, progress ProgressCallback) *Executor {
	return &Executor{Docker: docker, Progress: progress}
}

// Deployment lifecycle event names. Each deployment produces exactly one
// deployment.started and then exactly one of deployment.succeeded or
// deployment.failed, and deployment.failed is the only error-level event for
// the failure itself: callers of Execute must not log the returned error at
// error again.
const (
	EVENT_DEPLOYMENT_STARTED   = "deployment.started"
	EVENT_DEPLOYMENT_SUCCEEDED = "deployment.succeeded"
	EVENT_DEPLOYMENT_FAILED    = "deployment.failed"
)

// Steps a deployment can fail at, reported as failed_step.
const (
	STEP_VALIDATE  = "validate"
	STEP_PREFLIGHT = "preflight"
	STEP_STRATEGY  = "strategy"
	STEP_VERIFY    = "verify"
	// The runner fails these before Execute: the command's spec did not
	// parse, or its stack already has a deployment in flight.
	STEP_PARSE    = "parse"
	STEP_CONFLICT = "conflict"
)

// Execute runs a deployment according to the specified strategy, and reports
// its start and its outcome (with duration) as lifecycle events.
func (e *Executor) Execute(ctx context.Context, spec DeploymentSpec) error {
	start := time.Now()
	fields := []any{
		"component", "deploy",
		"deployment_id", spec.DeploymentID,
		"stack", spec.StackName,
		"strategy", spec.Strategy,
		"container_count", len(spec.Containers),
	}
	slog.InfoContext(ctx, "deployment started", append(fields, "event", EVENT_DEPLOYMENT_STARTED)...)

	step, err := e.execute(ctx, spec)
	durationMS := time.Since(start).Milliseconds()
	if err != nil {
		slog.ErrorContext(ctx, "deployment failed", append(fields,
			"event", EVENT_DEPLOYMENT_FAILED,
			"duration_ms", durationMS,
			"failed_step", step,
			"error", err,
		)...)
		return err
	}
	slog.InfoContext(ctx, "deployment succeeded", append(fields,
		"event", EVENT_DEPLOYMENT_SUCCEEDED,
		"duration_ms", durationMS,
	)...)
	return nil
}

// execute is the body of Execute. On failure it also names the step that
// failed.
func (e *Executor) execute(ctx context.Context, spec DeploymentSpec) (string, error) {
	if err := spec.Validate(); err != nil {
		return STEP_VALIDATE, fmt.Errorf("spec validation failed: %w", err)
	}

	// Pre-flight check: ensure sufficient disk space
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/", &stat); err == nil {
		availGB := float64(stat.Bavail*uint64(stat.Bsize)) / (1024 * 1024 * 1024)
		if availGB < 1.0 {
			return STEP_PREFLIGHT, fmt.Errorf("insufficient disk space: %.1fGB available, need at least 1GB", availGB)
		}
	}

	e.reportProgress(spec.DeploymentID, "deploying", fmt.Sprintf("starting deployment: strategy=%s, containers=%d, networks=%d, volumes=%d",
		spec.Strategy, len(spec.Containers), len(spec.Networks), len(spec.Volumes)), nil)

	// Create networks
	for _, net := range spec.Networks {
		driver := net.Driver
		if driver == "" {
			driver = "bridge"
		}
		e.reportProgress(spec.DeploymentID, "deploying", fmt.Sprintf("ensuring network: %s (driver=%s)", net.Name, driver),
			map[string]any{"step": "network"})
		if err := e.Docker.CreateNetwork(ctx, net.Name, driver); err != nil {
			slog.WarnContext(ctx, "deploy network create failed, may already exist", "component", "deploy", "deployment_id", spec.DeploymentID, "stack", spec.StackName,
				"network", net.Name, "error", err)
		}
	}

	// Create volumes
	for _, vol := range spec.Volumes {
		driver := vol.Driver
		if driver == "" {
			driver = "local"
		}
		e.reportProgress(spec.DeploymentID, "deploying", fmt.Sprintf("ensuring volume: %s (driver=%s)", vol.Name, driver),
			map[string]any{"step": "volume"})
		if err := e.Docker.CreateVolume(ctx, vol.Name, driver); err != nil {
			slog.WarnContext(ctx, "deploy volume create failed, may already exist", "component", "deploy", "deployment_id", spec.DeploymentID, "stack", spec.StackName,
				"volume", vol.Name, "error", err)
		}
	}

	// Hold every container this deployment replaces for the rest of it,
	// rollback and verification included, so a token-triggered recreate (or any
	// other container action) of the same container waits instead of racing it.
	// See deploy/locks.go for the 2026-10-17 failure this prevents.
	defer lockSpecContainers(ctx, spec)()

	// Clean up stale containers from this stack that are no longer in the spec
	// (e.g. renamed or removed from compose). This prevents port conflicts and
	// orphaned containers when compose services are renamed.
	// Skip cleanup for targeted deploys — the spec only contains a subset of
	// the stack's containers, so non-targeted containers must not be removed.
	if !spec.Targeted {
		e.cleanupStaleContainers(ctx, spec)
	}

	// Force deploy: remove ALL existing stack containers (including ones in the
	// spec) so every container is recreated from scratch. This is used after
	// failed deployments to guarantee a clean slate.
	if spec.Force {
		e.forceRemoveAllStackContainers(ctx, spec)
	}

	var err error
	strategyName := spec.Strategy
	switch spec.Strategy {
	case "rolling":
		err = e.executeRolling(ctx, spec)
	case "blue-green":
		err = e.executeBlueGreen(ctx, spec)
	case "canary":
		err = e.executeCanary(ctx, spec)
	default:
		strategyName = "rolling (default)"
		err = e.executeRolling(ctx, spec) // default to rolling
	}

	if err != nil {
		e.reportProgress(spec.DeploymentID, "failed", fmt.Sprintf("deployment failed during %s: %v", strategyName, err), nil)
		return STEP_STRATEGY, err
	}

	// Post-deploy verification: check containers at intervals to ensure they
	// stabilize and don't immediately crash-loop.
	if verifyErr := e.postDeployVerify(ctx, spec); verifyErr != nil {
		e.reportProgress(spec.DeploymentID, "failed", fmt.Sprintf("post-deploy verification failed: %v", verifyErr), nil)
		return STEP_VERIFY, verifyErr
	}

	// The new containers passed verification, so the previous images are
	// only rollback insurance now: keep the newest N per repository and
	// remove the rest. Never fails the deploy.
	e.pruneImages(ctx, spec)

	e.reportProgress(spec.DeploymentID, "deployed", fmt.Sprintf("deployment completed successfully via %s strategy", strategyName), nil)
	return "", nil
}

// logCleanupErr logs a best-effort step (stopping, killing or removing a
// container) that failed. The deployment carries on either way, but what the
// failure leaves behind — a container still running, or an orphan — must be
// visible. It is attributed to its caller. A nil err logs nothing.
func logCleanupErr(ctx context.Context, level slog.Level, err error, msg string, spec DeploymentSpec, args ...any) {
	if err == nil {
		return
	}
	attrs := append([]any{"component", "deploy", "deployment_id", spec.DeploymentID, "stack", spec.StackName, "error", err}, args...)
	telemetry.LogAt(ctx, 1, level, msg, attrs...)
}

// cleanupDecision reports whether a container should be removed ahead of a
// deployment, and why.
//
// Pure, so the safety rules can be asserted directly — the surrounding function
// needs a live Docker daemon, and these rules are the ones where a mistake
// destroys somebody's data rather than merely failing a deploy.
func cleanupDecision(
	labels map[string]string,
	name string,
	publicPorts []uint16,
	stackName string,
	specNames map[string]bool,
	neededPorts map[string]bool,
	pruneStack bool,
) (bool, string) {
	// Foreign containers are never touched. Silently killing a legitimate
	// non-Lattice service to free a port would be far worse than failing the
	// bind, which is what the strategy will do instead.
	if labels["managed-by"] != "lattice" {
		return false, ""
	}

	// Managed databases are Lattice-managed but are not stack containers: they
	// carry managed-by=lattice with no lattice-stack label. Without this guard
	// the port-conflict fallback below would stop and remove a live database to
	// hand its host port to a deploying stack, and an empty stackName would
	// match every database via the stack check. Databases have their own
	// lifecycle; only the db_* commands may remove them.
	if labels["lattice-type"] == "database" {
		return false, ""
	}

	canonical := dockerclient.CanonicalContainerName(name)
	if specNames[canonical] || specNames[name] {
		return false, ""
	}

	// Check 1: container belongs to this stack but is not in the new spec.
	// pruneStack is false when the spec looks like an untargeted subset
	// (see subsetWithoutPrune); then stack containers are left alone.
	if labels["lattice-stack"] == stackName {
		if !pruneStack {
			return false, ""
		}
		return true, fmt.Sprintf("stale stack container (was in stack %q, not in new spec)", stackName)
	}

	// Check 2: container holds a port the new spec needs. This is a fallback for
	// Lattice-managed stack containers predating the lattice-stack label, not a
	// mechanism for reclaiming ports from anything else.
	for _, p := range publicPorts {
		if neededPorts[fmt.Sprintf("%d", p)] {
			return true, fmt.Sprintf("holds port %d needed by new spec", p)
		}
	}

	return false, ""
}

// cleanupStaleContainers finds containers that belong to this stack (via the
// lattice-stack label) but are NOT in the new deployment spec. These are
// containers that were renamed or removed from the compose file. They must be
// stopped before deploying to free ports and avoid orphans.
//
// IMPORTANT: this only ever touches Lattice-managed containers
// (managed-by=lattice) — anything else is skipped up front and never stopped.
// A foreign (non-Lattice) container holding a needed host port is deliberately
// left running: silently killing a legitimate non-Lattice service to free a
// port would be far worse than failing the port bind. Such a conflict surfaces
// as a bind error from the strategy, not a stealth stop here.
//
// The port-conflict check (Check 2) is therefore a fallback for Lattice-managed
// containers that predate the lattice-stack label (so Check 1 can't match them),
// NOT a mechanism for reclaiming ports from foreign containers.
func (e *Executor) cleanupStaleContainers(ctx context.Context, spec DeploymentSpec) {
	// Build set of canonical names in the new spec
	specNames := make(map[string]bool)
	for _, c := range spec.Containers {
		specNames[c.Name] = true
	}

	// Build set of host ports needed by the new spec
	neededPorts := make(map[string]bool)
	for _, c := range spec.Containers {
		for _, pm := range c.PortMappings {
			if pm.HostPort != "" {
				neededPorts[pm.HostPort] = true
			}
		}
	}

	containers, err := e.Docker.ListContainers(ctx, "")
	if err != nil {
		slog.ErrorContext(ctx, "deploy cleanup failed to list containers", "component", "deploy", "deployment_id", spec.DeploymentID, "stack", spec.StackName, "error", err)
		return
	}

	running := make([]string, 0, len(containers))
	for _, c := range containers {
		if len(c.Names) == 0 || c.Labels["managed-by"] != "lattice" || c.Labels["lattice-stack"] != spec.StackName {
			continue
		}
		running = append(running, dockerclient.CanonicalContainerName(strings.TrimPrefix(c.Names[0], "/")))
	}
	pruneStack := !subsetWithoutPrune(spec, specNames, running)
	if !pruneStack {
		slog.WarnContext(ctx, "deploy cleanup skipped: untargeted spec is a strict subset of the running stack and prune_stale is not set", "component", "deploy", "deployment_id", spec.DeploymentID, "stack", spec.StackName,
			"spec_containers", len(specNames), "running_containers", len(running))
		e.reportProgress(spec.DeploymentID, "deploying",
			"keeping stack containers not in this deployment (subset sent without targeted or prune_stale)",
			map[string]any{"step": "cleanup"})
	}

	for _, c := range containers {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		if name == "" {
			continue
		}

		publicPorts := make([]uint16, 0, len(c.Ports))
		for _, p := range c.Ports {
			if p.PublicPort > 0 {
				publicPorts = append(publicPorts, p.PublicPort)
			}
		}

		shouldRemove, reason := cleanupDecision(c.Labels, name, publicPorts, spec.StackName, specNames, neededPorts, pruneStack)

		if shouldRemove {
			slog.InfoContext(ctx, "deploy cleanup removing container", "component", "deploy", "deployment_id", spec.DeploymentID, "stack", spec.StackName,
				"container", name, "reason", reason)
			e.reportProgress(spec.DeploymentID, "deploying",
				fmt.Sprintf("removing stale container %s (%s)", name, reason),
				map[string]any{"step": "cleanup"})
			if err := e.Docker.StopAndRemoveContainer(ctx, c.ID, 10); err != nil {
				slog.ErrorContext(ctx, "deploy cleanup failed to remove container", "component", "deploy", "deployment_id", spec.DeploymentID, "stack", spec.StackName,
					"container", name, "error", err)
			}
		}
	}
}

// subsetWithoutPrune reports whether an untargeted spec must not prune the
// stack: prune_stale is unset and every name in the spec is already running
// while some running stack container is missing from it. That is the shape of
// a subset sent without "targeted" (APL-961: geo-api and Photon deleted).
//
// A compose rename is unaffected: the renamed service's new name isn't running
// yet, so the spec is not a subset and the old container is still removed.
// The cost is that a service deleted from compose (no rename) lingers until a
// deploy with prune_stale, which lattice-api sends on every full-stack deploy.
func subsetWithoutPrune(spec DeploymentSpec, specNames map[string]bool, running []string) bool {
	if spec.PruneStale {
		return false
	}
	runningSet := make(map[string]bool, len(running))
	for _, n := range running {
		runningSet[n] = true
	}
	for n := range specNames {
		if !runningSet[n] {
			return false
		}
	}
	for n := range runningSet {
		if !specNames[n] {
			return true
		}
	}
	return false
}

// forceRemoveAllStackContainers stops and removes every container belonging to
// this stack, including containers that ARE in the new spec. This guarantees a
// clean slate so the deployment strategy recreates everything from scratch.
func (e *Executor) forceRemoveAllStackContainers(ctx context.Context, spec DeploymentSpec) {
	containers, err := e.Docker.ListContainers(ctx, "")
	if err != nil {
		slog.ErrorContext(ctx, "deploy force cleanup failed to list containers", "component", "deploy", "deployment_id", spec.DeploymentID, "stack", spec.StackName, "error", err)
		return
	}

	for _, c := range containers {
		if c.Labels["managed-by"] != "lattice" {
			continue
		}
		// Never force-remove a managed database. It has no lattice-stack label,
		// so an empty spec.StackName would otherwise match every one of them.
		if c.Labels["lattice-type"] == "database" {
			continue
		}
		if c.Labels["lattice-stack"] != spec.StackName {
			continue
		}

		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		if name == "" {
			name = c.ID[:12]
		}

		slog.InfoContext(ctx, "deploy force cleanup removing container", "component", "deploy", "deployment_id", spec.DeploymentID, "stack", spec.StackName, "container", name)
		e.reportProgress(spec.DeploymentID, "deploying",
			fmt.Sprintf("force removing container %s", name),
			map[string]any{"step": "force_cleanup"})
		if err := e.Docker.StopAndRemoveContainer(ctx, c.ID, 10); err != nil {
			slog.ErrorContext(ctx, "deploy force cleanup failed to remove container", "component", "deploy", "deployment_id", spec.DeploymentID, "stack", spec.StackName,
				"container", name, "error", err)
		}
	}
}

// postDeployVerify checks that all deployed containers remain healthy over
// a verification window. Runs 6 checks at 10-second intervals (60s total).
// Detects containers that stopped, entered a restart loop, or failed health
// checks shortly after deployment — the most common failure pattern.
func (e *Executor) postDeployVerify(ctx context.Context, spec DeploymentSpec) error {
	const (
		verifyChecks   = 6
		verifyInterval = 10 * time.Second
	)

	// Build expected container names (accounting for replicas)
	expected := make(map[string]bool)
	for _, c := range spec.Containers {
		replicas := c.Replicas
		if replicas <= 0 {
			replicas = 1
		}
		if replicas == 1 {
			expected[c.Name] = true
		} else {
			for r := 1; r <= replicas; r++ {
				expected[fmt.Sprintf("%s-%d", c.Name, r)] = true
			}
		}
	}

	e.reportProgress(spec.DeploymentID, "validating",
		fmt.Sprintf("verifying deployment health (%d checks over %s)", verifyChecks, time.Duration(verifyChecks)*verifyInterval),
		map[string]any{"step": "verify-0", "verify_check": 0, "verify_total": verifyChecks, "container_count": len(expected)})

	for check := 1; check <= verifyChecks; check++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(verifyInterval):
		}

		containers, err := e.Docker.ListContainers(ctx, "")
		if err != nil {
			slog.WarnContext(ctx, "deploy verify failed to list containers, will retry next check", "component", "deploy", "deployment_id", spec.DeploymentID, "stack", spec.StackName,
				"attempt", check, "error", err)
			continue
		}

		// Build a map of running containers by canonical name
		running := make(map[string]string) // canonical name -> state
		for _, c := range containers {
			name := ""
			if len(c.Names) > 0 {
				name = strings.TrimPrefix(c.Names[0], "/")
			}
			canonical := dockerclient.CanonicalContainerName(name)
			running[canonical] = c.State
		}

		var issues []string

		for name := range expected {
			state, found := running[name]
			if !found {
				issues = append(issues, fmt.Sprintf("%s: not found (removed or crashed)", name))
				continue
			}
			switch state {
			case "running":
				// Good — also check for restart loops via inspect
				id := ""
				for _, c := range containers {
					for _, n := range c.Names {
						cn := dockerclient.CanonicalContainerName(strings.TrimPrefix(n, "/"))
						if cn == name {
							id = c.ID
						}
					}
				}
				if id != "" {
					if info, err := e.Docker.InspectContainer(ctx, id); err == nil {
						if info.RestartCount > 0 {
							issues = append(issues, fmt.Sprintf("%s: restarted %d times since deploy", name, info.RestartCount))
						}
						if info.State != nil && info.State.Health != nil && info.State.Health.Status == "unhealthy" {
							issues = append(issues, fmt.Sprintf("%s: health check reports unhealthy", name))
						}
					}
				}
			case "restarting":
				issues = append(issues, fmt.Sprintf("%s: stuck in restarting state", name))
			case "exited", "dead":
				issues = append(issues, fmt.Sprintf("%s: exited (state=%s)", name, state))
			}
		}

		verifyPayload := map[string]any{
			"step":            fmt.Sprintf("verify-%d", check),
			"verify_check":    check,
			"verify_total":    verifyChecks,
			"container_count": len(expected),
		}

		if len(issues) > 0 {
			msg := fmt.Sprintf("verify check %d/%d: %s", check, verifyChecks, strings.Join(issues, "; "))
			e.reportProgress(spec.DeploymentID, "validating", msg, verifyPayload)

			// On the final check, if there are still issues, fail the deployment
			if check == verifyChecks {
				return fmt.Errorf("containers unhealthy after %d checks: %s", verifyChecks, strings.Join(issues, "; "))
			}
		} else {
			e.reportProgress(spec.DeploymentID, "validating",
				fmt.Sprintf("verify check %d/%d: all containers healthy", check, verifyChecks),
				verifyPayload)
		}
	}

	return nil
}

func (e *Executor) reportProgress(deploymentID int, status, message string, extra map[string]any) {
	if e.Progress != nil {
		payload := map[string]any{
			"deployment_id": deploymentID,
			"status":        status,
			"message":       message,
		}
		for k, v := range extra {
			payload[k] = v
		}
		e.Progress(deploymentID, status, message, payload)
	}
}

// Ulimit is one container resource limit (compose `ulimits`), e.g.
// {name: nofile, soft: 262144, hard: 262144}. -1 means unlimited.
type Ulimit struct {
	Name string `json:"name"`
	Soft int64  `json:"soft"`
	Hard int64  `json:"hard"`
}

// convertUlimits converts deploy ulimits to docker ulimits.
func convertUlimits(in []Ulimit) []dockerclient.Ulimit {
	if len(in) == 0 {
		return nil
	}
	out := make([]dockerclient.Ulimit, len(in))
	for i, u := range in {
		out[i] = dockerclient.Ulimit{Name: u.Name, Soft: u.Soft, Hard: u.Hard}
	}
	return out
}

// convertHealthCheck converts a deploy HealthCheck to a docker HealthCheck.
func convertHealthCheck(hc *HealthCheck) *dockerclient.HealthCheck {
	if hc == nil {
		return nil
	}
	return &dockerclient.HealthCheck{
		Test:        hc.Test,
		Interval:    hc.Interval,
		Timeout:     hc.Timeout,
		Retries:     hc.Retries,
		StartPeriod: hc.StartPeriod,
	}
}

// ParseDeploymentSpec parses a JSON payload into a DeploymentSpec.
func ParseDeploymentSpec(payload map[string]any) (*DeploymentSpec, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}
	var spec DeploymentSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		return nil, fmt.Errorf("unmarshal spec: %w", err)
	}
	return &spec, nil
}
