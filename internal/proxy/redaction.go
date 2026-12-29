package proxy

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"devsandbox/internal/notice"
	"devsandbox/internal/sandbox"
	"devsandbox/internal/source"
)

// RedactionEngine scans outgoing requests for secrets.
type RedactionEngine struct {
	config        *RedactionConfig
	compiledRules []compiledRedactionRule

	// maxScanBytes and scanTimeout bound the body ReadScanBody buffers. Both
	// are fields rather than constants so tests can drive the limits without
	// moving megabytes or waiting out the real deadline.
	maxScanBytes int
	scanTimeout  time.Duration
}

type compiledRedactionRule struct {
	rule          RedactionRule
	name          string
	action        RedactionAction
	resolvedValue string         // for source-based rules
	compiledRegex *regexp.Regexp // for pattern-based rules
}

// NewRedactionEngine creates a new redaction engine.
// projectDir is used to resolve env_file_key sources from .env files.
// Rules with unresolvable sources cause a startup error (fail closed).
func NewRedactionEngine(cfg *RedactionConfig, projectDir string) (*RedactionEngine, error) {
	if cfg == nil {
		cfg = &RedactionConfig{}
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid redaction config: %w", err)
	}

	engine := &RedactionEngine{
		config:       cfg,
		maxScanBytes: cfg.GetMaxScanBytes(),
		scanTimeout:  defaultRedactionScanTimeout,
	}

	// Pre-resolve env file values if any rule uses env_file_key
	envFileValues := resolveEnvFileValues(cfg.Rules, projectDir)

	for i, rule := range cfg.Rules {
		name := rule.GetName(i)
		action := rule.GetAction(cfg.GetDefaultAction())

		if rule.Pattern != "" {
			re, err := regexp.Compile(rule.Pattern)
			if err != nil {
				return nil, fmt.Errorf("rule %q: invalid regex: %w", name, err)
			}
			engine.compiledRules = append(engine.compiledRules, compiledRedactionRule{
				rule:          rule,
				name:          name,
				action:        action,
				compiledRegex: re,
			})
			continue
		}

		// Source-based rule: resolve value
		resolved := resolveSource(rule.Source, envFileValues)
		if resolved == "" {
			return nil, fmt.Errorf("redaction rule %q: could not resolve secret value from source", name)
		}

		engine.compiledRules = append(engine.compiledRules, compiledRedactionRule{
			rule:          rule,
			name:          name,
			action:        action,
			resolvedValue: resolved,
		})
	}

	return engine, nil
}

// IsEnabled returns true if the redaction engine is active.
func (e *RedactionEngine) IsEnabled() bool {
	return e.config.IsEnabled() && len(e.compiledRules) > 0
}

// defaultRedactionScanTimeout bounds how long the redaction scan waits for a
// request body. Unlike the log capture's deadline, passing this one cannot
// release the request: the scan has no decision without the whole body, so the
// request is blocked instead. The client is inside the sandbox and reaches the
// proxy over loopback, so the only thing this refuses is a body the sandbox
// itself is withholding.
const defaultRedactionScanTimeout = 30 * time.Second

// ErrRedactionBodyTooLarge reports a request body past the redaction scan
// limit. It is a denial, not a degradation: forwarding on a prefix scan would
// let a secret past the limit through a proxy the user configured to stop it.
var ErrRedactionBodyTooLarge = errors.New("request body exceeds the redaction scan limit")

// ErrRedactionBodyTimeout reports a request body that stopped arriving before
// the scan could complete.
var ErrRedactionBodyTimeout = errors.New("timed out reading the request body for the redaction scan")

// ReadScanBody buffers the request body the scan needs, bounded in both bytes
// and time, and leaves req.Body replaying what it read so the request stays
// forwardable.
//
// It replaces an io.ReadAll: that read is unbounded, and the body it reads is
// the request logger's replay reader, which waits on the capture before
// yielding anything. A sandboxed client could hold a handler goroutine
// indefinitely or grow host memory by the size of a body it chose - and the
// proxy runs outside the sandbox's resource limits, so nothing else caps it.
func (e *RedactionEngine) ReadScanBody(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, nil
	}

	limit := e.maxScanBytes
	type result struct {
		body []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// limit+1 tells a body that exactly fills the limit from one that
		// exceeds it.
		body, err := io.ReadAll(io.LimitReader(req.Body, int64(limit)+1))
		done <- result{body: body, err: err}
	}()

	timer := time.NewTimer(e.scanTimeout)
	defer timer.Stop()

	// Leaving early abandons the read goroutine but does not leak it: net/http
	// closes the request body once the handler returns the denial, which ends
	// the read.
	select {
	case r := <-done:
		if r.err != nil {
			return nil, r.err
		}
		if len(r.body) > limit {
			return nil, fmt.Errorf("%w of %d bytes", ErrRedactionBodyTooLarge, limit)
		}
		req.Body = io.NopCloser(bytes.NewReader(r.body))
		return r.body, nil
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-timer.C:
		return nil, fmt.Errorf("%w after %s", ErrRedactionBodyTimeout, e.scanTimeout)
	}
}

