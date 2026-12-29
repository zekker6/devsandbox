package main

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"devsandbox/internal/config"
	"devsandbox/internal/proxy"
	"devsandbox/internal/session"
)

func TestWorktreeFlagsRegistered(t *testing.T) {
	cmd := &cobra.Command{}
	addSandboxFlags(cmd)

	wt := cmd.Flags().Lookup("worktree")
	if wt == nil {
		t.Fatal("--worktree flag missing")
	}
	if wt.NoOptDefVal == "" {
		t.Error("--worktree should have NoOptDefVal so bare --worktree is accepted")
	}
	if v, _ := cmd.Flags().GetString("worktree"); v != "" {
		t.Errorf("default --worktree = %q, want empty", v)
	}

	if cmd.Flags().Lookup("worktree-base") == nil {
		t.Fatal("--worktree-base flag missing")
	}
}

func TestBuildLogSkipConfig(t *testing.T) {
	t.Run("empty config returns nil", func(t *testing.T) {
		got := buildLogSkipConfig(&config.Config{})
		if got != nil {
			t.Errorf("expected nil for empty config, got %+v", got)
		}
	})

	t.Run("populated config maps fields verbatim", func(t *testing.T) {
		appCfg := &config.Config{Proxy: config.ProxyConfig{
			LogSkip: config.ProxyLogSkipConfig{Rules: []config.ProxyLogSkipRule{
				{Pattern: "telemetry.example.com"},
				{Pattern: "*/v1/traces", Scope: "url", Type: "glob"},
				{Pattern: "/v1/metrics", Scope: "path", Type: "exact"},
			}},
		}}
		got := buildLogSkipConfig(appCfg)
		if got == nil {
			t.Fatal("expected non-nil result")
		}
		if len(got.Rules) != 3 {
			t.Fatalf("expected 3 rules, got %d", len(got.Rules))
		}
		if got.Rules[0].Pattern != "telemetry.example.com" || got.Rules[0].Scope != "" || got.Rules[0].Type != "" {
			t.Errorf("rule[0] mismatch: %+v", got.Rules[0])
		}
		if got.Rules[1].Pattern != "*/v1/traces" || got.Rules[1].Scope != proxy.FilterScopeURL || got.Rules[1].Type != proxy.PatternTypeGlob {
			t.Errorf("rule[1] mismatch: %+v", got.Rules[1])
		}
		if got.Rules[2].Pattern != "/v1/metrics" || got.Rules[2].Scope != proxy.FilterScopePath || got.Rules[2].Type != proxy.PatternTypeExact {
			t.Errorf("rule[2] mismatch: %+v", got.Rules[2])
		}
	})
}

func TestResolveSessionName(t *testing.T) {
	storeIn := func(dir string) func() (*session.Store, error) {
		return func() (*session.Store, error) { return session.NewStore(dir), nil }
	}
	noStore := func() (*session.Store, error) { return nil, errors.New("no home") }

	t.Run("flag name wins", func(t *testing.T) {
		if got := resolveSessionName("mine", "/work/proj", storeIn(t.TempDir())); got != "mine" {
			t.Errorf("name = %q, want %q", got, "mine")
		}
	})

	t.Run("auto name when unset", func(t *testing.T) {
		if got := resolveSessionName("", "/work/proj", storeIn(t.TempDir())); got != "proj" {
			t.Errorf("name = %q, want %q", got, "proj")
		}
	})

	t.Run("auto name avoids a live session", func(t *testing.T) {
		dir := t.TempDir()
		live := &session.Session{Name: "proj", PID: os.Getpid(), StartedAt: time.Now(), WorkDir: "/work/proj"}
		if err := session.NewStore(dir).Register(live); err != nil {
			t.Fatalf("Register: %v", err)
		}
		if got := resolveSessionName("", "/work/proj", storeIn(dir)); got != "proj-2" {
			t.Errorf("name = %q, want %q", got, "proj-2")
		}
	})

	t.Run("store failure keeps the name unset", func(t *testing.T) {
		if got := resolveSessionName("", "/work/proj", noStore); got != "" {
			t.Errorf("name = %q, want empty", got)
		}
		if got := resolveSessionName("mine", "/work/proj", noStore); got != "mine" {
			t.Errorf("name = %q, want %q", got, "mine")
		}
	})
}

func TestAskModeHint_NamesTheConfiguredTimeout(t *testing.T) {
	for timeout, want := range map[int]string{0: "within 30s", 300: "within 300s"} {
		if got := askModeHint(&proxy.FilterConfig{AskTimeout: timeout}); !strings.Contains(got, want) {
			t.Errorf("ask_timeout %d: hint = %q, want %q", timeout, got, want)
		}
	}
}

func TestBuildAskSession(t *testing.T) {
	const root = "/state/sandboxes/proj-0a1b2c3d"

	tests := []struct {
		name     string
		session  string
		pane     string
		wantName string
	}{
		{name: "resolved name", session: "proj-2", wantName: "proj-2"},
		{name: "store unavailable falls back to the sandbox directory", session: "", wantName: "proj-0a1b2c3d"},
		{name: "pane from the host environment", session: "proj", pane: "w1F:p1C", wantName: "proj"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HERDR_PANE_ID", tt.pane)

			got := buildAskSession(tt.session, root, "/work/proj")
			want := proxy.AskSession{
				ID:      "proj-0a1b2c3d:" + strconv.Itoa(os.Getpid()),
				Name:    tt.wantName,
				Project: "/work/proj",
				PID:     os.Getpid(),
				Pane:    tt.pane,
			}
			if got != want {
				t.Errorf("buildAskSession = %+v, want %+v", got, want)
			}
		})
	}
}
