package sandbox

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"devsandbox/internal/notice"
)

// DockerVolumePrefix is the prefix used for devsandbox Docker volumes
const DockerVolumePrefix = "devsandbox-"

// DockerContainerName generates the Docker container name for a project directory.
// Format: devsandbox-<project>-<hash>
// This must match the naming convention used by the Docker isolator.
func DockerContainerName(projectDir string) string {
	projectName := filepath.Base(projectDir)
	hash := sha256.Sum256([]byte(projectDir))
	return fmt.Sprintf("devsandbox-%s-%x", projectName, hash[:8])
}

// ListDockerSandboxes returns metadata for all devsandbox Docker containers.
func ListDockerSandboxes() ([]*Metadata, error) {
	_, err := exec.LookPath("docker")
	if err != nil {
		return nil, nil
	}

	// List containers with devsandbox label
	cmd := exec.Command("docker", "ps", "-a",
		"--filter", "label=devsandbox=true",
		"--format", "{{json .}}")

	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("failed to list docker containers: %w", err)
	}

	var sandboxes []*Metadata

	lines := strings.SplitSeq(strings.TrimSpace(string(output)), "\n")
	for line := range lines {
		if line == "" {
			continue
		}

		var container struct {
			ID      string `json:"ID"`
			Names   string `json:"Names"`
			State   string `json:"State"`
			Status  string `json:"Status"`
			Labels  string `json:"Labels"`
			Created string `json:"CreatedAt"`
		}
		if err := json.Unmarshal([]byte(line), &container); err != nil {
			continue
		}

		// Parse labels
		labels := parseLabels(container.Labels)

		projectDir := labels["devsandbox.project_dir"]
		if projectDir == "" {
			projectDir = "(unknown)"
		}
		projectName := labels["devsandbox.project_name"]
		if projectName == "" {
			projectName = container.Names
		}

		// Parse creation time
		createdAt := time.Now()
		if t, err := time.Parse("2006-01-02 15:04:05 -0700 MST", container.Created); err == nil {
			createdAt = t
		}

		// Check if orphaned
		orphaned := false
		if projectDir != "(unknown)" {
			if _, err := os.Stat(projectDir); os.IsNotExist(err) {
				orphaned = true
			}
		}

		m := &Metadata{
			Name:        projectName,
			ProjectDir:  projectDir,
			CreatedAt:   createdAt,
			LastUsed:    createdAt,
			Shell:       ShellBash,
			Isolation:   IsolationDocker,
			SandboxRoot: container.Names, // Container name for removal
			State:       container.State,
			Orphaned:    orphaned,
		}

		sandboxes = append(sandboxes, m)
	}

	return sandboxes, nil
}

// parseLabels parses Docker label string (format: "key1=val1,key2=val2") into map.
// Note: This format is ambiguous if values contain commas. Our labels
// (devsandbox.*) use simple values that don't contain commas.
func parseLabels(labelStr string) map[string]string {
	labels := make(map[string]string)
	if labelStr == "" {
		return labels
	}
	for pair := range strings.SplitSeq(labelStr, ",") {
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) == 2 {
			labels[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
		}
	}
	return labels
}

// RemoveDockerVolume removes a Docker volume
func RemoveDockerVolume(volumeName string) error {
	cmd := exec.Command("docker", "volume", "rm", volumeName)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to remove volume %s: %s", volumeName, string(output))
	}
	return nil
}

const (
	dockerRemoveTimeout = 5 * time.Minute
	dockerProbeTimeout  = 30 * time.Second
)