// MatchesValue checks if any compiled redaction rule would match the given value.
// For source-based rules: checks if the value contains the rule's resolved secret,
// which means the redaction rule's matchTarget would fire on this value in a request.
// For pattern-based rules: tests the compiled regex against the value.
// Returns a list of matching rule names. Empty slice means no conflict.
func (e *RedactionEngine) MatchesValue(value string) []string {
	if value == "" {
		return nil
	}

	var names []string
	for _, cr := range e.compiledRules {
		if cr.compiledRegex != nil {
			if cr.compiledRegex.MatchString(value) {
				names = append(names, cr.name)
			}
		} else if cr.resolvedValue != "" {
			if strings.Contains(value, cr.resolvedValue) {
				names = append(names, cr.name)
			}
		}
	}
	return names
}

// redactionReadBlockReason names why the scan refused a request, so the sandbox
// sees which bound it hit - and, for the size bound, the key that raises it.
func redactionReadBlockReason(err error) string {
	switch {
	case errors.Is(err, ErrRedactionBodyTooLarge):
		return fmt.Sprintf("request blocked: %v; raise proxy.redaction.max_scan_bytes to scan bodies this large", err)
	case errors.Is(err, ErrRedactionBodyTimeout):
		return fmt.Sprintf("request blocked: %v", err)
	}
	return "failed to read request body for redaction scan"
}

// Scan checks a request for secrets and returns the result.
func (e *RedactionEngine) Scan(req *http.Request, body []byte) *RedactionResult {
	result := &RedactionResult{}
	urlStr := req.URL.String()

	// Defer string(body) until needed — avoids allocation when body is empty
	var bodyStr string
	if len(body) > 0 {
		bodyStr = string(body)
	}

	for i, cr := range e.compiledRules {
		// Scan URL
		if e.matchTarget(cr, urlStr) {
			result.Matches = append(result.Matches, RedactionMatch{
				RuleName: cr.name,
				Location: "url",
				Action:   cr.action,
				rule:     i,
			})
		}

		// Scan headers
		for headerName, values := range req.Header {
			for _, v := range values {
				if e.matchTarget(cr, v) {
					result.Matches = append(result.Matches, RedactionMatch{
						RuleName: cr.name,
						Location: fmt.Sprintf("header:%s", headerName),
						Action:   cr.action,
						rule:     i,
					})
					break // one match per header name is enough
				}
			}
		}

		// Scan body
		if bodyStr != "" && e.matchTarget(cr, bodyStr) {
			result.Matches = append(result.Matches, RedactionMatch{
				RuleName: cr.name,
				Location: "body",
				Action:   cr.action,
				rule:     i,
			})
		}
	}

	if len(result.Matches) == 0 {
		return result
	}

	result.Matched = true
	result.Action = highestSeverityAction(result.Matches)

	// Build redacted content for redact and block actions.
	// Block also needs redacted values to prevent secret leakage in logs.
	// When the overall action is block or redact, ALL matched secrets are redacted —
	// including those from log-only rules — because the log entry must not contain
	// any detected secret regardless of per-rule action.
	if result.Action == RedactionActionRedact || result.Action == RedactionActionBlock {
		var redactIndices []int
		for _, m := range result.Matches {
			redactIndices = append(redactIndices, m.rule)
		}
		result.URL = e.redactStringFiltered(urlStr, redactIndices)
		result.Path = e.redactPath(urlStr, result.URL, redactIndices)
		result.Headers = e.redactHeadersFiltered(req.Header, redactIndices)
		result.Body = []byte(e.redactStringFiltered(bodyStr, redactIndices))
	}

	return result
}

// matchTarget checks if a compiled rule matches the given string.
func (e *RedactionEngine) matchTarget(cr compiledRedactionRule, target string) bool {
	if cr.compiledRegex != nil {
		return cr.compiledRegex.MatchString(target)
	}
	return strings.Contains(target, cr.resolvedValue)
}

