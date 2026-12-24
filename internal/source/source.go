// Package source resolves string values from pluggable sources:
// a literal value, a host environment variable, a file on disk, or the output of
// a host command. Used by proxy credential injection, redaction rules, OTLP
// headers and sandbox environment variables.
package source

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Source describes where a value comes from. When multiple fields are set,
// priority is Value > Env > File. Command cannot be combined with the others.
type Source struct {
	Value string // static value
	Env   string // host env var name
	File  string // file path (supports ~ expansion, whitespace trimmed)
	// Command is the argv of a host program that prints the value. It runs only
	// through ResolveOnHost, and never comes from a project config.
	Command []string
}

// IsZero reports whether no source field is populated. An empty Command list
// counts as populated, so it is rejected instead of read as "no source".
func (s *Source) IsZero() bool {
	return s == nil || (s.Value == "" && s.Env == "" && s.File == "" && s.Command == nil)
}

// Resolve returns the value from the first non-empty field in priority
// order: Value, Env, File. A nil receiver returns ("", nil).
//
// When Env is set, Resolve returns os.Getenv — unset and set-to-empty
// both produce "". Callers that need to distinguish the two must use
// os.LookupEnv directly before calling Resolve.
//
// When File is set and the file cannot be read, Resolve returns a
// wrapped error. Missing env vars are not an error.
//
// A Command is an error here: a caller that did not run it must not read it as
// an empty value.
func (s *Source) Resolve() (string, error) {
	if s == nil {
		return "", nil
	}
	if s.Command != nil {
		return "", errors.New("command source was not run")
	}
	if s.Value != "" {
		return s.Value, nil
	}
	if s.Env != "" {
		return os.Getenv(s.Env), nil
	}
	if s.File != "" {
		path := ExpandHome(s.File)
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read source file %q: %w", s.File, err)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return "", nil
}

// ExpandHome expands a leading ~ to the user's home directory.
func ExpandHome(path string) string {
	if path == "" || path[0] != '~' {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if len(path) == 1 {
		return home
	}
	if path[1] != '/' {
		return path
	}
	return filepath.Join(home, path[2:])
}
