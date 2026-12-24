package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"devsandbox/internal/cmdpattern"
	"devsandbox/internal/config"
	"devsandbox/internal/sandbox"
	"devsandbox/internal/sandbox/mounts"
	"devsandbox/internal/sandbox/tools"
	"devsandbox/internal/worktree"
)

// sourceUntrustedRoots lists the host directories a sandbox may have written: a
// source command must not take its program, or a variable that loads code, from
// one. The current project alone is not enough, because an earlier session may
// have had another project directory, or a parent of this one.
//
// A project whose sandbox was removed, and a writable mount no longer in the
// config, leave no record and are not covered.
func sourceUntrustedRoots(cfg *sandbox.Config, projectDir string) ([]string, error) {
	// The sandbox base also covers --worktree checkouts.
	roots := []string{projectDir, cfg.SandboxBase, tools.SharedTmpRoot(cfg.HomeDir)}

	checkouts, err := enclosingCheckouts(projectDir, cfg.HomeDir)
	if err != nil {
		return nil, err
	}
	roots = append(roots, checkouts...)

	sandboxes, err := sandbox.ListSandboxes(cfg.SandboxBase)
	if err != nil {
		return nil, fmt.Errorf("list the projects a sandbox could write: %w", err)
	}
	for _, s := range sandboxes {
		// Not absolute when the sandbox has no metadata.
		if filepath.IsAbs(s.ProjectDir) {
			roots = append(roots, s.ProjectDir)
		}
	}

	if cfg.MountsConfig != nil {
		for path, rule := range cfg.MountsConfig.ExpandedPaths() {
			if rule.Mode == mounts.ModeReadWrite {
				roots = append(roots, path)
			}
		}
	}
	return append(roots, writableToolSources(cfg)...), nil
}

// enclosingCheckouts returns the repositories projectDir lies in, and the main
// checkout of a linked worktree. One that holds the home directory is left out:
// a dotfiles repository there would make every program under it untrusted. If a
// sandbox did run in it, the sandbox list has it.
func enclosingCheckouts(projectDir, homeDir string) ([]string, error) {
	var found []string
	add := func(dir string) {
		holdsHome := slices.ContainsFunc(cmdpattern.ResolvedSpellings(homeDir), func(home string) bool {
			return cmdpattern.PathUnder(home, cmdpattern.ResolveRoots([]string{dir}))
		})
		if !holdsHome {
			found = append(found, dir)
		}
	}
	for _, dir := range cmdpattern.ResolvedSpellings(projectDir) {
		for ; ; dir = filepath.Dir(dir) {
			if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
				add(dir)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("find the repository of %s: %w", projectDir, err)
			}
			if dir == filepath.Dir(dir) {
				break
			}
		}
	}
	main, err := worktree.LinkedRepoRoot(projectDir)
	if err != nil {
		return nil, fmt.Errorf("find the main checkout of %s: %w", projectDir, err)
	}
	if main != "" {
		add(main)
	}
	return found, nil
}

// writableToolSources returns the host paths the enabled tools bind read-write.
func writableToolSources(cfg *sandbox.Config) []string {
	globalCfg := tools.GlobalConfig{
		DefaultMountMode: cfg.DefaultMountMode,
		ProjectDir:       cfg.ProjectDir,
		HomeDir:          cfg.HomeDir,
		GitRepoRoot:      cfg.GitRepoRoot,
		LaunchedAgent:    cfg.LaunchedAgent,
	}
	var sources []string
	for _, tool := range tools.Available(cfg.HomeDir) {
		mode := config.ToolMountMode(cfg.ToolsConfig, tool.Name())
		if mode == "disabled" {
			continue
		}
		if configurable, ok := tool.(tools.ToolWithConfig); ok {
			configurable.Configure(globalCfg, config.ToolSection(cfg.ToolsConfig, tool.Name()))
		}
		for _, b := range tool.Bindings(cfg.HomeDir, cfg.SandboxHome) {
			sandbox.ResolveBindingType(&b, mode, cfg.DefaultMountMode)
			if b.Type != tools.MountBind || b.ReadOnly {
				continue
			}
			// A socket holds no code, and the variable that names it, such as
			// SSH_AUTH_SOCK, must reach the command.
			if info, err := os.Stat(b.Source); err == nil && info.Mode()&fs.ModeSocket != 0 {
				continue
			}
			sources = append(sources, b.Source)
		}
	}
	return sources
}
