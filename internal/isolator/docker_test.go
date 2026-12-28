package isolator

import (
	"context"
	"devsandbox/internal/proxyenv"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"devsandbox/internal/config"
	"devsandbox/internal/sandbox/tools"
)

// dockerBuildSkip caches the skip reason so the (relatively expensive) build
// probe runs at most once per package test run.
var (
	dockerBuildProbeOnce sync.Once
	dockerBuildSkip      string
)

// testSandboxHome returns a sandbox home that exists. BuildDocker prepares the
// ~/.run mount point in it, and a launch has created the home by then.
func testSandboxHome(t *testing.T) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	return home
}

// skipIfNoDocker skips the test when `docker build` is unavailable: Docker not
// installed, the daemon not running, or write operations blocked (e.g. inside a
// devsandbox where the Docker proxy blocks container/build writes). Every caller
// goes on to run a real `docker build`, so the capability is probed with a
// trivial build - the exact operation under test. A lighter `docker create`
// probe took a different proxy code path whose error surfaced inconsistently,
// occasionally letting a build run and fail with a sandbox-block error instead
// of the assertion the test expected.
func skipIfNoDocker(t *testing.T) {
	t.Helper()
	dockerBuildProbeOnce.Do(func() { dockerBuildSkip = probeDockerBuild() })
	if dockerBuildSkip != "" {
		t.Skip(dockerBuildSkip)
	}
}

// probeDockerBuild returns a non-empty skip reason when a trivial `docker build`
// cannot complete, or "" when image builds work.
func probeDockerBuild() string {
	if _, err := exec.LookPath("docker"); err != nil {
		return "Docker not installed"
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		return "Docker daemon not running"
	}
	probeDir, err := os.MkdirTemp("", "devsandbox-docker-probe-")
	if err != nil {
		return fmt.Sprintf("cannot create Docker probe dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(probeDir) }()
	if err := os.WriteFile(filepath.Join(probeDir, "Dockerfile"), []byte("FROM alpine:latest\n"), 0o644); err != nil {
		return fmt.Sprintf("cannot write Docker probe Dockerfile: %v", err)
	}
	const probeTag = "devsandbox-docker-test-probe:latest"
	if out, err := exec.Command("docker", "build", "-t", probeTag, probeDir).CombinedOutput(); err != nil {
		return fmt.Sprintf("Docker write operations blocked or build unavailable (running inside sandbox?): %v: %s",
			err, strings.TrimSpace(string(out)))
	}
	_ = exec.Command("docker", "rmi", "-f", probeTag).Run()
	return ""
}

func TestDockerIsolator_Name(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	if iso.Name() != BackendDocker {
		t.Errorf("Name() = %s, want %s", iso.Name(), BackendDocker)
	}
}

func TestDockerIsolator_DefaultConfig(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	if iso.config.Dockerfile != "" {
		t.Errorf("Default Dockerfile = %s, want empty", iso.config.Dockerfile)
	}
	if iso.config.ConfigDir != "" {
		t.Errorf("Default ConfigDir = %s, want empty", iso.config.ConfigDir)
	}
}

func TestDockerIsolator_CustomConfig(t *testing.T) {
	cfg := DockerConfig{
		Dockerfile:  "/custom/Dockerfile",
		ConfigDir:   "/custom/config",
		MemoryLimit: "2g",
		CPULimit:    "1.5",
	}
	iso := NewDockerIsolator(cfg)

	if iso.config.Dockerfile != "/custom/Dockerfile" {
		t.Errorf("Dockerfile = %s, want /custom/Dockerfile", iso.config.Dockerfile)
	}
	if iso.config.ConfigDir != "/custom/config" {
		t.Errorf("ConfigDir = %s, want /custom/config", iso.config.ConfigDir)
	}
	if iso.config.MemoryLimit != "2g" {
		t.Errorf("MemoryLimit = %s, want 2g", iso.config.MemoryLimit)
	}
	if iso.config.CPULimit != "1.5" {
		t.Errorf("CPULimit = %s, want 1.5", iso.config.CPULimit)
	}
}

func TestDockerIsolator_Available(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	err := iso.Available()

	// Check if docker is actually installed
	_, lookErr := exec.LookPath("docker")
	if lookErr != nil {
		if err == nil {
			t.Error("Available() should return error when docker not installed")
		}
		return
	}
	// Note: Even if docker CLI exists, daemon might not be running
	// So we can't assert success here - just check the error message is helpful
	if err != nil && !strings.Contains(err.Error(), "Docker") {
		t.Errorf("Error message should mention Docker: %v", err)
	}
}

// setupTestDockerfile creates a Dockerfile with a locally-available base image
// for integration tests that call BuildDocker() (which triggers docker build).
func setupTestDockerfile(t *testing.T) string {
	t.Helper()
	configDir := t.TempDir()
	dockerfilePath := filepath.Join(configDir, "Dockerfile")
	if err := os.WriteFile(dockerfilePath, []byte("FROM alpine:latest\n"), 0o644); err != nil {
		t.Fatalf("failed to create test Dockerfile: %v", err)
	}
	return configDir
}

func TestDockerIsolator_Build_BasicArgs(t *testing.T) {
	skipIfNoDocker(t)

	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{ConfigDir: configDir, KeepContainer: false})

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: testSandboxHome(t),
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
		Environment: map[string]string{"FOO": "bar"},
	}

	result, err := iso.BuildDocker(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	// Verify action is DockerActionRun for KeepContainer=false
	if result.Action != DockerActionRun {
		t.Errorf("Expected DockerActionRun, got %v", result.Action)
	}

	// Verify key arguments are present
	argsStr := strings.Join(result.Args, " ")

	if !strings.Contains(argsStr, "devsandbox:local") {
		t.Error("Build args missing image tag")
	}
	// Working directory should match project directory (PWD consistency)
	if !strings.Contains(argsStr, "-w /tmp/test-project") {
		t.Error("Build args missing working directory matching project dir")
	}
	if !strings.Contains(argsStr, "FOO=bar") {
		t.Error("Build args missing environment variable")
	}
	if !strings.Contains(argsStr, "HOST_UID=") {
		t.Error("Build args missing HOST_UID")
	}
	if !strings.Contains(argsStr, "HOST_GID=") {
		t.Error("Build args missing HOST_GID")
	}
	// Should have --rm for non-persistent containers
	if !strings.Contains(argsStr, "--rm") {
		t.Error("Build args missing --rm for non-persistent container")
	}
}

func TestDockerIsolator_Build_WithProxy(t *testing.T) {
	skipIfNoDocker(t)

	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{ConfigDir: configDir, KeepContainer: false})
	// Simulate PrepareNetwork having set the gateway IP
	iso.gatewayIP = "172.18.0.1"

	cfg := &Config{
		ProjectDir:   "/tmp/test-project",
		SandboxHome:  testSandboxHome(t),
		HomeDir:      "/home/testuser",
		Shell:        "/bin/bash",
		ProxyEnabled: true,
		ProxyPort:    8080,
	}

	result, err := iso.BuildDocker(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	argsStr := strings.Join(result.Args, " ")

	if !strings.Contains(argsStr, "PROXY_MODE=true") {
		t.Error("Build args missing PROXY_MODE")
	}
	if !strings.Contains(argsStr, "PROXY_HOST=") {
		t.Error("Build args missing PROXY_HOST")
	}
	if !strings.Contains(argsStr, "PROXY_PORT=8080") {
		t.Error("Build args missing PROXY_PORT")
	}

	// Verify --add-host uses the per-session gateway IP, not host-gateway
	if runtime.GOOS == "linux" {
		if !strings.Contains(argsStr, "host.docker.internal:172.18.0.1") {
			t.Errorf("Expected --add-host to use gateway IP 172.18.0.1, got args: %s", argsStr)
		}
		if strings.Contains(argsStr, "host-gateway") {
			t.Error("Should not use host-gateway when gatewayIP is set")
		}
	}
}

func TestDockerIsolator_Build_WithResourceLimits(t *testing.T) {
	skipIfNoDocker(t)

	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{
		ConfigDir:     configDir,
		MemoryLimit:   "4g",
		CPULimit:      "2",
		KeepContainer: false,
	})

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: testSandboxHome(t),
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}

	result, err := iso.BuildDocker(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	argsStr := strings.Join(result.Args, " ")

	if !strings.Contains(argsStr, "--memory 4g") {
		t.Error("Build args missing memory limit")
	}
	if !strings.Contains(argsStr, "--cpus 2") {
		t.Error("Build args missing CPU limit")
	}
}

func TestDockerIsolator_Build_EnvFilesAlwaysHidden(t *testing.T) {
	skipIfNoDocker(t)

	// Create a temp project dir with .env files
	projectDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projectDir, ".env"), []byte("SECRET=val"), 0o600); err != nil {
		t.Fatalf("failed to create .env file: %v", err)
	}

	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{ConfigDir: configDir, KeepContainer: false})

	cfg := &Config{
		ProjectDir:   projectDir,
		SandboxHome:  testSandboxHome(t),
		HomeDir:      "/home/testuser",
		Shell:        "/bin/bash",
		HideEnvFiles: true,
	}

	result, err := iso.BuildDocker(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	argsStr := strings.Join(result.Args, " ")

	// Should have /dev/null volume mount for .env file
	if !strings.Contains(argsStr, "/dev/null:") {
		t.Error("Build args missing /dev/null volume mount for .env hiding")
	}

	// Should NOT have SYS_ADMIN
	if strings.Contains(argsStr, "SYS_ADMIN") {
		t.Error("SYS_ADMIN capability should not be present")
	}
}

func TestDockerIsolator_Build_WithCommand(t *testing.T) {
	skipIfNoDocker(t)

	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{ConfigDir: configDir, KeepContainer: false})

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: testSandboxHome(t),
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
		Command:     []string{"echo", "hello"},
	}

	result, err := iso.BuildDocker(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	// Command should be at the end after the image tag
	argsStr := strings.Join(result.Args, " ")
	if !strings.Contains(argsStr, "devsandbox:local echo hello") {
		t.Error("Build args missing or misplaced command")
	}
}

func TestDockerIsolator_Build_BindingNotExists(t *testing.T) {
	skipIfNoDocker(t)

	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{ConfigDir: configDir, KeepContainer: false})

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: testSandboxHome(t),
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
		Bindings: []Binding{
			{
				Source:   "/nonexistent/path",
				Dest:     "/container/path",
				Optional: false,
			},
		},
	}

	_, err := iso.BuildDocker(context.Background(), cfg)
	if err == nil {
		t.Error("Build should fail with non-existent required binding")
	}
	if !strings.Contains(err.Error(), "binding source does not exist") {
		t.Errorf("Error should mention binding source: %v", err)
	}
}

func TestDockerIsolator_Build_OptionalBindingNotExists(t *testing.T) {
	skipIfNoDocker(t)

	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{ConfigDir: configDir, KeepContainer: false})

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: testSandboxHome(t),
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
		Bindings: []Binding{
			{
				Source:   "/nonexistent/path",
				Dest:     "/container/path",
				Optional: true,
			},
		},
	}

	_, err := iso.BuildDocker(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Build should not fail with non-existent optional binding: %v", err)
	}
}