// RemoveDockerContainer stops and removes a Docker container,
// along with its project network and optionally volumes. It returns an error
// wrapping ErrSandboxBusy, and removes nothing, while a session uses the container.
func RemoveDockerContainer(containerName string, removeVolumes bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), dockerRemoveTimeout)
	defer cancel()
	gate, err := reserveIdleContainer(ctx, containerName)
	if err != nil {
		return err
	}
	defer func() { _ = gate.Release() }()

	// Only the container knows its network and volumes, but Docker refuses to
	// remove them while it exists.
	network, err := containerNetwork(ctx, "docker", containerName)
	if err != nil {
		notice.Warn("project network not removed: %v", err)
	}
	var volumes []string
	if removeVolumes {
		volumes = GetContainerVolumes(containerName)
	}

	// Stop if running
	stopCmd := exec.CommandContext(ctx, "docker", "stop", containerName)
	_ = stopCmd.Run() // Ignore error if already stopped

	// Remove container
	rmCmd := exec.CommandContext(ctx, "docker", "rm", containerName)
	output, err := rmCmd.CombinedOutput()
	if ctx.Err() != nil {
		return fmt.Errorf("failed to remove container %s: docker did not answer within %s", containerName, dockerRemoveTimeout)
	}
	if err != nil {
		return fmt.Errorf("failed to remove container %s: %s", containerName, string(output))
	}

	if err := removeProjectVolumes(volumes); err != nil {
		notice.Warn("failed to remove volumes for %s: %v", containerName, err)
	}
	if network != "" {
		if err := RemoveDockerNetwork("docker", network, containerName); err != nil {
			notice.Warn("%v", err)
		}
	}
	return nil
}

// SessionActive reports whether a session uses the sandbox. A Docker entry of
// ListDockerSandboxes names a container instead of a directory, so it is checked
// through the container's locks and running execs.
func SessionActive(m *Metadata) (bool, error) {
	if m.Isolation != IsolationDocker || filepath.IsAbs(m.SandboxRoot) {
		return IsSessionActive(m.SandboxRoot), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), dockerProbeTimeout)
	defer cancel()
	gate, err := reserveIdleContainer(ctx, m.SandboxRoot)
	switch {
	case errors.Is(err, ErrSandboxBusy):
		return true, nil
	case isContainerNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	}
	return false, gate.Release()
}

// removeProjectVolumes removes the devsandbox-prefixed volumes in the list
// (including per-project cache volumes).
func removeProjectVolumes(volumes []string) error {
	var errs []string
	for _, vol := range volumes {
		if !strings.HasPrefix(vol, DockerVolumePrefix) {
			continue
		}
		// Per-project cache volumes (devsandbox-cache-*) are cleaned up with the container
		// since each project has its own isolated cache volume.
		if err := RemoveDockerVolume(vol); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", vol, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("failed to remove volumes: %s", strings.Join(errs, "; "))
	}
	return nil
}

// GetContainerVolumes returns the names of Docker volumes mounted by a container.
func GetContainerVolumes(containerName string) []string {
	cmd := exec.Command("docker", "inspect", "--format",
		`{{ range .Mounts }}{{ if eq .Type "volume" }}{{ println .Name }}{{ end }}{{ end }}`,
		containerName)
	output, err := cmd.Output()
	if err != nil {
		return nil
	}

	var volumes []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			volumes = append(volumes, line)
		}
	}
	return volumes
}

// GetDockerVolumeSizes returns a map of devsandbox volume names to their sizes in bytes.
// Parses the output of `docker system df -v`. Returns an empty map on any failure.
func GetDockerVolumeSizes() map[string]int64 {
	sizes := make(map[string]int64)

	cmd := exec.Command("docker", "system", "df", "-v")
	output, err := cmd.Output()
	if err != nil {
		return sizes
	}

	scanner := bufio.NewScanner(strings.NewReader(string(output)))
	inVolumes := false
	headerSkipped := false

	for scanner.Scan() {
		line := scanner.Text()

		// Look for the volumes section
		if strings.HasPrefix(line, "Local Volumes space usage:") {
			inVolumes = true
			headerSkipped = false
			continue
		}

		// Detect the end of volumes section (next section or empty line after data)
		if inVolumes && (strings.HasPrefix(line, "Build cache") || strings.HasPrefix(line, "Images space") || strings.HasPrefix(line, "Containers space")) {
			break
		}

		if !inVolumes {
			continue
		}

		// Skip the column header line
		if !headerSkipped {
			if strings.Contains(line, "VOLUME NAME") || strings.Contains(line, "LINKS") {
				headerSkipped = true
			}
			continue
		}

		// Skip empty lines
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		// Parse volume line: VOLUME_NAME  LINKS  SIZE
		fields := strings.Fields(trimmed)
		if len(fields) < 3 {
			continue
		}

		volName := fields[0]
		if !strings.HasPrefix(volName, DockerVolumePrefix) {
			continue
		}

		sizeStr := fields[len(fields)-1]
		sizes[volName] = parseDockerSize(sizeStr)
	}

	return sizes
}

