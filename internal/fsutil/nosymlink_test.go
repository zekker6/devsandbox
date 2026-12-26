package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMkdirAllNoSymlink(t *testing.T) {
	tests := []struct {
		name    string
		rel     string
		prepare func(t *testing.T, base, outside string)
		wantErr bool
	}{
		{name: "creates nested directories", rel: "a/b/c"},
		{
			name: "accepts existing directories",
			rel:  "a/b",
			prepare: func(t *testing.T, base, _ string) {
				mustMkdirAll(t, filepath.Join(base, "a", "b"))
			},
		},
		{
			name: "refuses a symlink at an intermediate component",
			rel:  "a/b",
			prepare: func(t *testing.T, base, outside string) {
				mustSymlink(t, outside, filepath.Join(base, "a"))
			},
			wantErr: true,
		},
		{
			name: "refuses a symlink at the last component",
			rel:  "a/b",
			prepare: func(t *testing.T, base, outside string) {
				mustMkdirAll(t, filepath.Join(base, "a"))
				mustSymlink(t, outside, filepath.Join(base, "a", "b"))
			},
			wantErr: true,
		},
		{
			name: "refuses a file",
			rel:  "a/b",
			prepare: func(t *testing.T, base, _ string) {
				if err := os.WriteFile(filepath.Join(base, "a"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
		{name: "refuses a path that leaves the base", rel: "../x", wantErr: true},
		{name: "refuses an absolute path", rel: "/x", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := filepath.Join(t.TempDir(), "base")
			outside := t.TempDir()
			mustMkdirAll(t, base)
			if tt.prepare != nil {
				tt.prepare(t, base, outside)
			}

			err := MkdirAllNoSymlink(base, tt.rel, 0o755)
			if (err != nil) != tt.wantErr {
				t.Fatalf("MkdirAllNoSymlink error = %v, wantErr %v", err, tt.wantErr)
			}
			if entries, readErr := os.ReadDir(outside); readErr != nil || len(entries) != 0 {
				t.Errorf("directory outside the base was written: %v %v", entries, readErr)
			}
			if tt.wantErr {
				return
			}
			if fi, err := os.Lstat(filepath.Join(base, tt.rel)); err != nil || !fi.IsDir() {
				t.Errorf("%s was not created as a directory: %v", tt.rel, err)
			}
		})
	}
}

func TestMkdirAllNoSymlink_CreatesMissingBase(t *testing.T) {
	base := filepath.Join(t.TempDir(), "missing", "base")
	if err := MkdirAllNoSymlink(base, "a", 0o755); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(base, "a")); err != nil || !fi.IsDir() {
		t.Errorf("directory was not created: %v", err)
	}
}

func TestDirNoSymlink(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, base, outside string)
		want    bool
		wantErr bool
	}{
		{name: "missing", want: false},
		{
			name: "directory",
			prepare: func(t *testing.T, base, _ string) {
				mustMkdirAll(t, filepath.Join(base, "a", "b"))
			},
			want: true,
		},
		{
			name: "symlink to a directory at the last component",
			prepare: func(t *testing.T, base, outside string) {
				mustMkdirAll(t, filepath.Join(base, "a"))
				mustSymlink(t, outside, filepath.Join(base, "a", "b"))
			},
			wantErr: true,
		},
		{
			name: "symlink at an intermediate component",
			prepare: func(t *testing.T, base, outside string) {
				mustMkdirAll(t, filepath.Join(outside, "b"))
				mustSymlink(t, outside, filepath.Join(base, "a"))
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			outside := t.TempDir()
			if tt.prepare != nil {
				tt.prepare(t, base, outside)
			}
			got, err := DirNoSymlink(base, "a/b")
			if (err != nil) != tt.wantErr {
				t.Fatalf("DirNoSymlink error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("DirNoSymlink = %v, want %v", got, tt.want)
			}
		})
	}
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}