func TestDockerIsolator_Cleanup(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	err := iso.Cleanup()
	if err != nil {
		t.Errorf("Cleanup() error: %v", err)
	}
}

func TestDockerIsolator_ImplementsInterface(t *testing.T) {
	var _ Isolator = (*DockerIsolator)(nil)
}

func TestDockerIsolator_proxyHost(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	host := iso.proxyHost()

	// Should always return host.docker.internal (works on all platforms with --add-host)
	expected := "host.docker.internal"
	if host != expected {
		t.Errorf("proxyHost() = %s, want %s", host, expected)
	}
}

func TestDockerIsolator_sandboxVolumeName(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})

	// Same input should produce same output
	name1 := iso.sandboxVolumeName("/tmp/test")
	name2 := iso.sandboxVolumeName("/tmp/test")
	if name1 != name2 {
		t.Error("sandboxVolumeName should be deterministic")
	}

	// Different inputs should produce different outputs
	name3 := iso.sandboxVolumeName("/tmp/other")
	if name1 == name3 {
		t.Error("sandboxVolumeName should produce different names for different paths")
	}

	// Should have devsandbox prefix
	if !strings.HasPrefix(name1, "devsandbox-") {
		t.Errorf("Volume name should have devsandbox prefix: %s", name1)
	}
}

func TestDockerIsolator_remapToContainerHome(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	homeDir := "/home/testuser"
	projectDir := "/home/testuser/projects/myapp"

	tests := []struct {
		hostPath string
		expected string
	}{
		// Paths under home should be remapped
		{"/home/testuser/.config/fish", "/home/sandboxuser/.config/fish"},
		{"/home/testuser/.local/share/nvim", "/home/sandboxuser/.local/share/nvim"},
		{"/home/testuser/.bashrc", "/home/sandboxuser/.bashrc"},
		// Paths outside home should stay the same
		{"/etc/hosts", "/etc/hosts"},
		{"/tmp/project", "/tmp/project"},
		{"/usr/local/bin", "/usr/local/bin"},
		// Paths under project directory should stay the same (project mounted at host path)
		{"/home/testuser/projects/myapp/.git", "/home/testuser/projects/myapp/.git"},
		{"/home/testuser/projects/myapp/.git/config", "/home/testuser/projects/myapp/.git/config"},
		{"/home/testuser/projects/myapp/src/main.go", "/home/testuser/projects/myapp/src/main.go"},
	}

	for _, tt := range tests {
		result := iso.remapToContainerHome(tt.hostPath, homeDir, projectDir)
		if result != tt.expected {
			t.Errorf("remapToContainerHome(%q) = %q, want %q", tt.hostPath, result, tt.expected)
		}
	}
}

func TestRemapToContainerHome_SimilarPrefix(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	// /home/test should NOT match /home/testing
	result := iso.remapToContainerHome("/home/testing/.config", "/home/test", "/project")
	if result != "/home/testing/.config" {
		t.Errorf("should not remap /home/testing when homeDir is /home/test, got %s", result)
	}
}

func TestRemapToContainerHome_ExactMatch(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	result := iso.remapToContainerHome("/home/test", "/home/test", "/project")
	if result != containerHome {
		t.Errorf("exact home match should remap to %s, got %s", containerHome, result)
	}
}

func TestRemapToContainerHome_SubPath(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	result := iso.remapToContainerHome("/home/test/.config/nvim", "/home/test", "/project")
	expected := containerHome + "/.config/nvim"
	if result != expected {
		t.Errorf("expected %s, got %s", expected, result)
	}
}

func TestDockerIsolator_containerName(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})

	// Same input should produce same output
	name1 := iso.containerName("/home/user/project")
	name2 := iso.containerName("/home/user/project")
	if name1 != name2 {
		t.Error("containerName should be deterministic")
	}

	// Different inputs should produce different outputs
	name3 := iso.containerName("/home/user/other")
	if name1 == name3 {
		t.Error("containerName should produce different names for different paths")
	}

	// Should have devsandbox prefix
	if !strings.HasPrefix(name1, "devsandbox-") {
		t.Errorf("Container name should have devsandbox prefix: %s", name1)
	}

	// Should include project name
	if !strings.Contains(name1, "project") {
		t.Errorf("Container name should include project name: %s", name1)
	}
}

func TestDockerIsolator_getContainerState(t *testing.T) {
	skipIfNoDocker(t)
	iso := NewDockerIsolator(DockerConfig{})

	// Non-existent container should return not exists
	exists, running, err := iso.getContainerState(context.Background(), "nonexistent-container-xyz-123456")
	if err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Error("Non-existent container should not exist")
	}
	if running {
		t.Error("Non-existent container should not be running")
	}
}

func TestDockerIsolator_BuildDocker_KeepContainer_Create(t *testing.T) {
	skipIfNoDocker(t)

	// Test that with KeepContainer=true and no existing container,
	// the result is DockerActionCreate
	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{
		ConfigDir:     configDir,
		KeepContainer: true,
	})

	cfg := &Config{
		ProjectDir:  "/tmp/test-project-unique-12345",
		SandboxHome: testSandboxHome(t),
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}

	result, err := iso.BuildDocker(context.Background(), cfg)
	if err != nil {
		t.Fatalf("BuildDocker failed: %v", err)
	}

	// Should return DockerActionCreate since container doesn't exist
	if result.Action != DockerActionCreate {
		t.Errorf("Expected DockerActionCreate, got %v", result.Action)
	}

	// Container name should be set
	if result.ContainerName == "" {
		t.Error("ContainerName should be set for create action")
	}

	// Args should start with "create"
	if len(result.Args) == 0 || result.Args[0] != "create" {
		t.Error("Args should start with 'create'")
	}

	argsStr := strings.Join(result.Args, " ")

	// Should have --name with container name
	if !strings.Contains(argsStr, "--name") {
		t.Error("Args should have --name for persistent container")
	}

	// Should have labels
	if !strings.Contains(argsStr, "--label") {
		t.Error("Args should have labels for persistent container")
	}

	// Should NOT have --rm
	if strings.Contains(argsStr, "--rm") {
		t.Error("Args should NOT have --rm for persistent container")
	}
}

func TestDockerIsolator_BuildDocker_KeepContainer_Labels(t *testing.T) {
	skipIfNoDocker(t)

	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{
		ConfigDir:     configDir,
		KeepContainer: true,
	})

	cfg := &Config{
		ProjectDir:  "/tmp/test-label-project",
		SandboxHome: testSandboxHome(t),
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}

	result, err := iso.BuildDocker(context.Background(), cfg)
	if err != nil {
		t.Fatalf("BuildDocker failed: %v", err)
	}

	argsStr := strings.Join(result.Args, " ")

	// Check all required labels are present
	if !strings.Contains(argsStr, LabelDevsandbox+"=true") {
		t.Error("Args missing devsandbox label")
	}
	if !strings.Contains(argsStr, LabelProjectDir+"=") {
		t.Error("Args missing project_dir label")
	}
	if !strings.Contains(argsStr, LabelProjectName+"=") {
		t.Error("Args missing project_name label")
	}
	if !strings.Contains(argsStr, LabelCreatedAt+"=") {
		t.Error("Args missing created_at label")
	}
}

func TestDockerIsolator_ConfigHash_Deterministic(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	cfg := &Config{
		ProxyEnabled: true,
		ProxyPort:    8080,
		ProxyCAPath:  "/tmp/ca.crt",
	}
	iso.imageTag = "devsandbox:local"
	iso.networkName = "devsandbox-net-abc"
	iso.gatewayIP = "172.18.0.1"

	hash1 := iso.configHash(cfg)
	hash2 := iso.configHash(cfg)
	if hash1 != hash2 {
		t.Error("configHash should be deterministic for same input")
	}
	if hash1 == "" {
		t.Error("configHash should not be empty")
	}
}

func TestDockerIsolator_ConfigHash_ChangesOnProxyToggle(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "devsandbox:local"

	cfgNoProxy := &Config{ProxyEnabled: false}
	cfgProxy := &Config{ProxyEnabled: true, ProxyPort: 8080}

	hashNoProxy := iso.configHash(cfgNoProxy)
	hashProxy := iso.configHash(cfgProxy)
	if hashNoProxy == hashProxy {
		t.Error("configHash should differ when proxy is toggled")
	}
}

func TestDockerIsolator_ConfigHash_ChangesOnPortChange(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "devsandbox:local"

	cfg1 := &Config{ProxyEnabled: true, ProxyPort: 8080}
	cfg2 := &Config{ProxyEnabled: true, ProxyPort: 9090}

	if iso.configHash(cfg1) == iso.configHash(cfg2) {
		t.Error("configHash should differ when proxy port changes")
	}
}

func TestDockerIsolator_ConfigHash_ChangesOnBindings(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "devsandbox:local"

	cfg1 := &Config{}
	cfg2 := &Config{
		Bindings: []Binding{
			{Source: "/host/path", Dest: "/container/path", ReadOnly: true},
		},
	}

	if iso.configHash(cfg1) == iso.configHash(cfg2) {
		t.Error("configHash should differ when bindings change")
	}
}

func TestDockerIsolator_ConfigHash_ChangesOnEnvironment(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "devsandbox:local"

	cfg1 := &Config{}
	cfg2 := &Config{
		Environment: map[string]string{"FOO": "bar"},
	}

	if iso.configHash(cfg1) == iso.configHash(cfg2) {
		t.Error("configHash should differ when environment changes")
	}
}

func TestDockerIsolator_ConfigHash_ChangesOnToolsConfig(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "devsandbox:local"

	cfg1 := &Config{}
	cfg2 := &Config{
		ToolsConfig: map[string]any{"git": map[string]any{"enabled": false}},
	}

	if iso.configHash(cfg1) == iso.configHash(cfg2) {
		t.Error("configHash should differ when tools config changes")
	}
}

func TestDockerIsolator_ConfigHash_ChangesOnOverlay(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "devsandbox:local"

	cfg1 := &Config{DefaultMountMode: "readonly"}
	cfg2 := &Config{DefaultMountMode: "split"}

	if iso.configHash(cfg1) == iso.configHash(cfg2) {
		t.Error("configHash should differ when mount mode changes")
	}
}

func TestDockerIsolator_ConfigHash_ChangesOnEnvFiles(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "devsandbox:local"

	// Create a temp project dir with no .env files
	tmpDir1 := t.TempDir()
	// Create a temp project dir with a .env file
	tmpDir2 := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmpDir2, ".env"), []byte("SECRET=x"), 0o644)

	cfg1 := &Config{ProjectDir: tmpDir1}
	cfg2 := &Config{ProjectDir: tmpDir2}

	if iso.configHash(cfg1) == iso.configHash(cfg2) {
		t.Error("configHash should differ when .env files are present")
	}
}

