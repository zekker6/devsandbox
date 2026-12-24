package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"devsandbox/internal/config"
	"devsandbox/internal/sandbox"
	"devsandbox/internal/sandbox/mounts"
)

func TestSourceUntrustedRoots(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	base := filepath.Join(home, "sandboxes")
	repo := filepath.Join(home, "repo")
	worktreeDir := filepath.Join(home, "linked")
	shared := filepath.Join(home, "shared")
	dotfiles := filepath.Join(home, ".git")
	for _, dir := range []string{filepath.Join(repo, "sub"), shared, dotfiles, filepath.Join(base, "other-12345678"), filepath.Join(base, "bare-12345678")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q", repo},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", repo, "worktree", "add", "-q", worktreeDir},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	other := filepath.Join(home, "other")
	writeTestFile(t, filepath.Join(base, "other-12345678", "metadata.json"), `{"name":"other","project_dir":"`+other+`"}`)

	newConfig := func(projectDir string) *sandbox.Config {
		return &sandbox.Config{
			HomeDir:     home,
			ProjectDir:  projectDir,
			SandboxBase: base,
			SandboxHome: filepath.Join(base, "x", "home"),
			MountsConfig: mounts.NewEngine(config.MountsConfig{Rules: []config.MountRule{
				{Pattern: shared, Mode: "readwrite"},
				{Pattern: filepath.Join(home, "sandboxes"), Mode: "readonly"},
			}}, home),
		}
	}

	for name, tt := range map[string]struct {
		projectDir string
		want       []string
	}{
		"subdirectory of a repository": {filepath.Join(repo, "sub"), []string{filepath.Join(repo, "sub"), repo, base, other, shared}},
		"linked worktree":              {worktreeDir, []string{worktreeDir, repo, other}},
	} {
		roots, err := sourceUntrustedRoots(newConfig(tt.projectDir), tt.projectDir)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, want := range tt.want {
			if !slices.Contains(roots, want) {
				t.Errorf("%s: roots = %v, want %s in them", name, roots, want)
			}
		}
		for _, root := range roots {
			if !filepath.IsAbs(root) || root == home {
				t.Errorf("%s: root %q would refuse every program or match none", name, root)
			}
		}
	}
}

// A tool the config mounts read-write is one an earlier session could replace.
func TestSourceUntrustedRoots_WritableToolMount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	data := filepath.Join(home, ".local", "share", "mise")
	bin := filepath.Join(home, "bin")
	for _, dir := range []string{data, bin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "mise"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	for mode, want := range map[string]bool{"": false, "readonly": false, "readwrite": true, "disabled": false} {
		cfg := &sandbox.Config{HomeDir: home, ProjectDir: t.TempDir(), SandboxBase: filepath.Join(home, "none"), SandboxHome: filepath.Join(home, "none", "home")}
		if mode != "" {
			cfg.ToolsConfig = map[string]any{"mise": map[string]any{"mount_mode": mode}}
		}
		if got := slices.Contains(writableToolSources(cfg), data); got != want {
			t.Errorf("mount_mode %q: writable = %v, want %v (%v)", mode, got, want, writableToolSources(cfg))
		}
	}
}