// redactStringFiltered replaces secret values only for rules at the given indices.
func (e *RedactionEngine) redactStringFiltered(s string, indices []int) string {
	for _, i := range indices {
		cr := e.compiledRules[i]
		placeholder := fmt.Sprintf("[REDACTED:%s]", cr.name)
		if cr.compiledRegex != nil {
			s = cr.compiledRegex.ReplaceAllString(s, placeholder)
		} else if cr.resolvedValue != "" {
			s = strings.ReplaceAll(s, cr.resolvedValue, placeholder)
		}
	}
	return s
}

// redactPath returns the redacted path of urlStr, whose whole redacted form is
// redactedURL. It redacts the part before the query on its own: a rule can also
// replace the "?", and the rest of the query would then read as path. When a
// match runs across the end of the path, or a placeholder in the host makes a
// URL that does not parse, there is no path to show.
func (e *RedactionEngine) redactPath(urlStr, redactedURL string, indices []int) string {
	end := strings.IndexAny(urlStr, "?#")
	if end < 0 {
		end = len(urlStr)
	}
	beforeQuery := e.redactStringFiltered(urlStr[:end], indices)
	if beforeQuery+e.redactStringFiltered(urlStr[end:], indices) != redactedURL {
		return "[REDACTED]"
	}
	parsed, err := url.Parse(beforeQuery)
	if err != nil {
		return "[REDACTED]"
	}
	return parsed.Path
}

// redactHeadersFiltered creates a copy of headers with secret values replaced for given rule indices.
func (e *RedactionEngine) redactHeadersFiltered(headers http.Header, indices []int) map[string][]string {
	if headers == nil {
		return nil
	}
	redacted := make(map[string][]string, len(headers))
	for k, vals := range headers {
		newVals := make([]string, len(vals))
		for i, v := range vals {
			newVals[i] = e.redactStringFiltered(v, indices)
		}
		redacted[k] = newVals
	}
	return redacted
}

// actionSeverity maps redaction actions to their severity level.
// Package-level to avoid per-call allocation.
var actionSeverity = map[RedactionAction]int{
	RedactionActionLog:    0,
	RedactionActionRedact: 1,
	RedactionActionBlock:  2,
}

// highestSeverityAction returns the most severe action from matches.
// Precedence: block > redact > log.
func highestSeverityAction(matches []RedactionMatch) RedactionAction {
	highest := RedactionActionLog
	for _, m := range matches {
		if actionSeverity[m.Action] > actionSeverity[highest] {
			highest = m.Action
		}
	}
	return highest
}

// resolveSource resolves a RedactionSource to a string value.
// Priority: value > env > file > env_file_key.
func resolveSource(src *RedactionSource, envFileValues map[string]string) string {
	if src == nil {
		return ""
	}
	if src.Value != "" {
		return src.Value
	}
	if src.Env != "" {
		return os.Getenv(src.Env)
	}
	if src.File != "" {
		path := source.ExpandHome(src.File)
		data, err := os.ReadFile(path)
		if err != nil {
			notice.Warn("failed to read redaction secret file %q: %v", src.File, err)
			return ""
		}
		return strings.TrimSpace(string(data))
	}
	if src.EnvFileKey != "" {
		return envFileValues[src.EnvFileKey]
	}
	return ""
}

// resolveEnvFileValues finds .env files in projectDir and extracts all key=value pairs.
func resolveEnvFileValues(rules []RedactionRule, projectDir string) map[string]string {
	values := make(map[string]string)
	if projectDir == "" {
		return values
	}

	// Check if any rule uses env_file_key
	needsEnvFile := false
	for _, r := range rules {
		if r.Source != nil && r.Source.EnvFileKey != "" {
			needsEnvFile = true
			break
		}
	}
	if !needsEnvFile {
		return values
	}

	envFiles := sandbox.FindEnvFiles(projectDir, 3)
	for _, path := range envFiles {
		parseEnvFile(path, values)
	}
	return values
}

// parseEnvFile reads a .env file and adds key=value pairs to the map.
func parseEnvFile(path string, values map[string]string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		// Strip surrounding quotes if present
		if len(value) >= 2 {
			if (value[0] == '"' && value[len(value)-1] == '"') ||
				(value[0] == '\'' && value[len(value)-1] == '\'') {
				value = value[1 : len(value)-1]
			}
		}
		values[key] = value
	}
}