func TestDockerIsolator_ConfigHash_ChangesOnResourceLimits(t *testing.T) {
	iso1 := NewDockerIsolator(DockerConfig{MemoryLimit: "4g"})
	iso2 := NewDockerIsolator(DockerConfig{MemoryLimit: "8g"})
	iso1.imageTag = "devsandbox:local"
	iso2.imageTag = "devsandbox:local"

	cfg := &Config{}
	if iso1.configHash(cfg) == iso2.configHash(cfg) {
		t.Error("configHash should differ when memory limit changes")
	}
}

// TestDockerIsolator_ConfigHash_ChangesOnPIDsLimit guards against a kept
// container being reused with a stale --pids-limit after the config changed.
func TestDockerIsolator_ConfigHash_ChangesOnPIDsLimit(t *testing.T) {
	iso1 := NewDockerIsolator(DockerConfig{PIDsLimit: 512})
	iso2 := NewDockerIsolator(DockerConfig{PIDsLimit: 2048})
	unset := NewDockerIsolator(DockerConfig{})
	for _, iso := range []*DockerIsolator{iso1, iso2, unset} {
		iso.imageTag = "devsandbox:local"
	}

	cfg := &Config{}
	if iso1.configHash(cfg) == iso2.configHash(cfg) {
		t.Error("configHash should differ when pids limit changes")
	}
	if iso1.configHash(cfg) == unset.configHash(cfg) {
		t.Error("configHash should differ between a set and an unset pids limit")
	}
}

// TestDockerIsolator_ConfigHash_ChangesOnGeneratedToolFile guards the content
// of the configs devsandbox generates under the sandbox home. The git tool
// rewrites .gitconfig.safe atomically on every launch, so a host identity
// change swaps the inode behind a mount path that does not move - and a kept
// container binds the file at creation, pinning the old inode. Without the
// content in the hash the container is reused and the sandbox keeps the
// previous identity.
func TestDockerIsolator_ConfigHash_ChangesOnGeneratedToolFile(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}

	homeDir := t.TempDir()
	sandboxHome := t.TempDir()
	projectDir := t.TempDir()

	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "devsandbox:local"

	cfg := &Config{HomeDir: homeDir, SandboxHome: sandboxHome, ProjectDir: projectDir}

	writeHostIdentity := func(name string) {
		t.Helper()
		content := fmt.Sprintf("[user]\n\tname = %s\n\temail = %s@example.com\n", name, name)
		if err := os.WriteFile(filepath.Join(homeDir, ".gitconfig"), []byte(content), 0o644); err != nil {
			t.Fatalf("write host gitconfig: %v", err)
		}
	}

	writeHostIdentity("First")
	first := iso.configHash(cfg)

	safe := filepath.Join(tools.GeneratedDir(sandboxHome), ".gitconfig.safe")
	before, err := os.ReadFile(safe)
	if err != nil {
		t.Fatalf("git setup did not generate %s: %v", safe, err)
	}

	writeHostIdentity("Second")
	second := iso.configHash(cfg)

	after, err := os.ReadFile(safe)
	if err != nil {
		t.Fatalf("read regenerated safe gitconfig: %v", err)
	}
	if string(before) == string(after) {
		t.Fatalf("safe gitconfig did not track the host identity change: %q", after)
	}
	if first == second {
		t.Error("configHash should differ when a generated tool config changes behind an unchanged mount path")
	}
}

// TestDockerIsolator_ConfigHash_IgnoresHostFileContent keeps the content
// hashing scoped to what devsandbox generates: a host file bound directly is
// the user's own and an edit to it must not recreate a kept container.
func TestDockerIsolator_ConfigHash_IgnoresHostFileContent(t *testing.T) {
	homeDir := t.TempDir()
	sandboxHome := t.TempDir()

	hostFile := filepath.Join(homeDir, "hostfile")
	if err := os.WriteFile(hostFile, []byte("before"), 0o644); err != nil {
		t.Fatalf("write host file: %v", err)
	}
	mount := hostFile + ":/home/sandboxuser/hostfile:ro"

	if _, ok := generatedMountDigest(mount, tools.GeneratedDir(sandboxHome)); ok {
		t.Error("a mount source outside the generated directory must not be content-hashed")
	}

	generated := filepath.Join(sandboxHome, "generated")
	if err := os.WriteFile(generated, []byte("before"), 0o644); err != nil {
		t.Fatalf("write generated file: %v", err)
	}
	genMount := generated + ":/home/sandboxuser/generated:ro"

	firstDigest, ok := generatedMountDigest(genMount, sandboxHome)
	if !ok {
		t.Fatal("a regular file under the sandbox home must be content-hashed")
	}
	if err := os.WriteFile(generated, []byte("after"), 0o644); err != nil {
		t.Fatalf("rewrite generated file: %v", err)
	}
	secondDigest, ok := generatedMountDigest(genMount, sandboxHome)
	if !ok {
		t.Fatal("a regular file under the sandbox home must be content-hashed")
	}
	if firstDigest == secondDigest {
		t.Error("digest should track the file content")
	}

	if _, ok := generatedMountDigest(sandboxHome+":/home/sandboxuser:ro", sandboxHome); ok {
		t.Error("a directory mount must not be content-hashed")
	}
}

// TestDockerIsolator_PIDsLimit covers the --pids-limit emission on the docker
// engine: present for both run and create, absent when unset, emitted once.
func TestDockerIsolator_PIDsLimit(t *testing.T) {
	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: "/tmp/test-sandbox",
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}

	iso := NewDockerIsolator(DockerConfig{PIDsLimit: 2048})
	iso.imageTag = "devsandbox:local"

	runArgs, err := iso.buildRunArgs(cfg)
	if err != nil {
		t.Fatalf("buildRunArgs failed: %v", err)
	}
	assertFlagValue(t, runArgs, "--pids-limit", "2048")
	if got := countFlag(runArgs, "--pids-limit"); got != 1 {
		t.Errorf("expected exactly one --pids-limit in run args, got %d: %v", got, runArgs)
	}

	createArgs, err := iso.buildCreateArgs(cfg, "devsandbox-test")
	if err != nil {
		t.Fatalf("buildCreateArgs failed: %v", err)
	}
	assertFlagValue(t, createArgs, "--pids-limit", "2048")
	if got := countFlag(createArgs, "--pids-limit"); got != 1 {
		t.Errorf("expected exactly one --pids-limit in create args, got %d: %v", got, createArgs)
	}

	unset := NewDockerIsolator(DockerConfig{})
	unset.imageTag = "devsandbox:local"
	unsetArgs, err := unset.buildRunArgs(cfg)
	if err != nil {
		t.Fatalf("buildRunArgs failed: %v", err)
	}
	if slices.Contains(unsetArgs, "--pids-limit") {
		t.Errorf("docker backend must not get a default --pids-limit, got: %v", unsetArgs)
	}
}

func TestDockerIsolator_BuildDocker_KeepContainer_ConfigHashLabel(t *testing.T) {
	skipIfNoDocker(t)

	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{
		ConfigDir:     configDir,
		KeepContainer: true,
	})

	cfg := &Config{
		ProjectDir:   "/tmp/test-hash-project",
		SandboxHome:  testSandboxHome(t),
		HomeDir:      "/home/testuser",
		Shell:        "/bin/bash",
		ProxyEnabled: true,
		ProxyPort:    8080,
	}

	result, err := iso.BuildDocker(context.Background(), cfg)
	if err != nil {
		t.Fatalf("BuildDocker failed: %v", err)
	}

	argsStr := strings.Join(result.Args, " ")
	if !strings.Contains(argsStr, LabelConfigHash+"=") {
		t.Error("Args missing config_hash label on created container")
	}
}

func TestDockerIsolator_Build_CacheVolume(t *testing.T) {
	skipIfNoDocker(t)

	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{ConfigDir: configDir, KeepContainer: false})

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: testSandboxHome(t),
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}

	result, err := iso.BuildDocker(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	argsStr := strings.Join(result.Args, " ")

	// Should have per-project cache volume mount
	expectedVolume := CacheVolumeName(cfg.ProjectDir) + ":" + CacheMountPath
	if !strings.Contains(argsStr, "-v "+expectedVolume) {
		t.Errorf("Build args missing per-project cache volume mount, want %q in args", expectedVolume)
	}

	// mise: the isolator redirects only the cache to the per-project volume; the
	// data dir (the persistent sandbox home, where the shim seeds baked node) is a
	// static path owned by the image ENV, so the isolator must NOT restate it as a
	// duplicate -e override.
	if strings.Contains(argsStr, "MISE_DATA_DIR=") {
		t.Error("Build args should not restate MISE_DATA_DIR (it is owned by the image ENV, single source of truth)")
	}
	if !strings.Contains(argsStr, "MISE_CACHE_DIR=/cache/mise/cache") {
		t.Error("Build args missing MISE_CACHE_DIR")
	}
	// XDG_* are likewise image-ENV-owned and must not be duplicated as -e overrides.
	if strings.Contains(argsStr, "XDG_CONFIG_HOME=") {
		t.Error("Build args should not restate XDG_* (owned by the image ENV, single source of truth)")
	}

	// Should have go cache env vars
	if !strings.Contains(argsStr, "GOMODCACHE=/cache/go/mod") {
		t.Error("Build args missing GOMODCACHE")
	}
	if !strings.Contains(argsStr, "GOCACHE=/cache/go/build") {
		t.Error("Build args missing GOCACHE")
	}
}

func TestDockerIsolator_IsolationType(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	if iso.IsolationType() != "docker" {
		t.Errorf("IsolationType() = %s, want docker", iso.IsolationType())
	}
}

