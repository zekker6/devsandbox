package config

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"

	"devsandbox/internal/source"
)

// ResolveSandboxEnvironment turns the declarative env source map into flat
// name→value maps suitable for passing to the sandbox. Returns an error if any
// source-resolution fails (e.g. unreadable file). Entries whose source is an
// unset host env var are silently skipped to match env_passthrough semantics.
//
// Values that came from a command are returned in secret, so the backends can
// keep them off command lines that other local users can read.
//
// untrustedRoots are the host directories sandboxed code can write; a command
// must not run a program from them.
func ResolveSandboxEnvironment(ctx context.Context, env map[string]source.Source, untrustedRoots []string) (plain, secret map[string]string, err error) {
	if len(env) == 0 {
		return nil, nil, nil
	}
	plain = make(map[string]string, len(env))
	secret = make(map[string]string)
	for _, name := range slices.Sorted(maps.Keys(env)) {
		src := env[name]
		// Skip env-sourced vars when the host var is unset.
		if src.Value == "" && src.File == "" && src.Env != "" && src.Command == nil {
			if _, ok := os.LookupEnv(src.Env); !ok {
				continue
			}
		}
		val, err := src.ResolveOnHost(ctx, untrustedRoots)
		if err != nil {
			return nil, nil, fmt.Errorf("sandbox.environment[%q]: %w", name, err)
		}
		if src.Command != nil {
			secret[name] = val
			continue
		}
		plain[name] = val
	}
	return plain, secret, nil
}

// RunHeaderCommands returns receivers with every header source that names a
// command replaced by the value it printed, so the logging package never has to
// run one.
func RunHeaderCommands(ctx context.Context, receivers []ReceiverConfig, untrustedRoots []string) ([]ReceiverConfig, error) {
	out := slices.Clone(receivers)
	for i := range out {
		out[i].HeaderSources = maps.Clone(out[i].HeaderSources)
		for _, name := range slices.Sorted(maps.Keys(out[i].HeaderSources)) {
			src := out[i].HeaderSources[name]
			if src.Command == nil {
				continue
			}
			val, err := src.ResolveHeaderOnHost(ctx, untrustedRoots)
			if err != nil {
				return nil, fmt.Errorf("logging.receivers[%d].header_sources[%q]: %w", i, name, err)
			}
			out[i].HeaderSources[name] = source.Source{Value: val}
		}
	}
	return out, nil
}
