package tools

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"

	"devsandbox/internal/config"
	"devsandbox/internal/fsutil"
)

// ActiveToolsConfig contains configuration for running active tools.
type ActiveToolsConfig struct {
	HomeDir string
	// GuestHome is the sandbox's view of its home when it differs from
	// HomeDir; see GlobalConfig.GuestHome.
	GuestHome        string
	SandboxHome      string
	DefaultMountMode string
	ProjectDir       string
	GitRepoRoot      string
	ToolsConfig      map[string]any

	// LaunchedAgent is the canonical agent name derived from the command argv,
	// or empty when the command is not a known agent.
	LaunchedAgent string
}

// ActiveToolsRunner manages the lifecycle of active tools.
type ActiveToolsRunner struct {
	cfg       ActiveToolsConfig
	logger    ErrorLogger
	started   []ActiveTool
	bgCleanup sync.WaitGroup
}

// NewActiveToolsRunner creates a runner for active tools.
// Returns a start function and a cleanup function.
// The start function must be called to actually start the tools.
// It returns true if any tools were started.
// The cleanup function should be called when done (even if start fails).
func NewActiveToolsRunner(cfg ActiveToolsConfig, logger ErrorLogger) (start func(ctx context.Context) (bool, error), cleanup func()) {
	runner := &ActiveToolsRunner{
		cfg:    cfg,
		logger: logger,
	}

	return runner.start, runner.cleanup
}

// start configures and starts all active tools.
// Returns true if any tools were started, false otherwise.
func (r *ActiveToolsRunner) start(ctx context.Context) (bool, error) {
	home := r.cfg.HomeDir
	sandboxHome := r.cfg.SandboxHome

	// Reclaim socket dirs from runs that are gone. Must happen before any tool
	// creates its sockets, so that a PID reused from a crashed run starts clean.
	if _, err := cleanupStaleRunDirs(sandboxHome); err != nil && r.logger != nil {
		r.logger.LogErrorf("tools", "clean stale run dirs: %v", err)
	}

	avail := Available(home)

	// Provision the shared temp directory before any tool starts: it is the
	// bind source for a non-optional mount and the value of $TMPDIR, so a
	// failure here is fatal rather than degraded.
	if AnyNeedsSharedTmp(avail) {
		bgRemove := func(path string) {
			r.bgCleanup.Go(func() {
				if err := fsutil.RemoveAllForce(path); err != nil && r.logger != nil {
					r.logger.LogErrorf("tools", "shared tmp async cleanup %s: %v", path, err)
				}
			})
		}
		if err := prepareSharedTmpWithBg(home, sandboxHome, r.logger, bgRemove); err != nil {
			return false, err
		}
	}

	// Find and start active tools
	for _, tool := range avail {
		at, ok := tool.(ActiveTool)
		if !ok {
			continue
		}

		// Configure tool if it supports configuration
		if configurable, ok := tool.(ToolWithConfig); ok {
			globalCfg := GlobalConfig{
				DefaultMountMode: r.cfg.DefaultMountMode,
				ProjectDir:       r.cfg.ProjectDir,
				HomeDir:          r.cfg.HomeDir,
				GuestHome:        r.cfg.GuestHome,
				GitRepoRoot:      r.cfg.GitRepoRoot,
				LaunchedAgent:    r.cfg.LaunchedAgent,
			}
			configurable.Configure(globalCfg, config.ToolSection(r.cfg.ToolsConfig, tool.Name()))
		}

		// Set logger if tool supports it
		if loggable, ok := tool.(ToolWithLogger); ok && r.logger != nil {
			loggable.SetLogger(r.logger)
		}

		// Start the tool
		if err := at.Start(ctx, home, sandboxHome); err != nil {
			// Stop already started tools on error
			r.stopStarted()
			return false, fmt.Errorf("failed to start %s: %w", tool.Name(), err)
		}
		r.started = append(r.started, at)
	}

	return len(r.started) > 0, nil
}

// cleanup stops all started tools in reverse order.
func (r *ActiveToolsRunner) cleanup() {
	r.stopStarted()
	r.bgCleanup.Wait()

	// Close logger if it implements io.Closer
	if closer, ok := r.logger.(io.Closer); ok {
		_ = closer.Close()
	}
}

// stopStarted stops all started tools in reverse order. Errors are logged but
// do not abort teardown — callers have no useful remediation for a Stop
// failure, but the operator should see them.
func (r *ActiveToolsRunner) stopStarted() {
	for _, t := range slices.Backward(r.started) {

		if err := t.Stop(); err != nil && r.logger != nil {
			r.logger.LogErrorf("tools", "stop %s: %v", t.Name(), err)
		}
	}
	r.started = nil
}