func TestResolveDockerfile_Default(t *testing.T) {
	tmpDir := t.TempDir()
	d := &DockerIsolator{config: DockerConfig{}}

	path, err := d.resolveDockerfile("", tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := filepath.Join(tmpDir, "Dockerfile")
	if path != expected {
		t.Errorf("expected %q, got %q", expected, path)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read created Dockerfile: %v", err)
	}
	if !strings.Contains(string(content), "FROM ghcr.io/zekker6/devsandbox:latest") {
		t.Errorf("expected default FROM line, got %q", string(content))
	}
}

func TestResolveDockerfile_ConfigOverride(t *testing.T) {
	tmpDir := t.TempDir()
	customDockerfile := filepath.Join(tmpDir, "custom", "Dockerfile")
	if err := os.MkdirAll(filepath.Dir(customDockerfile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customDockerfile, []byte("FROM ubuntu:22.04\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := &DockerIsolator{config: DockerConfig{Dockerfile: customDockerfile}}

	path, err := d.resolveDockerfile("", tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if path != customDockerfile {
		t.Errorf("expected %q, got %q", customDockerfile, path)
	}
}

func TestResolveDockerfile_RelativePath(t *testing.T) {
	tmpDir := t.TempDir()
	dockerfilePath := filepath.Join(tmpDir, "docker", "Dockerfile")
	if err := os.MkdirAll(filepath.Dir(dockerfilePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dockerfilePath, []byte("FROM ubuntu:22.04\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := &DockerIsolator{config: DockerConfig{Dockerfile: "docker/Dockerfile"}}

	path, err := d.resolveDockerfile(tmpDir, t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if path != dockerfilePath {
		t.Errorf("expected %q, got %q", dockerfilePath, path)
	}
}

func TestResolveDockerfile_NotFound(t *testing.T) {
	d := &DockerIsolator{config: DockerConfig{Dockerfile: "/nonexistent/Dockerfile"}}

	_, err := d.resolveDockerfile("", t.TempDir())
	if err == nil {
		t.Error("expected error for non-existent Dockerfile")
	}
}

func TestDetermineImageTag_Global(t *testing.T) {
	tmpDir := t.TempDir()
	configDir := filepath.Join(tmpDir, "config")
	dockerfilePath := filepath.Join(configDir, "Dockerfile")

	d := &DockerIsolator{config: DockerConfig{}}
	tag := d.determineImageTag(dockerfilePath, configDir, "/some/project")

	if tag != "devsandbox:local" {
		t.Errorf("expected 'devsandbox:local', got %q", tag)
	}
}

func TestDetermineImageTag_PerProject(t *testing.T) {
	d := &DockerIsolator{config: DockerConfig{}}
	tag := d.determineImageTag("/project/.docker/Dockerfile", "/global/config", "/home/user/myproject")

	if !strings.HasPrefix(tag, "devsandbox:myproject-") {
		t.Errorf("expected tag starting with 'devsandbox:myproject-', got %q", tag)
	}
}

func TestBuildCommonArgs_CapDrop(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: "/tmp/test-sandbox",
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}

	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs failed: %v", err)
	}

	argsStr := strings.Join(args, " ")

	if !strings.Contains(argsStr, "--cap-drop ALL") {
		t.Error("Expected --cap-drop ALL in args")
	}
	if !strings.Contains(argsStr, "--cap-add CHOWN") {
		t.Error("Expected --cap-add CHOWN in args")
	}
	if !strings.Contains(argsStr, "--cap-add SETUID") {
		t.Error("Expected --cap-add SETUID in args")
	}
	if !strings.Contains(argsStr, "--cap-add SETGID") {
		t.Error("Expected --cap-add SETGID in args")
	}
	// DAC_OVERRIDE is required for the shim's root-phase setup: under rootful
	// Docker the bind-mounted /home/sandboxuser and the :ro overlay manifest are
	// owned by the non-root host UID, so without it container-root cannot populate
	// the home or read the manifest and startup hangs on the readiness timeout.
	if !strings.Contains(argsStr, "--cap-add DAC_OVERRIDE") {
		t.Error("Expected --cap-add DAC_OVERRIDE in args")
	}
	if !strings.Contains(argsStr, "--security-opt no-new-privileges:true") {
		t.Error("Expected --security-opt no-new-privileges:true in args")
	}
}

func TestBuildCommonArgs_NoSysAdmin(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: "/tmp/test-sandbox",
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}

	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs failed: %v", err)
	}
	argsStr := strings.Join(args, " ")
	if strings.Contains(argsStr, "SYS_ADMIN") {
		t.Error("SYS_ADMIN should never be present")
	}
}

func TestBuildCommonArgs_Network(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"
	iso.networkName = "devsandbox-net-abcd1234"

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: "/tmp/test-sandbox",
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}

	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs failed: %v", err)
	}

	argsStr := strings.Join(args, " ")
	if !strings.Contains(argsStr, "--network devsandbox-net-abcd1234") {
		t.Error("Expected --network flag with custom network name")
	}
}

func TestBuildCommonArgs_DefaultNetwork_WhenNoProxy(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"
	// networkName is empty by default

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: "/tmp/test-sandbox",
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}

	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs failed: %v", err)
	}

	argsStr := strings.Join(args, " ")
	// Without proxy, use default Docker bridge networking (like bwrap without proxy).
	// --network=none would break all networking on macOS where Docker is the only backend.
	if strings.Contains(argsStr, "--network") {
		t.Error("Should not set any --network flag when proxy is disabled (use default bridge)")
	}
}

func TestBuildCommonArgs_EnvFilesAlwaysHidden(t *testing.T) {
	projectDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projectDir, ".env"), []byte("SECRET=val"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".env.local"), []byte("OTHER=val"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "notenv.txt"), []byte("safe"), 0o644); err != nil {
		t.Fatal(err)
	}

	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"

	cfg := &Config{
		ProjectDir:   projectDir,
		SandboxHome:  "/tmp/test-sandbox",
		HomeDir:      "/home/testuser",
		Shell:        "/bin/bash",
		HideEnvFiles: true,
	}
	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs failed: %v", err)
	}
	argsStr := strings.Join(args, " ")

	if strings.Contains(argsStr, "SYS_ADMIN") {
		t.Error("SYS_ADMIN capability should not be present")
	}

	if !strings.Contains(argsStr, "/dev/null") {
		t.Error("expected /dev/null volume mounts for .env files")
	}

	// Verify both .env files are mounted
	envCount := strings.Count(argsStr, "/dev/null:")
	if envCount < 2 {
		t.Errorf("expected at least 2 /dev/null mounts for .env files, got %d", envCount)
	}

	// Verify notenv.txt is NOT mounted with /dev/null
	if strings.Contains(argsStr, "notenv.txt") {
		t.Error("notenv.txt should not be hidden")
	}
}

func TestBuildCommonArgs_NestedEnvFilesHidden(t *testing.T) {
	projectDir := t.TempDir()
	subDir := filepath.Join(projectDir, "config")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".env"), []byte("ROOT=val"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, ".env.production"), []byte("PROD=val"), 0o600); err != nil {
		t.Fatal(err)
	}

	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"

	cfg := &Config{
		ProjectDir:   projectDir,
		SandboxHome:  "/tmp/test-sandbox",
		HomeDir:      "/home/testuser",
		Shell:        "/bin/bash",
		HideEnvFiles: true,
	}
	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs failed: %v", err)
	}
	argsStr := strings.Join(args, " ")

	// Both root and nested .env files should be mounted
	envCount := strings.Count(argsStr, "/dev/null:")
	if envCount < 2 {
		t.Errorf("expected at least 2 /dev/null mounts (root + nested), got %d", envCount)
	}
}

func TestBuildCommonArgs_EnvFilesHiddenWithoutEnvFiles(t *testing.T) {
	// When no .env files exist, no /dev/null mounts should be added
	projectDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projectDir, "safe.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"

	cfg := &Config{
		ProjectDir:  projectDir,
		SandboxHome: "/tmp/test-sandbox",
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}
	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs failed: %v", err)
	}
	argsStr := strings.Join(args, " ")

	if strings.Contains(argsStr, "/dev/null:") {
		t.Error("no /dev/null mounts expected when no .env files exist")
	}
}

func TestBuildCommonArgs_EnvFilesNotHiddenWhenDisabled(t *testing.T) {
	projectDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projectDir, ".env"), []byte("SECRET=val"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".env.local"), []byte("OTHER=val"), 0o600); err != nil {
		t.Fatal(err)
	}

	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"

	cfg := &Config{
		ProjectDir:   projectDir,
		SandboxHome:  "/tmp/test-sandbox",
		HomeDir:      "/home/testuser",
		Shell:        "/bin/bash",
		HideEnvFiles: false,
	}
	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs failed: %v", err)
	}
	argsStr := strings.Join(args, " ")

	if strings.Contains(argsStr, "/dev/null:") {
		t.Error("no /dev/null mounts expected when env hiding is disabled")
	}
}

// config_visibility used to apply on bwrap only, so a Docker or krun sandbox
// could edit the project's .devsandbox.toml under the default "hidden".
func TestBuildCommonArgs_ConfigVisibility(t *testing.T) {
	projectDir := t.TempDir()
	configPath := filepath.Join(projectDir, config.LocalConfigFile)
	if err := os.WriteFile(configPath, []byte("[sandbox]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		visibility string
		want       string
	}{
		{visibility: "", want: "/dev/null:" + configPath + ":ro"},
		{visibility: string(config.ConfigVisibilityHidden), want: "/dev/null:" + configPath + ":ro"},
		{visibility: string(config.ConfigVisibilityReadOnly), want: configPath + ":" + configPath + ":ro"},
		{visibility: string(config.ConfigVisibilityReadWrite), want: ""},
	}
	for _, tt := range tests {
		t.Run("visibility="+tt.visibility, func(t *testing.T) {
			iso := NewDockerIsolator(DockerConfig{})
			iso.imageTag = "test:latest"
			cfg := &Config{
				ProjectDir:       projectDir,
				SandboxHome:      "/tmp/test-sandbox",
				HomeDir:          "/home/testuser",
				Shell:            "/bin/bash",
				ConfigVisibility: tt.visibility,
			}
			args, err := iso.buildCommonArgs(cfg)
			if err != nil {
				t.Fatalf("buildCommonArgs failed: %v", err)
			}
			var got []string
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "-v" && strings.Contains(args[i+1], config.LocalConfigFile) {
					got = append(got, args[i+1])
				}
			}
			switch {
			case tt.want == "" && len(got) != 0:
				t.Errorf("config mounts = %q, want none", got)
			case tt.want != "" && (len(got) != 1 || got[0] != tt.want):
				t.Errorf("config mounts = %q, want [%q]", got, tt.want)
			}
		})
	}
}

func TestBuildCommonArgs_ConfigVisibilityWithoutConfigFile(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"
	cfg := &Config{
		ProjectDir:  t.TempDir(),
		SandboxHome: "/tmp/test-sandbox",
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}
	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs failed: %v", err)
	}
	if argsStr := strings.Join(args, " "); strings.Contains(argsStr, config.LocalConfigFile) {
		t.Errorf("args = %q, want no %s mount when the file is absent", argsStr, config.LocalConfigFile)
	}
}

// A kept container bakes its mounts in at creation, so a visibility change
// must recreate it.
func TestDockerIsolator_ConfigHash_ChangesOnConfigVisibility(t *testing.T) {
	projectDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projectDir, config.LocalConfigFile), []byte("[sandbox]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	iso := NewDockerIsolator(DockerConfig{})
	hidden := &Config{ProjectDir: projectDir, ConfigVisibility: string(config.ConfigVisibilityHidden)}
	readWrite := &Config{ProjectDir: projectDir, ConfigVisibility: string(config.ConfigVisibilityReadWrite)}
	if iso.configHash(hidden) == iso.configHash(readWrite) {
		t.Error("configHash should change when config_visibility changes")
	}
}

func TestGetToolBindings_DockerHostRemapped(t *testing.T) {
	skipIfNoDocker(t)
	// Check if Docker socket exists
	if _, err := os.Stat("/run/docker.sock"); err != nil {
		t.Skip("Docker socket not available")
	}

	iso := NewDockerIsolator(DockerConfig{})

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: "/tmp/test-sandbox",
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
		ToolsConfig: map[string]any{
			"docker": map[string]any{
				"enabled": true,
			},
		},
	}

	_, envVars, _ := iso.getToolBindings(cfg)

	// Find DOCKER_HOST in env vars
	var dockerHost string
	for _, env := range envVars {
		if after, ok := strings.CutPrefix(env, "DOCKER_HOST="); ok {
			dockerHost = after
			break
		}
	}

	if dockerHost == "" {
		t.Fatal("DOCKER_HOST environment variable not found in tool bindings")
	}

	// DOCKER_HOST should point under /home/sandboxuser, not host homeDir
	if strings.Contains(dockerHost, "/home/testuser") {
		t.Errorf("DOCKER_HOST should not contain host homeDir, got: %s", dockerHost)
	}
	if !strings.HasPrefix(dockerHost, "unix:///home/sandboxuser/") || !strings.HasSuffix(dockerHost, "/docker.sock") {
		t.Errorf("DOCKER_HOST should point to a docker.sock under /home/sandboxuser, got: %s", dockerHost)
	}
}