// parseDockerSize converts a Docker size string (e.g., "1.5GB", "250MB", "45.2kB", "0B")
// to bytes. Returns 0 for invalid or empty input.
func parseDockerSize(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}

	// Find where the numeric part ends and the unit begins
	unitIdx := -1
	for i, c := range s {
		if c != '.' && (c < '0' || c > '9') {
			unitIdx = i
			break
		}
	}

	if unitIdx <= 0 {
		// No unit found or empty numeric part
		return 0
	}

	numStr := s[:unitIdx]
	unit := s[unitIdx:]

	num, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return 0
	}

	var multiplier float64
	switch strings.ToUpper(unit) {
	case "B":
		multiplier = 1
	case "KB":
		multiplier = 1000
	case "MB":
		multiplier = 1000 * 1000
	case "GB":
		multiplier = 1000 * 1000 * 1000
	case "TB":
		multiplier = 1000 * 1000 * 1000 * 1000
	default:
		return 0
	}

	return int64(math.Round(num * multiplier))
}

// RemoveSandboxByType removes a sandbox based on its isolation type.
// When removeVolumes is true, Docker sandbox volumes are also removed.
//
// beforeRemove, when non-nil, runs before the sandbox directory goes, while no
// session can start in it; an error from it keeps the directory. A sandbox that a
// session uses is kept, and the error wraps ErrSandboxBusy.
func RemoveSandboxByType(m *Metadata, removeVolumes bool, beforeRemove func() error) error {
	if m.Isolation != IsolationDocker {
		return removeIdleSandboxRoot(m.SandboxRoot, beforeRemove)
	}
	// When discovered via disk listing (ListSandboxes), SandboxRoot is a
	// filesystem path. For Docker-listed sandboxes, it is the container name.
	if !filepath.IsAbs(m.SandboxRoot) {
		// The container may have been removed already.
		if err := RemoveDockerContainer(m.SandboxRoot, removeVolumes); err != nil && !isContainerNotFound(err) {
			return err
		}
		return nil
	}

	// Without a project directory the container name is unknown; just clean up disk.
	if m.ProjectDir != "" && m.ProjectDir != "(unknown)" {
		// Checked before the container goes. The container is removed outside the
		// directory's lock, because a launch waits for that lock only for
		// TeardownGracePeriod.
		if IsSessionActive(m.SandboxRoot) {
			return fmt.Errorf("%w: %s", ErrSandboxBusy, m.SandboxRoot)
		}
		containerName := DockerContainerName(m.ProjectDir)
		err := RemoveDockerContainer(containerName, removeVolumes)
		if errors.Is(err, ErrSandboxBusy) {
			return err
		}
		if err != nil && !isContainerNotFound(err) {
			// Log but don't fail — still clean up the disk directory.
			notice.Warn("failed to remove docker container %s: %v", containerName, err)
		}
	}
	return removeIdleSandboxRoot(m.SandboxRoot, beforeRemove)
}

// isContainerNotFound checks whether the error indicates a missing Docker container.
func isContainerNotFound(err error) bool {
	return err != nil && isNoSuchObject(err.Error())
}
