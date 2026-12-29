package proxy

import (
	"encoding/json"
	"testing"

	"devsandbox/internal/config"
)

func TestLegacyAskSocketPath(t *testing.T) {
	path := LegacyAskSocketPath("/tmp/sandbox-test")
	expected := "/tmp/sandbox-test/logs/proxy/.ask/ask.sock"
	if path != expected {
		t.Errorf("LegacyAskSocketPath = %q, want %q", path, expected)
	}
}

func TestAskSessionSocketPath(t *testing.T) {
	path := AskSessionSocketPath("/tmp/sandbox-test", 4242)
	expected := "/tmp/sandbox-test/logs/proxy/.ask/4242.sock"
	if path != expected {
		t.Errorf("AskSessionSocketPath = %q, want %q", path, expected)
	}
}

func TestAskSocketDir(t *testing.T) {
	dir := AskSocketDir("/tmp/sandbox-test")
	expected := "/tmp/sandbox-test/logs/proxy/.ask"
	if dir != expected {
		t.Errorf("AskSocketDir = %q, want %q", dir, expected)
	}
}

// TestGetMaxLogBodyBytes covers the three answers the accessor gives, including
// the nil-field default every default-configured launch runs on.
func TestGetMaxLogBodyBytes(t *testing.T) {
	explicit := func(n int) *Config {
		c := &Config{}
		c.MaxLogBodyBytes = &n
		return c
	}

	tests := []struct {
		name string
		cfg  *Config
		want int
	}{
		{"nil receiver", nil, config.DefaultMaxLogBodyBytes},
		{"unset field", &Config{}, config.DefaultMaxLogBodyBytes},
		{"explicit zero opts out", explicit(0), 0},
		{"explicit value", explicit(4096), 4096},
		{"negative clamps to zero", explicit(-1), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.GetMaxLogBodyBytes(); got != tt.want {
				t.Errorf("GetMaxLogBodyBytes() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestAskSession_JSON(t *testing.T) {
	tests := []struct {
		name    string
		session AskSession
		want    string
	}{
		{
			name:    "all fields",
			session: AskSession{ID: "proj-0a1b2c3d:42", Name: "proj", Project: "/work/proj", PID: 42, Pane: "w1F:p1C"},
			want:    `{"id":"proj-0a1b2c3d:42","name":"proj","project":"/work/proj","pid":42,"pane":"w1F:p1C"}`,
		},
		{
			name:    "pane omitted when empty",
			session: AskSession{ID: "proj-0a1b2c3d:42", Name: "proj", Project: "/work/proj", PID: 42},
			want:    `{"id":"proj-0a1b2c3d:42","name":"proj","project":"/work/proj","pid":42}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.session)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("json = %s, want %s", got, tt.want)
			}
		})
	}
}