// A tmpoverlay directory must be realized as a copyoverlay on every engine, never
// as a "tmpoverlay" manifest entry. The shim implements that type by forking a
// child into CLONE_NEWUSER|CLONE_NEWNS, which Docker's default seccomp profile
// denies for a container without CAP_SYS_ADMIN (the sandbox drops it), so emitting
// one aborts container setup with "fork overlay child: operation not permitted".
func TestGetToolBindings_TmpOverlayDirsUseCopyOverlayOnEveryEngine(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home", "testuser")
	fishFunctions := filepath.Join(homeDir, ".config", "fish", "functions")
	if err := os.MkdirAll(fishFunctions, 0o755); err != nil {
		t.Fatal(err)
	}
	sandboxHome := filepath.Join(tmpDir, "sandbox")
	if err := os.MkdirAll(sandboxHome, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		iso  *DockerIsolator
	}{
		{name: "docker", iso: NewDockerIsolator(DockerConfig{})},
		{name: "krun", iso: NewKrunIsolator(DockerConfig{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{
				ProjectDir:       filepath.Join(tmpDir, "project"),
				SandboxHome:      sandboxHome,
				HomeDir:          homeDir,
				Shell:            "fish",
				DefaultMountMode: "split", // config category resolves to tmpoverlay
			}

			mounts, _, manifest := tc.iso.getToolBindings(cfg)

			dest := "/home/sandboxuser/.config/fish/functions"
			var entry *OverlayEntry
			for i := range manifest.Overlays {
				if manifest.Overlays[i].Type == "tmpoverlay" {
					t.Fatalf("tmpoverlay entry requires namespaces the container cannot create: %+v", manifest.Overlays[i])
				}
				if manifest.Overlays[i].Path == dest {
					entry = &manifest.Overlays[i]
				}
			}
			if entry == nil {
				t.Fatalf("expected a manifest entry for %s, got %+v", dest, manifest.Overlays)
			}
			if entry.Type != "copyoverlay" {
				t.Errorf("expected copyoverlay for %s, got %q", dest, entry.Type)
			}
			if entry.Source == "" {
				t.Fatalf("copyoverlay entry for %s needs a shadow source", dest)
			}
			if entry.Source == dest {
				t.Errorf("shadow source must differ from the target, both are %s", dest)
			}

			// The source is bound read-only at the shadow path, never at the target:
			// the shim writes the copy to the target and would fail on a :ro mount.
			wantMount := homeDir + "/.config/fish/functions:" + entry.Source + ":ro"
			if !slices.Contains(mounts, wantMount) {
				t.Errorf("expected mount %q, got %v", wantMount, mounts)
			}
			for _, m := range mounts {
				if strings.HasPrefix(m, homeDir+"/.config/fish/functions:"+dest) {
					t.Errorf("tmpoverlay dir must not be bound at its target: %s", m)
				}
			}
		})
	}
}

func TestGetToolBindings_OverlayBindingsProduceROAndManifest(t *testing.T) {
	// Create temp dirs to simulate tool source paths
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home", "testuser")
	fishConfig := filepath.Join(homeDir, ".config", "fish")
	for _, d := range []string{
		fishConfig,
		filepath.Join(fishConfig, "functions"),
		filepath.Join(fishConfig, "completions"),
		filepath.Join(fishConfig, "conf.d"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Create config.fish file (file, not dir — should NOT appear in manifest)
	if err := os.WriteFile(filepath.Join(fishConfig, "config.fish"), []byte("# fish"), 0o644); err != nil {
		t.Fatal(err)
	}

	sandboxHome := filepath.Join(tmpDir, "sandbox")
	if err := os.MkdirAll(sandboxHome, 0o755); err != nil {
		t.Fatal(err)
	}

	iso := NewDockerIsolator(DockerConfig{})

	cfg := &Config{
		ProjectDir:       filepath.Join(tmpDir, "project"),
		SandboxHome:      sandboxHome,
		HomeDir:          homeDir,
		Shell:            "fish",
		DefaultMountMode: "split", // default — config gets tmpoverlay
	}

	mounts, _, manifest := iso.getToolBindings(cfg)

	// Check that directory mounts for config category are :ro
	for _, m := range mounts {
		if strings.Contains(m, fishConfig+"/functions") {
			if !strings.HasSuffix(m, ":ro") {
				t.Errorf("expected :ro mount for functions dir, got: %s", m)
			}
		}
	}

	// Check that directory paths appear in manifest
	if manifest == nil {
		t.Fatal("expected non-nil manifest")
	}

	manifestPaths := make(map[string]bool)
	for _, entry := range manifest.Overlays {
		manifestPaths[entry.Path] = true
	}

	// Directories should be in manifest
	remappedFunctions := "/home/sandboxuser/.config/fish/functions"
	if !manifestPaths[remappedFunctions] {
		t.Errorf("expected %s in manifest, got entries: %v", remappedFunctions, manifest.Overlays)
	}

	// Files should NOT be in manifest (overlayfs only works on dirs)
	remappedConfigFish := "/home/sandboxuser/.config/fish/config.fish"
	if manifestPaths[remappedConfigFish] {
		t.Errorf("file path %s should not be in manifest", remappedConfigFish)
	}
}

func TestBuildCommonArgs_EnvSorted(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"

	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: "/tmp/test-sandbox",
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
		Environment: map[string]string{
			"ZEBRA": "z",
			"APPLE": "a",
			"MANGO": "m",
		},
	}

	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs failed: %v", err)
	}

	// Find the env var positions
	appleIdx, mangoIdx, zebraIdx := -1, -1, -1
	for i, arg := range args {
		switch arg {
		case "APPLE=a":
			appleIdx = i
		case "MANGO=m":
			mangoIdx = i
		case "ZEBRA=z":
			zebraIdx = i
		}
	}

	if appleIdx == -1 || mangoIdx == -1 || zebraIdx == -1 {
		t.Fatal("Expected all three env vars to be present")
	}

	if appleIdx >= mangoIdx || mangoIdx >= zebraIdx {
		t.Errorf("Environment variables should be sorted: APPLE(%d) < MANGO(%d) < ZEBRA(%d)", appleIdx, mangoIdx, zebraIdx)
	}
}

func TestGetToolBindings_ReadonlyMode_NoManifest(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home", "testuser")
	fishConfig := filepath.Join(homeDir, ".config", "fish")
	if err := os.MkdirAll(filepath.Join(fishConfig, "functions"), 0o755); err != nil {
		t.Fatal(err)
	}

	iso := NewDockerIsolator(DockerConfig{})

	cfg := &Config{
		ProjectDir:       filepath.Join(tmpDir, "project"),
		SandboxHome:      filepath.Join(tmpDir, "sandbox"),
		HomeDir:          homeDir,
		Shell:            "fish",
		DefaultMountMode: "readonly",
	}

	_, _, manifest := iso.getToolBindings(cfg)

	// Readonly mode should not produce any manifest entries
	if len(manifest.Overlays) != 0 {
		t.Errorf("readonly mode should produce empty manifest, got %d entries", len(manifest.Overlays))
	}
}

func TestGetToolBindings_ReadwriteMode_NoManifest(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home", "testuser")
	fishConfig := filepath.Join(homeDir, ".config", "fish")
	if err := os.MkdirAll(filepath.Join(fishConfig, "functions"), 0o755); err != nil {
		t.Fatal(err)
	}

	iso := NewDockerIsolator(DockerConfig{})

	cfg := &Config{
		ProjectDir:       filepath.Join(tmpDir, "project"),
		SandboxHome:      filepath.Join(tmpDir, "sandbox"),
		HomeDir:          homeDir,
		Shell:            "fish",
		DefaultMountMode: "readwrite",
	}

	mounts, _, manifest := iso.getToolBindings(cfg)

	// Readwrite mode should not produce manifest entries
	if len(manifest.Overlays) != 0 {
		t.Errorf("readwrite mode should produce empty manifest, got %d entries", len(manifest.Overlays))
	}

	// Mounts should NOT have :ro suffix (except explicitly ReadOnly bindings)
	for _, m := range mounts {
		if strings.Contains(m, ".config/fish/functions") && strings.HasSuffix(m, ":ro") {
			t.Errorf("readwrite mode should not produce :ro mounts, got: %s", m)
		}
	}
}

func TestGetToolBindings_SplitMode_OverlayBindingsAreRO(t *testing.T) {
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home", "testuser")

	// Create dirs for cache (CategoryData) and config (CategoryConfig)
	miseConfig := filepath.Join(homeDir, ".config", "mise")
	miseData := filepath.Join(homeDir, ".local", "share", "mise")
	if err := os.MkdirAll(miseConfig, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(miseData, 0o755); err != nil {
		t.Fatal(err)
	}

	iso := NewDockerIsolator(DockerConfig{})

	cfg := &Config{
		ProjectDir:       filepath.Join(tmpDir, "project"),
		SandboxHome:      filepath.Join(tmpDir, "sandbox"),
		HomeDir:          homeDir,
		Shell:            "bash",
		DefaultMountMode: "split",
	}

	mounts, _, _ := iso.getToolBindings(cfg)

	// Both config (tmpoverlay) and data (overlay) should be :ro in Docker
	for _, m := range mounts {
		if strings.Contains(m, ".config/mise") || strings.Contains(m, "share/mise") {
			if !strings.HasSuffix(m, ":ro") {
				t.Errorf("split mode: overlay binding should be :ro in Docker, got: %s", m)
			}
		}
	}
}

// TestUserConfiguredEnv asserts a hardcoded default (e.g.
// MISE_FETCH_REMOTE_VERSIONS_TIMEOUT) can tell whether the user configured the
// var themselves, through any mechanism, so it defers rather than clobbering the
// documented override. Passthrough counts only when the host var is actually set.
func TestUserConfiguredEnv(t *testing.T) {
	const name = "MISE_FETCH_REMOTE_VERSIONS_TIMEOUT"

	t.Run("explicit Environment value", func(t *testing.T) {
		cfg := &Config{Environment: map[string]string{name: "10s"}}
		if !userConfiguredEnv(cfg, name) {
			t.Error("expected true for a var set in Environment")
		}
	})
	t.Run("explicit EnvVars value", func(t *testing.T) {
		cfg := &Config{EnvVars: map[string]string{name: "10s"}}
		if !userConfiguredEnv(cfg, name) {
			t.Error("expected true for a var set in EnvVars")
		}
	})
	t.Run("passthrough of a set host var", func(t *testing.T) {
		t.Setenv(name, "10s")
		cfg := &Config{EnvPassthrough: []string{name}}
		if !userConfiguredEnv(cfg, name) {
			t.Error("expected true for a passthrough of a set host var")
		}
	})
	t.Run("passthrough of an unset host var does not count", func(t *testing.T) {
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
		cfg := &Config{EnvPassthrough: []string{name}}
		if userConfiguredEnv(cfg, name) {
			t.Error("an unset passthrough var contributes no value, so the default must still apply")
		}
	})
	t.Run("not configured", func(t *testing.T) {
		if userConfiguredEnv(&Config{}, name) {
			t.Error("expected false when the user set the var nowhere")
		}
	})
}

func TestDockerIsolator_Build_EnvVarsOverridePassthrough(t *testing.T) {
	skipIfNoDocker(t)
	t.Setenv("PASSTHROUGH_CONFLICT", "host-value")

	configDir := setupTestDockerfile(t)
	iso := NewDockerIsolator(DockerConfig{ConfigDir: configDir, KeepContainer: false})

	cfg := &Config{
		ProjectDir:     "/tmp/test-project",
		SandboxHome:    testSandboxHome(t),
		HomeDir:        "/home/testuser",
		Shell:          "/bin/bash",
		Environment:    map[string]string{},
		EnvPassthrough: []string{"PASSTHROUGH_CONFLICT"},
		EnvVars: map[string]string{
			"PASSTHROUGH_CONFLICT": "config-value",
			"LITERAL":              "yes",
		},
	}

	result, err := iso.BuildDocker(context.Background(), cfg)
	if err != nil {
		t.Fatalf("BuildDocker: %v", err)
	}
	joined := strings.Join(result.Args, " ")

	if !strings.Contains(joined, "LITERAL=yes") {
		t.Error("expected LITERAL to be set")
	}
	configIdx := strings.LastIndex(joined, "PASSTHROUGH_CONFLICT=config-value")
	hostIdx := strings.LastIndex(joined, "PASSTHROUGH_CONFLICT=host-value")
	if configIdx == -1 {
		t.Errorf("expected PASSTHROUGH_CONFLICT=config-value in args; got %s", joined)
	}
	if hostIdx != -1 && hostIdx > configIdx {
		t.Errorf("EnvVars must appear after EnvPassthrough; host=%d config=%d", hostIdx, configIdx)
	}
}

// auxMountTool emits a single Optional binding whose source the test creates
// between two configHash calls. It stands in for git's sanitized ignore and
// attributes copies: those appear only once the resolved host config names
// them, which changes the mounts baked into a kept container without changing
// any other hashed input.
type auxMountTool struct{ source string }

func (a *auxMountTool) Name() string          { return "aux-mount-probe" }
func (a *auxMountTool) Description() string   { return "test tool" }
func (a *auxMountTool) Available(string) bool { return true }
func (a *auxMountTool) Bindings(homeDir, _ string) []tools.Binding {
	return []tools.Binding{{
		Source:           a.source,
		Dest:             filepath.Join(homeDir, ".aux-mount-probe"),
		HomeRelativeDest: true,
		Type:             tools.MountBind,
		ReadOnly:         true,
		Optional:         true,
		Category:         tools.CategoryConfig,
	}}
}
func (a *auxMountTool) Environment(_, _ string) []tools.EnvVar { return nil }
func (a *auxMountTool) ShellInit(string) string                { return "" }

// TestDockerIsolator_ConfigHash_ChangesOnToolMounts guards a kept container
// against being reused with a stale set of tool mounts. Volume mounts are baked
// at `docker create` and cannot be added over `docker exec`, so a mount that
// appears after the container was created is simply absent - and a generated
// config key naming a path nothing mounts fails silently.
func TestDockerIsolator_ConfigHash_ChangesOnToolMounts(t *testing.T) {
	homeDir := t.TempDir()
	probe := &auxMountTool{source: filepath.Join(homeDir, "aux-mount-probe-source")}
	tools.Register(probe)
	defer tools.Unregister(probe.Name())

	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "devsandbox:local"
	cfg := &Config{
		HomeDir:     homeDir,
		SandboxHome: filepath.Join(t.TempDir(), "home"),
		ProjectDir:  t.TempDir(),
		Shell:       "bash",
	}

	before := iso.configHash(cfg)
	if err := os.WriteFile(probe.source, []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	after := iso.configHash(cfg)

	if before == after {
		t.Error("configHash unchanged after a tool mount appeared; a kept container would be reused without that mount")
	}
}

// TestDockerIsolator_ConfigHash_StableAcrossHostTerminalEnv pins the other half
// of the same decision: the tool environment is not hashed, so a kept container
// is not thrown away every time the user launches from a different terminal
// pane. Those identifiers are read-only signals about the host pane, and
// recreating the container for them would defeat keep_container entirely.
func TestDockerIsolator_ConfigHash_StableAcrossHostTerminalEnv(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "devsandbox:local"
	cfg := &Config{
		HomeDir:     t.TempDir(),
		SandboxHome: filepath.Join(t.TempDir(), "home"),
		ProjectDir:  t.TempDir(),
		Shell:       "bash",
	}

	t.Setenv("KITTY_WINDOW_ID", "1")
	first := iso.configHash(cfg)
	t.Setenv("KITTY_WINDOW_ID", "2")
	if second := iso.configHash(cfg); first != second {
		t.Errorf("configHash changed with the host terminal window id (%s vs %s)", first, second)
	}
}

// TestRemapEnvValue pins the one exception to the home-to-container-home
// substitution: the project directory is mounted at its identical host path, so
// a value naming it must reach the guest unchanged even when the project lives
// under $HOME. MISE_TRUSTED_CONFIG_PATHS is the value that matters - remapped,
// it names a directory nothing mounts and the project's mise config silently
// stays untrusted. The scheme-prefixed values that motivated the substring
// replace must still be remapped.
func TestRemapEnvValue(t *testing.T) {
	const homeDir = "/home/u"
	const projectDir = "/home/u/Code/p"

	tests := []struct {
		name  string
		value string
		want  string
	}{
		{"MISE_TRUSTED_CONFIG_PATHS equals project dir", projectDir, projectDir},
		{"path below the project dir", projectDir + "/.mise.toml", projectDir + "/.mise.toml"},
		{"unix: scheme on a project path", "unix:" + projectDir + "/a.sock", "unix:" + projectDir + "/a.sock"},
		{"KITTY_LISTEN_ON unix: scheme", "unix:/home/u/.run/1/kitty.sock", "unix:/home/sandboxuser/.run/1/kitty.sock"},
		{"unrelated value", "/opt/tool", "/opt/tool"},
		{"DBUS_SESSION_BUS_ADDRESS unix:path= scheme", "unix:path=/home/u/.run/1/bus", "unix:path=/home/sandboxuser/.run/1/bus"},
		{"DOCKER_HOST unix:// scheme", "unix:///home/u/.run/1/docker.sock", "unix:///home/sandboxuser/.run/1/docker.sock"},
		{"bare home path", "/home/u/.cache/x", "/home/sandboxuser/.cache/x"},
		{"sibling sharing the project dir as a string prefix", "/home/u/Code/p2", "/home/sandboxuser/Code/p2"},
		{"home itself", "/home/u", "/home/sandboxuser"},
		{"outside home", "/etc/x", "/etc/x"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := remapEnvValue(tt.value, homeDir, projectDir); got != tt.want {
				t.Errorf("remapEnvValue(%q) = %q, want %q", tt.value, got, tt.want)
			}
		})
	}

	// Without a project dir there is no exception at all.
	if got := remapEnvValue(projectDir, homeDir, ""); got != "/home/sandboxuser/Code/p" {
		t.Errorf("remapEnvValue with no project dir = %q, want the remapped path", got)
	}
}

// envProbeTool emits fixed environment values so the remap applied to tool
// environments can be asserted end to end through getToolBindings.
type envProbeTool struct{ env []tools.EnvVar }

func (e *envProbeTool) Name() string                           { return "env-remap-probe" }
func (e *envProbeTool) Description() string                    { return "test tool" }
func (e *envProbeTool) Available(string) bool                  { return true }
func (e *envProbeTool) Bindings(_, _ string) []tools.Binding   { return nil }
func (e *envProbeTool) Environment(_, _ string) []tools.EnvVar { return e.env }
func (e *envProbeTool) ShellInit(string) string                { return "" }

// TestGetToolBindings_ProjectDirEnvNotRemapped asserts the container env for a
// project under $HOME carries MISE_TRUSTED_CONFIG_PATHS at the exact host
// project path while home-rooted values are still remapped. The real mise tool
// contributes its own entry when mise is installed on the host, so every entry
// under that name is checked rather than the first.
func TestGetToolBindings_ProjectDirEnvNotRemapped(t *testing.T) {
	homeDir := t.TempDir()
	projectDir := filepath.Join(homeDir, "Code", "p")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}

	probe := &envProbeTool{env: []tools.EnvVar{
		{Name: "MISE_TRUSTED_CONFIG_PATHS", Value: projectDir},
		{Name: "ENV_PROBE_SOCKET", Value: "unix://" + homeDir + "/.run/probe.sock"},
	}}
	tools.Register(probe)
	defer tools.Unregister(probe.Name())

	sandboxHome := filepath.Join(homeDir, ".local", "share", "devsandbox", "p")
	if err := os.MkdirAll(sandboxHome, 0o755); err != nil {
		t.Fatal(err)
	}
	iso := NewDockerIsolator(DockerConfig{})
	cfg := &Config{
		HomeDir:     homeDir,
		SandboxHome: sandboxHome,
		ProjectDir:  projectDir,
		Shell:       "bash",
	}
	_, envVars, _ := iso.getToolBindings(cfg)

	trusted, socket := 0, ""
	for _, env := range envVars {
		if after, ok := strings.CutPrefix(env, "MISE_TRUSTED_CONFIG_PATHS="); ok {
			trusted++
			if after != projectDir {
				t.Errorf("MISE_TRUSTED_CONFIG_PATHS = %q, want exactly %q", after, projectDir)
			}
		}
		if after, ok := strings.CutPrefix(env, "ENV_PROBE_SOCKET="); ok {
			socket = after
		}
	}
	if trusted == 0 {
		t.Error("MISE_TRUSTED_CONFIG_PATHS missing from the container env")
	}
	if want := "unix://" + containerHome + "/.run/probe.sock"; socket != want {
		t.Errorf("ENV_PROBE_SOCKET = %q, want %q", socket, want)
	}
}

// proxyEnvOf returns the `-e NAME=VALUE` pairs in args as a map, and the
// index of the container name so a caller can assert env precedes it.
// proxyEnvOf collects the `-e` entries of a docker argv as the container will
// see them: a `-e NAME=VALUE` verbatim, a bare `-e NAME` resolved from cliEnv
// the way docker and podman resolve it from their own environment. It also
// returns the index of the container name, or -1.
func proxyEnvOf(t *testing.T, args, cliEnv []string, containerName string) (map[string]string, int) {
	t.Helper()
	env := make(map[string]string)
	nameIdx := -1
	for i := 0; i < len(args); i++ {
		if args[i] == containerName && nameIdx < 0 {
			nameIdx = i
		}
		if args[i] != "-e" || i+1 >= len(args) {
			continue
		}
		name, value, ok := strings.Cut(args[i+1], "=")
		if !ok {
			value = resolveBareEnv(t, name, cliEnv)
		}
		env[name] = value
	}
	return env, nameIdx
}

// resolveBareEnv returns the value cliEnv holds for name, failing the test
// when it holds none: a bare `-e NAME` the CLI cannot resolve is passed to
// the daemon as an unset variable, which for a proxy variable is a workload
// that bypasses the proxy. Last wins, as exec.Cmd resolves a duplicate key:
// commandEnv appends the session's value after os.Environ(), so an ambient
// HTTP_PROXY in the test process must not shadow it here.
func resolveBareEnv(t *testing.T, name string, cliEnv []string) string {
	t.Helper()
	for _, kv := range slices.Backward(cliEnv) {
		if value, ok := strings.CutPrefix(kv, name+"="); ok {
			return value
		}
	}
	t.Fatalf("-e %s is bare and the CLI environment %v does not carry it", name, cliEnv)
	return ""
}

// TestBuildExecArgs_CarriesCurrentProxyEnv is the keep_container half of the
// per-session proxy credential: a reused container was created with the env
// of the session that created it, so an exec into it must hand the workload
// the current session's URL - token included - and the rest of the proxy set,
// or every request from the second session is refused with 407.
func TestBuildExecArgs_CarriesCurrentProxyEnv(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	cfg := &Config{
		Shell:           "/bin/bash",
		ProxyEnabled:    true,
		ProxyHost:       "host.docker.internal",
		ProxyPort:       8080,
		ProxyAuthToken:  "fedcba9876543210",
		ProxyCAPath:     "/tmp/devsandbox-ca-src.crt",
		ProxyExtraEnv:   []string{"MY_TOOL_PROXY"},
		ProxyExtraCAEnv: []string{"MY_TOOL_CA_BUNDLE"},
	}

	args := iso.buildExecArgs(cfg, "container")
	env, nameIdx := proxyEnvOf(t, args, iso.commandEnv(cfg), "container")
	if nameIdx < 0 {
		t.Fatalf("container name missing from exec args %v", args)
	}
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-e" && i > nameIdx {
			t.Errorf("-e %s comes after the container name; docker exec reads it as the command", args[i+1])
		}
	}

	want := proxyenv.URL("host.docker.internal", 8080, "fedcba9876543210")
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "YARN_HTTP_PROXY", "YARN_HTTPS_PROXY", "MY_TOOL_PROXY"} {
		if got := env[name]; got != want {
			t.Errorf("exec %s = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]string{
		"NO_PROXY":            "localhost,127.0.0.1",
		"DEVSANDBOX_PROXY":    "1",
		"SSL_CERT_FILE":       containerCACertPath,
		"MY_TOOL_CA_BUNDLE":   containerCACertPath,
		"NODE_EXTRA_CA_CERTS": containerCACertPath,
	} {
		if got := env[name]; got != want {
			t.Errorf("exec %s = %q, want %q", name, got, want)
		}
	}
	// The shim-facing trio and the CA mount are create-time only.
	for _, name := range []string{"PROXY_MODE", "PROXY_HOST", "PROXY_PORT"} {
		if _, ok := env[name]; ok {
			t.Errorf("exec re-injects create-time %s", name)
		}
	}
	if strings.Contains(strings.Join(args, " "), cfg.ProxyCAPath) {
		t.Errorf("exec args mount the CA certificate; that is create-time: %v", args)
	}
	if !slices.Contains(args, "/bin/bash") || args[len(args)-1] != "/bin/bash" {
		t.Errorf("exec args must end with the shell: %v", args)
	}
}

// TestSecretEnvVars_StayOffTheEngineCommandLine covers every path that starts a
// workload: a value from a host command is named bare and reaches the CLI
// through its environment, with or without the proxy.
func TestSecretEnvVars_StayOffTheEngineCommandLine(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	cfg := &Config{
		Shell:         "/bin/bash",
		ProjectDir:    t.TempDir(),
		HomeDir:       t.TempDir(),
		SandboxHome:   t.TempDir(),
		SandboxRoot:   t.TempDir(),
		SecretEnvVars: map[string]string{"DB_PASSWORD": "s3cret"},
	}
	run, err := iso.buildRunArgs(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The engine would store the value in a kept container's config, where it
	// outlives the session. Each exec sends it instead.
	create, err := NewDockerIsolator(DockerConfig{KeepContainer: true}).buildCreateArgs(cfg, "container")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(create, "DB_PASSWORD") {
		t.Errorf("create argv stores the variable in the container: %v", create)
	}
	for name, args := range map[string][]string{
		"run":  run,
		"exec": iso.buildExecArgs(cfg, "container"),
		"mise": iso.miseExecArgs(cfg, "container", "mise", "install"),
	} {
		if strings.Contains(strings.Join(args, " "), "s3cret") {
			t.Errorf("%s argv carries the value: %v", name, args)
		}
		if i := slices.Index(args, "DB_PASSWORD"); i < 1 || args[i-1] != "-e" {
			t.Errorf("%s argv does not name the variable: %v", name, args)
		}
	}
	env := iso.commandEnv(cfg)
	if !slices.Contains(env, "DB_PASSWORD=s3cret") {
		t.Error("commandEnv does not carry the value")
	}
	if slices.Contains(env, "NO_PROXY=*") {
		t.Error("commandEnv turns off the host proxy for the CLI in a launch without the sandbox proxy")
	}

	// A kept container survives a rotated value but not a removed variable.
	hash := iso.configHash(cfg)
	cfg.SecretEnvVars = map[string]string{"DB_PASSWORD": "rotated"}
	if iso.configHash(cfg) != hash {
		t.Error("a rotated value recreates the container")
	}
	cfg.SecretEnvVars = nil
	if iso.configHash(cfg) == hash {
		t.Error("a removed variable keeps the container that holds it")
	}
}

// The engine takes the last value of a name, so a user's MISE_OFFLINE must not
// come after the one the installation needs.
func TestMiseExecArgs_InstallSettingsWinOverSecretEnv(t *testing.T) {
	cfg := &Config{ProjectDir: "/p", SecretEnvVars: map[string]string{"MISE_OFFLINE": "1", "MISE_GLOBAL_CONFIG_FILE": "/x"}}
	args := NewDockerIsolator(DockerConfig{}).miseExecArgs(cfg, "container", "mise", "install")
	for name, want := range map[string]string{"MISE_OFFLINE": "MISE_OFFLINE=0", "MISE_GLOBAL_CONFIG_FILE": "MISE_GLOBAL_CONFIG_FILE=/dev/null"} {
		user, own := slices.Index(args, name), slices.Index(args, want)
		if user < 0 || own < user {
			t.Errorf("%s: want %q after the user's entry, got %v", name, want, args)
		}
	}
}

func TestCheckSecretEnvNames(t *testing.T) {
	for _, name := range []string{"DOCKER_HOST", "PATH", "https_proxy", "CONTAINERS_CONF", "LD_PRELOAD"} {
		if err := CheckSecretEnvNames(BackendDocker, map[string]string{name: "x"}); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v, want it refused by name", name, err)
		}
	}
	if err := CheckSecretEnvNames(BackendDocker, map[string]string{"DB_PASSWORD": "x", "GH_TOKEN": "x"}); err != nil {
		t.Errorf("ordinary names refused: %v", err)
	}
	if err := CheckSecretEnvNames(BackendBwrap, map[string]string{"DOCKER_HOST": "x"}); err != nil {
		t.Errorf("bwrap refused a name no CLI reads: %v", err)
	}
}

// TestBuildExecArgs_NoProxyEnvWhenProxyOff pins that a non-proxy session exec
// carries no proxy variables at all. Tool variables still ride on `-e`, so
// the check is on the proxy names, not on the flag.
func TestBuildExecArgs_NoProxyEnvWhenProxyOff(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	cfg := &Config{Shell: "/bin/bash", HomeDir: "/home/testuser", ProxyAuthToken: "tok"}
	args := iso.buildExecArgs(cfg, "container")
	for _, arg := range args {
		if strings.Contains(strings.ToUpper(arg), "PROXY") || strings.Contains(arg, "tok") {
			t.Errorf("exec args carry a proxy variable with the proxy off: %v", args)
		}
	}
	if env := iso.commandEnv(cfg); env != nil {
		t.Errorf("commandEnv = %v with the proxy off, want nil so the CLI inherits unchanged", env)
	}
}

// TestProxyEnvArgs_KeepsCredentialOutOfArgv pins where the credential is
// allowed to appear on the Docker backend: named as a bare `-e NAME` in argv,
// valued only in the CLI's environment. The CLI is attached for the whole
// session and its command line is readable by every local user.
func TestProxyEnvArgs_KeepsCredentialOutOfArgv(t *testing.T) {
	const token = "fedcba9876543210fedcba9876543210"
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"
	cfg := &Config{
		ProjectDir:     "/tmp/test-project",
		SandboxHome:    "/tmp/test-sandbox",
		HomeDir:        "/home/testuser",
		Shell:          "/bin/bash",
		ProxyEnabled:   true,
		ProxyHost:      "10.0.2.2",
		ProxyPort:      8081,
		ProxyAuthToken: token,
		ProxyCAPath:    "/tmp/devsandbox-ca-src.crt",
		ProxyExtraEnv:  []string{"MY_TOOL_PROXY"},
	}

	createArgs, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs: %v", err)
	}
	for _, argv := range [][]string{createArgs, iso.buildExecArgs(cfg, "container"), iso.miseExecArgs(cfg, "container", "mise", "install", "-y")} {
		for _, arg := range argv {
			if strings.Contains(arg, token) {
				t.Errorf("argv carries the session token in %q", arg)
			}
		}
	}

	want := proxyenv.URL("10.0.2.2", 8081, token)
	env := iso.commandEnv(cfg)
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "YARN_HTTP_PROXY", "YARN_HTTPS_PROXY", "MY_TOOL_PROXY"} {
		if !slices.Contains(createArgs, name) {
			t.Errorf("create argv does not name %s bare", name)
		}
		if !slices.Contains(env, name+"="+want) {
			t.Errorf("CLI environment lacks %s=%s", name, want)
		}
	}
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if value == want || kv == "NO_PROXY=*" || kv == "no_proxy=*" {
			continue
		}
		if _, inherited := os.LookupEnv(name); !inherited {
			t.Errorf("CLI environment carries %s=%q, which is neither inherited nor a credential", name, value)
		}
	}
	if !slices.Contains(createArgs, "NO_PROXY=localhost,127.0.0.1") {
		t.Errorf("NO_PROXY, which carries no credential, left argv: %v", createArgs)
	}
	// The CLI's own daemon transport reads the same HTTP(S)_PROXY on a tcp://
	// DOCKER_HOST, so the CLI environment must opt it out - last wins under
	// exec.Cmd - while the container keeps the explicit argv value above.
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if got := resolveBareEnv(t, name, env); got != "*" {
			t.Errorf("CLI environment %s = %q, want * so the engine CLI does not dial its daemon through the sandbox proxy", name, got)
		}
		if slices.Contains(createArgs, name) {
			t.Errorf("create argv names %s bare; the CLI's * would reach the container", name)
		}
	}
}

// TestExecCommand_CarriesCurrentProxyEnv is the keep_container half of the
// per-session credential on the path that actually runs: the exec the
// workload is attached to must be built from buildExecArgs and carry
// commandEnv, or a reused container inherits the previous session's
// credential and every request is refused with 407.
func TestExecCommand_CarriesCurrentProxyEnv(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	cfg := &Config{
		Shell:          "/bin/bash",
		Interactive:    true,
		Command:        []string{"claude", "--resume"},
		ProxyEnabled:   true,
		ProxyHost:      "host.docker.internal",
		ProxyPort:      8080,
		ProxyAuthToken: "fedcba9876543210",
	}

	cmd := iso.execCommand("/usr/bin/docker", cfg, "container")
	if cmd.Path != "/usr/bin/docker" {
		t.Errorf("command path = %q, want /usr/bin/docker", cmd.Path)
	}
	if want := append([]string{"/usr/bin/docker"}, iso.buildExecArgs(cfg, "container")...); !slices.Equal(cmd.Args, want) {
		t.Errorf("exec argv = %v, want buildExecArgs' %v", cmd.Args, want)
	}
	env, nameIdx := proxyEnvOf(t, cmd.Args, cmd.Env, "container")
	if nameIdx < 0 || !slices.Equal(cmd.Args[nameIdx+1:], cfg.Command) {
		t.Errorf("exec argv = %v, want the container name followed by the workload command", cmd.Args)
	}
	if want := proxyenv.URL("host.docker.internal", 8080, "fedcba9876543210"); env["HTTP_PROXY"] != want {
		t.Errorf("exec HTTP_PROXY = %q, want %q", env["HTTP_PROXY"], want)
	}
	if !slices.Equal(cmd.Env, iso.commandEnv(cfg)) {
		t.Error("exec command does not run with commandEnv")
	}
}

// TestMiseExecArgs_CarriesCurrentProxyEnv covers the other exec into a reused
// container: the boot-time mise install is the one phase that needs the
// network, so it needs this session's credential just as the workload does.
func TestMiseExecArgs_CarriesCurrentProxyEnv(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	cfg := &Config{
		ProjectDir:     "/tmp/test-project",
		ProxyEnabled:   true,
		ProxyHost:      "host.docker.internal",
		ProxyPort:      8080,
		ProxyAuthToken: "fedcba9876543210",
	}

	args := iso.miseExecArgs(cfg, "container", "mise", "install", "-y")
	env, nameIdx := proxyEnvOf(t, args, iso.commandEnv(cfg), "container")
	if nameIdx < 0 || !slices.Equal(args[nameIdx+1:], []string{"mise", "install", "-y"}) {
		t.Fatalf("mise exec argv = %v, want the container name followed by the mise command", args)
	}
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-e" && i > nameIdx {
			t.Errorf("-e %s comes after the container name; docker exec reads it as the command", args[i+1])
		}
	}
	if want := proxyenv.URL("host.docker.internal", 8080, "fedcba9876543210"); env["HTTP_PROXY"] != want {
		t.Errorf("mise exec HTTP_PROXY = %q, want %q", env["HTTP_PROXY"], want)
	}
	for name, want := range map[string]string{"MISE_OFFLINE": "0", "MISE_GLOBAL_CONFIG_FILE": "/dev/null"} {
		if env[name] != want {
			t.Errorf("mise exec %s = %q, want %q", name, env[name], want)
		}
	}
	if i := slices.Index(args, "--workdir"); i < 0 || args[i+1] != cfg.ProjectDir {
		t.Errorf("mise exec argv = %v, want --workdir %s", args, cfg.ProjectDir)
	}

	off := iso.miseExecArgs(&Config{ProjectDir: "/p"}, "container", "mise", "ls", "--missing")
	for i := 0; i < len(off)-1; i++ {
		if off[i] == "-e" && strings.Contains(off[i+1], "PROXY") {
			t.Errorf("mise exec argv carries %s with the proxy off", off[i+1])
		}
	}
}

// TestBuildCommonArgs_TrustsProjectMiseConfigWithoutHostMise pins that the
// in-sandbox trust for the project's mise configs does not depend on mise
// being installed on the host: the image carries its own mise and the boot
// runs `mise install` either way, so a host without mise used to boot a guest
// whose project config was untrusted. With host mise present the variable is
// still emitted exactly once.
func TestBuildCommonArgs_TrustsProjectMiseConfigWithoutHostMise(t *testing.T) {
	cfg := &Config{
		ProjectDir:  "/tmp/test-project",
		SandboxHome: "/tmp/test-sandbox",
		HomeDir:     "/home/testuser",
		Shell:       "/bin/bash",
	}
	count := func(t *testing.T) int {
		t.Helper()
		iso := NewDockerIsolator(DockerConfig{})
		iso.imageTag = "test:latest"
		args, err := iso.buildCommonArgs(cfg)
		if err != nil {
			t.Fatalf("buildCommonArgs: %v", err)
		}
		n := 0
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-e" && args[i+1] == "MISE_TRUSTED_CONFIG_PATHS="+cfg.ProjectDir {
				n++
			}
		}
		return n
	}

	t.Run("no mise on the host", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if got := count(t); got != 1 {
			t.Errorf("MISE_TRUSTED_CONFIG_PATHS emitted %d times without host mise, want 1", got)
		}
	})
	t.Run("mise on the host", func(t *testing.T) {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "mise"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		if got := count(t); got != 1 {
			t.Errorf("MISE_TRUSTED_CONFIG_PATHS emitted %d times with host mise, want exactly 1", got)
		}
	})
}

// TestBuildCommonArgs_ProxyURLCarriesSessionToken asserts docker create hands
// the container proxyenv.URL with the configured credential in every proxy
// address variable, alongside the create-time trio and CA mount.
func TestBuildCommonArgs_ProxyURLCarriesSessionToken(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"
	cfg := &Config{
		ProjectDir:     "/tmp/test-project",
		SandboxHome:    "/tmp/test-sandbox",
		HomeDir:        "/home/testuser",
		Shell:          "/bin/bash",
		ProxyEnabled:   true,
		ProxyHost:      "10.0.2.2",
		ProxyPort:      8081,
		ProxyAuthToken: "fedcba9876543210",
		ProxyCAPath:    "/tmp/devsandbox-ca-src.crt",
		ProxyExtraEnv:  []string{"MY_TOOL_PROXY"},
	}

	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs: %v", err)
	}
	env, _ := proxyEnvOf(t, args, iso.commandEnv(cfg), "")

	want := proxyenv.URL("10.0.2.2", 8081, "fedcba9876543210")
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "YARN_HTTP_PROXY", "YARN_HTTPS_PROXY", "MY_TOOL_PROXY"} {
		if got := env[name]; got != want {
			t.Errorf("create %s = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]string{
		"PROXY_MODE": "true",
		"PROXY_HOST": "10.0.2.2",
		"PROXY_PORT": "8081",
	} {
		if got := env[name]; got != want {
			t.Errorf("create %s = %q, want %q", name, got, want)
		}
	}
	if !strings.Contains(strings.Join(args, " "), "-v /tmp/devsandbox-ca-src.crt:"+containerCACertPath+":ro") {
		t.Errorf("create args do not mount the CA certificate: %v", args)
	}

	// The exec path renders the same proxy set from the same source: every
	// variable the shared list owns has the same value on both.
	execEnv, _ := proxyEnvOf(t, iso.buildExecArgs(cfg, "container"), iso.commandEnv(cfg), "container")
	shared := proxyenv.Vars(want, cfg.ProxyExtraEnv)
	shared = append(shared, proxyenv.CAVars(containerCACertPath, cfg.ProxyExtraCAEnv)...)
	for _, v := range shared {
		if got, ok := execEnv[v.Name]; !ok || got != env[v.Name] {
			t.Errorf("exec %s = %q ok=%v, want the create-time %q", v.Name, got, ok, env[v.Name])
		}
	}
}

// TestDockerIsolator_ConfigHash_IgnoresAuthToken pins that the per-session
// credential does not force a container recreate: docker exec re-injects it.
func TestDockerIsolator_ConfigHash_IgnoresAuthToken(t *testing.T) {
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "devsandbox:local"

	a := &Config{ProxyEnabled: true, ProxyPort: 8080, ProxyAuthToken: "session-one"}
	b := &Config{ProxyEnabled: true, ProxyPort: 8080, ProxyAuthToken: "session-two"}
	if iso.configHash(a) != iso.configHash(b) {
		t.Error("configHash changed with the auth token; a kept container would be recreated every session")
	}
}

// TestBuildCommonArgs_KeepsPassthroughValueOutOfArgv pins how a passed-through
// host variable reaches the container: named as a bare `-e NAME`, so that the
// engine CLI reads the value from its own environment. The CLI's command line
// is readable by every local user for the whole session.
func TestBuildCommonArgs_KeepsPassthroughValueOutOfArgv(t *testing.T) {
	const value = "passthrough-value-0123456789"
	t.Setenv("PASSTHROUGH_TOKEN", value)
	t.Setenv("NO_PROXY", "internal.example")
	iso := NewDockerIsolator(DockerConfig{})
	iso.imageTag = "test:latest"
	cfg := &Config{
		ProjectDir:     "/tmp/test-project",
		SandboxHome:    "/tmp/test-sandbox",
		HomeDir:        "/home/testuser",
		Shell:          "/bin/bash",
		EnvPassthrough: []string{"PASSTHROUGH_TOKEN", "PASSTHROUGH_UNSET", "NO_PROXY"},
	}

	args, err := iso.buildCommonArgs(cfg)
	if err != nil {
		t.Fatalf("buildCommonArgs: %v", err)
	}
	for _, arg := range args {
		if strings.Contains(arg, value) {
			t.Errorf("argv carries the passed-through value in %q", arg)
		}
		if strings.Contains(arg, "PASSTHROUGH_UNSET") {
			t.Errorf("argv names a variable that is not set on the host: %q", arg)
		}
	}
	bare := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-e" && args[i+1] == "PASSTHROUGH_TOKEN" {
			bare = true
		}
	}
	if !bare {
		t.Errorf("argv lacks a bare -e PASSTHROUGH_TOKEN: %v", args)
	}
	// The CLI can run with NO_PROXY=* in its own environment (commandEnv), so
	// a bare name would give the container that wildcard.
	if !slices.Contains(args, "NO_PROXY=internal.example") {
		t.Errorf("argv lacks NO_PROXY with the host value: %v", args)
	}
	if env := iso.commandEnv(cfg); env != nil {
		t.Errorf("commandEnv = %d entries, want nil so that the CLI inherits the host value", len(env))
	}
}
