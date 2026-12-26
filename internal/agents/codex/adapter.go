package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/aim-cli/aim/internal/agents"
	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/merge"
	"github.com/aim-cli/aim/internal/profile"
	"github.com/aim-cli/aim/internal/usage"
	"github.com/pelletier/go-toml/v2"
)

// Compile-time assertions that Adapter implements the segregated agent interfaces.
var (
	_ agents.AgentAdapter          = (*Adapter)(nil)
	_ agents.Authenticator         = (*Adapter)(nil)
	_ agents.Diagnostician         = (*Adapter)(nil)
	_ agents.UsageProvider         = (*Adapter)(nil)
	_ agents.CachedUsageProvider   = (*Adapter)(nil)
	_ agents.AccountInfoProvider   = (*Adapter)(nil)
	_ agents.RunnableFlagsProvider = (*Adapter)(nil)
	_ agents.SessionResumer        = (*Adapter)(nil)
	_ agents.CredentialSeeder      = (*Adapter)(nil)
	_ agents.CredentialPurger      = (*Adapter)(nil)
	_ agents.FullAdapter           = (*Adapter)(nil)
)

type Adapter struct {
	agents.BaseAdapter
}

// ResumeArgs returns the command-line arguments to resume a Codex CLI session.
func (a *Adapter) ResumeArgs(sessionID string, extraArgs []string) []string {
	return append([]string{"resume", sessionID}, extraArgs...)
}

func (a *Adapter) GetAccountInfo(profileDir string) (email, authMethod, projectID string) {
	acc := profile.GetProfileAccountInfoForAgent(profileDir, a.Name())
	return acc.Email, acc.AuthMethod, acc.ProjectID
}

func NewAdapter() *Adapter {
	return &Adapter{
		BaseAdapter: agents.NewBaseAdapter("codex", "Codex CLI", "codex", []string{"codex-cli", "openai-codex"}),
	}
}

func (a *Adapter) TokenPath(profileDir string) string {
	return filepath.Join(profileDir, ".codex", "auth.json")
}

func (a *Adapter) HasCredentials(profileDir string) bool {
	p := a.TokenPath(profileDir)
	fi, err := os.Stat(p)
	if err == nil && !fi.IsDir() && fi.Size() > 0 {
		logger.Debug("[codex] HasCredentials: true (auth.json at %s)", p)
		return true
	}
	logger.Debug("[codex] HasCredentials: false (no auth.json at %s)", p)
	return false
}

// SeedCredentials implements agents.CredentialSeeder for explicit one-time host credential import.
func (a *Adapter) SeedCredentials(_ context.Context, profileName, profileDir string) error {
	if profile.IsAgentLoggedOut(profileDir, a.Name()) {
		return fmt.Errorf("profile %q is explicitly logged out", profileName)
	}
	if a.SeedDefaultCredentials(profileName, profileDir) {
		return nil
	}
	return fmt.Errorf("no host credentials seeded for %q", profileName)
}

// PurgeCredentials implements agents.CredentialPurger scoped to external OS credential stores.
// Isolated Codex profiles store auth in $CODEX_HOME/auth.json via cli_auth_credentials_store="file".
func (a *Adapter) PurgeCredentials(_ context.Context, _, _ string) error {
	return nil
}

// SeedDefaultCredentials seeds host ~/.codex/auth.json into profile directory for eligible primary profiles.
// It never overwrites existing profile credentials and never re-seeds an explicitly logged-out profile.
func (a *Adapter) SeedDefaultCredentials(profileName, profileDir string) bool {
	if !profile.ShouldSeedCredentials(profileName) {
		return false
	}
	if profile.IsAgentLoggedOut(profileDir, a.Name()) {
		return false
	}
	destPath := a.TokenPath(profileDir)
	if existingFi, err := os.Stat(destPath); err == nil && !existingFi.IsDir() && existingFi.Size() > 0 {
		return false
	}
	realHome := config.RealHomeDir()
	hostAuthPath := filepath.Join(realHome, ".codex", "auth.json")
	fi, err := os.Stat(hostAuthPath)
	if err != nil || fi.IsDir() || fi.Size() == 0 {
		return false
	}

	profileAuthDir := filepath.Join(profileDir, ".codex")
	if err := os.MkdirAll(profileAuthDir, 0700); err != nil {
		return false
	}
	data, err := os.ReadFile(hostAuthPath)
	if err != nil || len(data) == 0 {
		return false
	}
	if err := merge.AtomicWrite(destPath, data, 0o600); err != nil {
		return false
	}
	logger.Debug("[codex] Successfully seeded credentials from %s to %s", hostAuthPath, destPath)
	return true
}

func (a *Adapter) Login(ctx context.Context, profileName, profileDir string) error {
	codexDir := filepath.Join(profileDir, ".codex")
	if err := os.MkdirAll(codexDir, 0700); err != nil {
		return err
	}
	if err := ensureCodexFileStore(codexDir); err != nil {
		return fmt.Errorf("configure codex file credential store: %w", err)
	}

	bin := a.ResolveBinary()
	cmd := exec.CommandContext(ctx, bin, "login")
	cmd.Dir = profileDir
	cmd.Env = a.BuildCleanEnv(profileName, profileDir, map[string]string{
		"CODEX_HOME": codexDir,
	})
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("codex login failed: %w", err)
	}
	_ = profile.ClearAgentLoggedOut(profileDir, a.Name())
	return nil
}

func (a *Adapter) PrepareEnv(ctx context.Context, profileName, profileDir string) (agents.LaunchEnv, error) {
	codexDir := filepath.Join(profileDir, ".codex")
	if err := os.MkdirAll(codexDir, 0700); err != nil {
		return agents.LaunchEnv{}, err
	}

	// Only seed eligible primary profiles when missing local auth and not explicitly logged out.
	if profile.ShouldSeedCredentials(profileName) && !profile.IsAgentLoggedOut(profileDir, a.Name()) {
		_ = a.SeedDefaultCredentials(profileName, profileDir)
	}

	// Copy host config.toml to profile if not present (with hook trust path rewriting),
	// and enforce cli_auth_credentials_store = "file" so Codex never writes host Keychain.
	realHome := config.RealHomeDir()
	copyHostConfig(realHome, codexDir)
	if err := ensureCodexFileStore(codexDir); err != nil {
		return agents.LaunchEnv{}, fmt.Errorf("enforce codex file credential store: %w", err)
	}

	// Probe and auto-start local sidecar proxy daemons (e.g. Caveman) if configured
	ensureSidecarDaemons(ctx, realHome, codexDir)

	// Bridge host plugins and hooks (e.g. Catalyst) into profile
	isLeased := profile.IsLeased(profileName)
	if isLeased {
		// Strictly do NOT bridge host plugins or host hooks.
		// Provision clean, isolated .codex/hooks.json for the lease guard.
		if err := agents.SetupLeasedProfileHooks("codex", profileName, profileDir); err != nil {
			logger.Debug("[codex] Failed to setup leased profile hooks: %v", err)
		}
	} else {
		bridgePluginsAndHooks(realHome, codexDir)
	}

	// Bridge host cxstatusline config into profile if statusline_global enabled
	cfg, err := config.LoadConfig()
	if err != nil {
		logger.Debug("[codex] Failed to load config in PrepareEnv: %v", err)
	}
	_ = a.SyncHostSettings(ctx, profileName, profileDir, cfg)

	bin := a.ResolveBinary()
	logger.Debug("[codex] Resolved binary: %s", bin)

	envMap := a.BaseLaunchEnv(profileName, profileDir, map[string]string{
		"CODEX_HOME": codexDir,
	})

	logger.Debug("[codex] Launch env: HOME=%s, CODEX_HOME=%s, AIM_AGENT=%s, AIM_PROFILE=%s",
		profileDir, codexDir, a.Name(), profileName)

	cwd, _ := os.Getwd()
	return agents.LaunchEnv{
		BinaryPath: bin,
		Env:        envMap,
		WorkingDir: cwd,
	}, nil
}

// deduplicateTomlTables removes duplicate table headers [foo] in TOML files while preserving
// array-of-tables [[foo]] and returning the cleaned string and count of duplicate sections removed.
func deduplicateTomlTables(content string) (string, int) {
	lines := strings.Split(content, "\n")
	seenTables := make(map[string]bool)
	var output []string
	skipping := false
	dupes := 0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		// Array of tables [[foo]] can appear multiple times in valid TOML
		isArrayTable := strings.HasPrefix(trimmed, "[[") && strings.HasSuffix(trimmed, "]]")
		// Standard table [foo] cannot appear multiple times in valid TOML
		isSingleTable := !isArrayTable && strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")

		if isSingleTable {
			tableName := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if seenTables[tableName] {
				skipping = true
				dupes++
				continue
			}
			skipping = false
			seenTables[tableName] = true
			output = append(output, line)
		} else if isArrayTable {
			skipping = false
			output = append(output, line)
		} else {
			if !skipping {
				output = append(output, line)
			}
		}
	}
	return strings.Join(output, "\n"), dupes
}

func copyHostConfig(realHome, profileCodexDir string) {
	hostConfig := filepath.Join(realHome, ".codex", "config.toml")
	destConfig := filepath.Join(profileCodexDir, "config.toml")
	hostHooksJSON := filepath.Join(realHome, ".codex", "hooks.json")
	destHooksJSON := filepath.Join(profileCodexDir, "hooks.json")

	if _, err := os.Stat(destConfig); os.IsNotExist(err) {
		if data, err := os.ReadFile(hostConfig); err == nil && len(data) > 0 {
			// Rewrite hook trust hashes keyed by host hooks.json path to the profile's hooks.json path
			rewritten := strings.ReplaceAll(string(data), hostHooksJSON, destHooksJSON)
			cleaned, _ := deduplicateTomlTables(rewritten)
			// Host servers and plugin enablement reach sessions through the
			// session merge (T4, G5): a new profile starts with none of its own.
			cleaned = string(stripTables(profileCodexDir, []byte(cleaned), "mcp_servers", "plugins"))
			if err := merge.AtomicWrite(destConfig, []byte(cleaned), 0o600); err != nil {
				logger.Warn("[codex] Failed to write %s: %v", destConfig, err)
			}
		}
	} else {
		// Migrate any existing hostHooksJSON paths and deduplicate tables
		if data, err := os.ReadFile(destConfig); err == nil {
			destStr := string(data)
			changed := false
			if strings.Contains(destStr, hostHooksJSON) {
				destStr = strings.ReplaceAll(destStr, hostHooksJSON, destHooksJSON)
				changed = true
			}
			cleaned, dupes := deduplicateTomlTables(destStr)
			if changed || dupes > 0 {
				if err := merge.AtomicWrite(destConfig, []byte(cleaned), 0o600); err != nil {
					logger.Warn("[codex] Failed to write %s: %v", destConfig, err)
				}
			}
		}
	}
}

//nolint:gosec // G101: TOML config setting name, not a credential value.
const (
	codexCredStoreKey         = "cli_auth_credentials_store"
	codexMCPOAuthCredStoreKey = "mcp_oauth_credentials_store"
)

// ensureCodexFileStore guarantees cli_auth_credentials_store = "file" and
// mcp_oauth_credentials_store = "file" in <codexDir>/config.toml so Codex CLI
// isolates auth and MCP OAuth credentials in $CODEX_HOME instead of mutating
// the shared macOS host Keychain.
func ensureCodexFileStore(codexDir string) error {
	var data []byte
	if root, err := os.OpenRoot(codexDir); err == nil {
		defer func() { _ = root.Close() }()
		b, readErr := root.ReadFile("config.toml")
		if readErr != nil && !os.IsNotExist(readErr) {
			return readErr
		}
		data = b
	} else if !os.IsNotExist(err) {
		return err
	}

	updated := data
	anyChanged := false
	for _, key := range []string{codexCredStoreKey, codexMCPOAuthCredStoreKey} {
		next, changed, err := setTopLevelTOMLString(updated, key, "file")
		if err != nil {
			return err
		}
		updated = next
		if changed {
			anyChanged = true
		}
	}
	if !anyChanged && len(data) > 0 {
		return nil
	}
	return merge.AtomicWrite(filepath.Join(codexDir, "config.toml"), updated, 0o600)
}

func setTopLevelTOMLString(data []byte, key, value string) ([]byte, bool, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return fmt.Appendf(nil, "%s = %q\n", key, value), true, nil
	}

	var parsed map[string]any
	if err := toml.Unmarshal(data, &parsed); err != nil {
		return nil, false, fmt.Errorf("parse config.toml: %w", err)
	}
	if existing, ok := parsed[key].(string); ok && existing == value {
		return data, false, nil
	}

	out := spliceTopLevelTOMLKey(string(data), key, value)
	var verify map[string]any
	if err := toml.Unmarshal([]byte(out), &verify); err != nil {
		return nil, false, fmt.Errorf("verify updated config.toml: %w", err)
	}
	return []byte(out), true, nil
}

func spliceTopLevelTOMLKey(text, key, value string) string {
	lines := strings.Split(text, "\n")
	replacement := fmt.Sprintf("%s = %q", key, value)
	firstTableIdx := len(lines)
	bracketDepth := 0

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if bracketDepth == 0 && strings.HasPrefix(trimmed, "[") {
			firstTableIdx = i
			break
		}
		if bracketDepth == 0 {
			if name, _, ok := strings.Cut(trimmed, "="); ok && strings.TrimSpace(name) == key {
				lines[i] = replacement
				return strings.Join(lines, "\n")
			}
		}
		bracketDepth = updateTOMLBracketDepth(line, bracketDepth)
	}

	if firstTableIdx < len(lines) {
		prefix := append([]string(nil), lines[:firstTableIdx]...)
		if len(prefix) == 0 || strings.TrimSpace(prefix[len(prefix)-1]) != "" {
			prefix = append(prefix, replacement, "")
		} else {
			prefix[len(prefix)-1] = replacement
			prefix = append(prefix, "")
		}
		prefix = append(prefix, lines[firstTableIdx:]...)
		return strings.Join(prefix, "\n")
	}

	return strings.TrimRight(text, "\n") + "\n" + replacement + "\n"
}

func updateTOMLBracketDepth(line string, depth int) int {
	var inSingle, inDouble, escaped bool
	for i := range len(line) {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble && c == '\\' {
			escaped = true
			continue
		}
		if !inSingle && !inDouble && c == '#' {
			return depth
		}
		inSingle, inDouble, depth = stepTOMLState(c, inSingle, inDouble, depth)
	}
	return depth
}

func stepTOMLState(c byte, inSingle, inDouble bool, depth int) (bool, bool, int) {
	switch c {
	case '\'':
		if !inDouble {
			inSingle = !inSingle
		}
	case '"':
		if !inSingle {
			inDouble = !inDouble
		}
	case '[':
		if !inSingle && !inDouble {
			depth++
		}
	case ']':
		if !inSingle && !inDouble && depth > 0 {
			depth--
		}
	}
	return inSingle, inDouble, depth
}

// stripTables removes whole top-level tables from TOML text with the merge
// package's splicing helper (via a 0600 temp file in dir). Each key is
// stripped on its own: one the splicer refuses stays in the text with a
// warning, and the keys stripped before it stay stripped. If the temp file
// cannot be used at all the text is returned unchanged, with a warning.
func stripTables(dir string, data []byte, keys ...string) []byte {
	tmp, err := os.CreateTemp(dir, ".aim-seed-*.toml")
	if err != nil {
		logger.Warn("[codex] seeding %s without %s failed: %v", dir, strings.Join(keys, ", "), err)
		return data
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		logger.Warn("[codex] seeding %s without %s failed: %v", dir, strings.Join(keys, ", "), errors.Join(werr, cerr))
		return data
	}
	for _, k := range keys {
		// A failed splice writes nothing, so the temp file keeps the last
		// successful strip.
		skipped, err := merge.WriteTOMLKey(tmp.Name(), k, merge.NewEntries(), 0o600)
		if err != nil {
			logger.Warn("[codex] seeding %s without %s failed, it is copied from the host: %v", dir, k, err)
			continue
		}
		if len(skipped) > 0 {
			logger.Warn("[codex] %s entries defined inline are copied from the host: %s", k, strings.Join(skipped, ", "))
		}
	}
	out, err := os.ReadFile(tmp.Name())
	if err != nil {
		logger.Warn("[codex] seeding %s without %s failed: %v", dir, strings.Join(keys, ", "), err)
		return data
	}
	return out
}

func ensureSidecarDaemons(ctx context.Context, realHome, profileCodexDir string) {
	cfgPath := filepath.Join(profileCodexDir, "config.toml")
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return
	}
	cfgStr := string(data)
	if !strings.Contains(cfgStr, "127.0.0.1:8787") && !strings.Contains(cfgStr, "localhost:8787") && !strings.Contains(cfgStr, "model_provider = \"caveman\"") {
		return
	}

	// 1. Probe port 8787
	var dialer net.Dialer
	dialer.Timeout = 250 * time.Millisecond
	conn, err := dialer.DialContext(ctx, "tcp", "127.0.0.1:8787")
	if err == nil {
		conn.Close()
		return
	}

	// 2. Port is unreachable; locate caveman-proxy binary
	bin := filepath.Join(realHome, ".caveman", "bin", "caveman-proxy")
	if _, err := os.Stat(bin); err != nil {
		if path, err := exec.LookPath("caveman-proxy"); err == nil {
			bin = path
		} else {
			logger.Debug("[codex] caveman-proxy binary not found, cannot auto-start")
			return
		}
	}

	logger.Debug("[codex] Caveman proxy on 127.0.0.1:8787 is not reachable. Auto-starting %s...", bin)
	cmd := exec.Command(bin)
	cmd.Dir = realHome
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	if err := cmd.Start(); err != nil {
		logger.Debug("[codex] Failed to start caveman-proxy daemon: %v", err)
		return
	}

	// Wait up to 1.5s for the proxy to start listening
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			logger.Debug("[codex] context cancelled while waiting for caveman-proxy: %v", ctx.Err())
			return
		case <-time.After(100 * time.Millisecond):
		}
		dialer.Timeout = 150 * time.Millisecond
		conn, err := dialer.DialContext(ctx, "tcp", "127.0.0.1:8787")
		if err == nil {
			conn.Close()
			logger.Debug("[codex] caveman-proxy auto-started and listening on 127.0.0.1:8787")
			return
		}
	}
	logger.Debug("[codex] caveman-proxy did not become ready within timeout")
}

func bridgePluginsAndHooks(realHome, profileCodexDir string) {
	profileName := filepath.Base(filepath.Dir(profileCodexDir))
	if profile.IsLeased(profileName) {
		return
	}

	hostPlugins := filepath.Join(realHome, ".codex", "plugins")
	destPlugins := filepath.Join(profileCodexDir, "plugins")
	if fi, err := os.Stat(hostPlugins); err == nil && fi.IsDir() {
		if _, err := os.Lstat(destPlugins); os.IsNotExist(err) {
			_ = os.Symlink(hostPlugins, destPlugins)
		}
	}

	hostHooksDir := filepath.Join(realHome, ".codex", "hooks")
	destHooksDir := filepath.Join(profileCodexDir, "hooks")
	if fi, err := os.Stat(hostHooksDir); err == nil && fi.IsDir() {
		if _, err := os.Lstat(destHooksDir); os.IsNotExist(err) {
			_ = os.Symlink(hostHooksDir, destHooksDir)
		}
	}

	hostHooksJSON := filepath.Join(realHome, ".codex", "hooks.json")
	destHooksJSON := filepath.Join(profileCodexDir, "hooks.json")
	if fi, err := os.Stat(hostHooksJSON); err == nil && !fi.IsDir() {
		if _, err := os.Lstat(destHooksJSON); os.IsNotExist(err) {
			_ = os.Symlink(hostHooksJSON, destHooksJSON)
		}
	}
}

// SyncHostSettings synchronizes host cxstatusline configuration into the profile sandbox
// unless statusline_global is disabled for the profile in config.
func (a *Adapter) SyncHostSettings(ctx context.Context, profileName, profileDir string, cfg *config.Config) error {
	destConfig := filepath.Join(profileDir, ".config", "cxstatusline")
	if cfg != nil && !cfg.StatuslineGlobalEnabled(profileName) {
		if fi, err := os.Lstat(destConfig); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(destConfig); err != nil {
				logger.Debug("[codex] Failed to remove cxstatusline symlink: %v", err)
			}
		}
		return nil
	}

	realHome := config.RealHomeDir()
	bridgeCxStatusline(realHome, profileDir)
	return nil
}

func bridgeCxStatusline(realHome, profileDir string) {
	hostConfig := filepath.Join(realHome, ".config", "cxstatusline")
	destConfig := filepath.Join(profileDir, ".config", "cxstatusline")
	if fi, err := os.Stat(hostConfig); err == nil && fi.IsDir() {
		lfi, err := os.Lstat(destConfig)
		if os.IsNotExist(err) {
			_ = os.MkdirAll(filepath.Dir(destConfig), 0o700)
			_ = os.Symlink(hostConfig, destConfig)
		} else if err == nil && lfi.IsDir() && (lfi.Mode()&os.ModeSymlink == 0) {
			// If destConfig exists as a non-symlink directory, check if it only has an auto-generated settings.json or is empty.
			// In that case, replace it with a symlink to hostConfig so custom statusline settings are shared.
			entries, readErr := os.ReadDir(destConfig)
			if readErr == nil && (len(entries) == 0 || (len(entries) == 1 && entries[0].Name() == "settings.json")) {
				_ = os.RemoveAll(destConfig)
				_ = os.Symlink(hostConfig, destConfig)
			}
		}
	}
}

func (a *Adapter) Doctor(ctx context.Context, profileName, profileDir string) []agents.DiagnosticResult {
	var results []agents.DiagnosticResult

	// 1. Binary Check
	bin := a.ResolveBinary()
	if path, err := exec.LookPath(bin); err == nil {
		verCmd := exec.CommandContext(ctx, path, "--version")
		out, err := verCmd.Output()
		verStr := strings.TrimSpace(string(out))
		if err == nil && verStr != "" {
			results = append(results, agents.DiagnosticResult{
				Category: "Binary",
				Status:   "OK",
				Message:  fmt.Sprintf("Codex installed (%s at %s)", verStr, path),
			})
		} else {
			results = append(results, agents.DiagnosticResult{
				Category: "Binary",
				Status:   "OK",
				Message:  fmt.Sprintf("Codex installed (%s)", path),
			})
		}
	} else {
		results = append(results, agents.DiagnosticResult{
			Category: "Binary",
			Status:   "FAIL",
			Message:  "Codex binary not found in PATH or ~/.local/bin/codex",
		})
	}

	// 2. Credentials Check
	tokenPath := a.TokenPath(profileDir)
	if a.HasCredentials(profileDir) {
		accInfo := profile.GetProfileAccountInfoForAgent(profileDir, a.Name())
		msg := "Active credentials"
		if accInfo.Email != "" {
			msg = fmt.Sprintf("Active credentials (%s", accInfo.Email)
			if accInfo.AuthMethod != "" {
				msg += fmt.Sprintf(", %s", accInfo.AuthMethod)
			}
			msg += ")"
		}
		results = append(results, agents.DiagnosticResult{
			Category: "Auth",
			Status:   "OK",
			Message:  msg,
		})
	} else {
		results = append(results, agents.DiagnosticResult{
			Category: "Auth",
			Status:   "WARN",
			Message:  fmt.Sprintf("No credentials found at %s (run 'aim login codex %s')", tokenPath, profileName),
		})
	}

	// 3. Environment & Storage Check
	codexDir := filepath.Join(profileDir, ".codex")
	if fi, err := os.Stat(codexDir); err == nil && fi.IsDir() {
		results = append(results, agents.DiagnosticResult{
			Category: "Storage",
			Status:   "OK",
			Message:  fmt.Sprintf("Isolated CODEX_HOME directory (%s)", codexDir),
		})
	} else {
		results = append(results, agents.DiagnosticResult{
			Category: "Storage",
			Status:   "WARN",
			Message:  fmt.Sprintf("CODEX_HOME directory not yet created (%s)", codexDir),
		})
	}

	// 4. Sidecar Check (Caveman / local proxy if configured)
	cfgPath := filepath.Join(codexDir, "config.toml")
	if cfgData, err := os.ReadFile(cfgPath); err == nil {
		cfgStr := string(cfgData)
		if strings.Contains(cfgStr, "127.0.0.1:8787") || strings.Contains(cfgStr, "localhost:8787") || strings.Contains(cfgStr, "model_provider = \"caveman\"") {
			conn, err := (&net.Dialer{Timeout: 250 * time.Millisecond}).DialContext(ctx, "tcp", "127.0.0.1:8787")
			if err == nil {
				conn.Close()
				results = append(results, agents.DiagnosticResult{
					Category: "Sidecar",
					Status:   "OK",
					Message:  "Caveman proxy listening on 127.0.0.1:8787",
				})
			} else {
				results = append(results, agents.DiagnosticResult{
					Category: "Sidecar",
					Status:   "WARN",
					Message:  "Caveman proxy on 127.0.0.1:8787 unreachable (will auto-start on run)",
				})
			}
		}

		// 5. Hooks Trust Check (strictly read-only inspection)
		realHome := config.RealHomeDir()
		hostHooksJSON := filepath.Join(realHome, ".codex", "hooks.json")
		if strings.Contains(cfgStr, hostHooksJSON) {
			results = append(results, agents.DiagnosticResult{
				Category: "Hooks",
				Status:   "WARN",
				Message:  "Host hook trust paths detected in config.toml; run aim sync to isolate",
			})
		}

		// 6. TOML Integrity Check (Deduplication, strictly read-only inspection)
		if _, dupes := deduplicateTomlTables(cfgStr); dupes > 0 {
			results = append(results, agents.DiagnosticResult{
				Category: "Config",
				Status:   "WARN",
				Message:  fmt.Sprintf("Found %d duplicate table key(s) in config.toml; run aim sync to repair", dupes),
			})
		}
	}

	return results
}

type codexRateLimitWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowMinutes int     `json:"window_minutes"`
	ResetsAt      int64   `json:"resets_at"`
}

type codexCredits struct {
	HasCredits bool   `json:"has_credits"`
	Unlimited  bool   `json:"unlimited"`
	Balance    string `json:"balance"`
}

type codexRateLimits struct {
	LimitID   string                `json:"limit_id"`
	LimitName string                `json:"limit_name"`
	Primary   *codexRateLimitWindow `json:"primary"`
	Secondary *codexRateLimitWindow `json:"secondary"`
	Credits   *codexCredits         `json:"credits"`
}

type codexSessionEvent struct {
	Type    string `json:"type"`
	Payload struct {
		Type       string           `json:"type"`
		RateLimits *codexRateLimits `json:"rate_limits"`
	} `json:"payload"`
	RateLimits      *codexRateLimits `json:"rate_limits"`
	RateLimitsCamel *codexRateLimits `json:"rateLimits"`
}

// GetCachedUsage extracts cached quota and rate-limit telemetry from local Codex session files on disk.
func (a *Adapter) GetCachedUsage(ctx context.Context, profileName, profileDir string) (*usage.Report, error) {
	rep, err := a.GetUsage(ctx, profileName, profileDir)
	if err == nil && rep != nil {
		rep.FromCache = true
	}
	return rep, err
}

func (a *Adapter) GetUsage(ctx context.Context, profileName, profileDir string) (*usage.Report, error) {
	if !a.HasCredentials(profileDir) {
		return &usage.Report{
			Agent:     a.Name(),
			Profile:   profileName,
			Status:    usage.StatusUnknown,
			FetchedAt: time.Now(),
			Error:     "no credentials",
		}, nil
	}

	accInfo := profile.GetProfileAccountInfoForAgent(profileDir, a.Name())
	summary := "Active credentials"
	if accInfo.AuthMethod != "" {
		summary = accInfo.AuthMethod
	}

	rateLimitsList := getAllLatestCodexRateLimits(profileName, profileDir)
	var windows []usage.LimitWindow
	var credits string

	for _, rl := range rateLimitsList {
		if rl == nil {
			continue
		}

		cat := "Codex"
		if rl.LimitName != "" {
			cat = rl.LimitName
		} else if rl.LimitID != "" && rl.LimitID != "codex" {
			cat = rl.LimitID
		}

		makeWindow := func(w *codexRateLimitWindow, defaultName string) *usage.LimitWindow {
			if w == nil {
				return nil
			}
			var resetsAt time.Time
			var resetsIn time.Duration
			if w.ResetsAt > 0 {
				resetsAt = time.Unix(w.ResetsAt, 0)
				resetsIn = time.Until(resetsAt)
				if resetsIn < 0 {
					resetsIn = 0
				}
			}
			remaining := int(math.Round(100.0 - w.UsedPercent))
			if remaining < 0 {
				remaining = 0
			} else if remaining > 100 {
				remaining = 100
			}
			if !resetsAt.IsZero() && time.Now().After(resetsAt) {
				remaining = 100
				resetsIn = 0
			}

			name := defaultName
			if w.WindowMinutes > 0 {
				wm := formatWindowMinutes(w.WindowMinutes)
				if strings.Contains(strings.ToLower(wm), "5h") || strings.Contains(strings.ToLower(wm), "hour") {
					name = "5h Limit"
				} else if strings.Contains(strings.ToLower(wm), "week") || strings.Contains(strings.ToLower(wm), "7d") {
					name = "Weekly Limit"
				} else {
					name = fmt.Sprintf("%s Limit", wm)
				}
			}

			return &usage.LimitWindow{
				Category:     cat,
				Name:         name,
				RemainingPct: remaining,
				ResetsAt:     resetsAt,
				ResetsIn:     resetsIn,
			}
		}

		seenNames := make(map[string]bool)
		addWin := func(w *codexRateLimitWindow, defaultName string) {
			if win := makeWindow(w, defaultName); win != nil {
				if !seenNames[win.Name] {
					seenNames[win.Name] = true
					windows = append(windows, *win)
				}
			}
		}

		if rl.Primary != nil {
			defaultName := "5h Limit"
			if rl.Primary.WindowMinutes >= 10080 {
				defaultName = "Weekly Limit"
			}
			addWin(rl.Primary, defaultName)
		}

		if rl.Secondary != nil {
			addWin(rl.Secondary, "Weekly Limit")
		}

		if rl.Credits != nil && credits == "" {
			if rl.Credits.Unlimited {
				credits = "Unlimited"
			} else if rl.Credits.Balance != "" {
				credits = rl.Credits.Balance
			}
		}
	}

	status := usage.StatusOK
	if len(windows) > 0 {
		status = usage.CalculateStatus(windows)
		var parts []string
		for _, w := range windows {
			parts = append(parts, fmt.Sprintf("%s: %d%%", w.Name, w.RemainingPct))
		}
		summary += " • " + strings.Join(parts, ", ")
	}

	return &usage.Report{
		Agent:        a.Name(),
		Profile:      profileName,
		Status:       status,
		Windows:      windows,
		Credits:      credits,
		AccountEmail: accInfo.Email,
		AccountName:  accInfo.Name,
		AuthMethod:   accInfo.AuthMethod,
		Summary:      summary,
		FetchedAt:    time.Now(),
	}, nil
}

func formatWindowMinutes(minutes int) string {
	if minutes <= 0 {
		return ""
	}
	if minutes%(60*24) == 0 {
		days := minutes / (60 * 24)
		if days == 7 {
			return "Weekly"
		}
		return fmt.Sprintf("%dd", days)
	}
	if minutes%60 == 0 {
		return fmt.Sprintf("%dh", minutes/60)
	}
	return fmt.Sprintf("%dm", minutes)
}

type sessionFileInfo struct {
	path    string
	modTime time.Time
}

func findRecentSessionFiles(dir string) []sessionFileInfo {
	var files []sessionFileInfo
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return nil
	}
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".jsonl") {
			info, err := d.Info()
			if err == nil {
				files = append(files, sessionFileInfo{
					path:    path,
					modTime: info.ModTime(),
				})
			}
		}
		return nil
	})
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.After(files[j].modTime)
	})
	return files
}

func parseSessionFileAllRateLimits(filePath string) map[string]*codexRateLimits {
	f, err := os.Open(filePath)
	if err != nil {
		return nil
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	buf := make([]byte, 64*1024)
	scanner.Buffer(buf, 10*1024*1024)
	limits := make(map[string]*codexRateLimits)
	for scanner.Scan() {
		line := scanner.Bytes()
		if !strings.Contains(string(line), "rate_limits") && !strings.Contains(string(line), "rateLimits") {
			continue
		}
		var msg codexSessionEvent
		if err := json.Unmarshal(line, &msg); err == nil {
			rl := msg.Payload.RateLimits
			if rl == nil {
				rl = msg.RateLimits
			}
			if rl == nil {
				rl = msg.RateLimitsCamel
			}
			if rl != nil {
				key := rl.LimitName
				if key == "" {
					key = rl.LimitID
				}
				if key == "" {
					key = "codex"
				}
				limits[key] = rl
			}
		}
	}
	if err := scanner.Err(); err != nil {
		logger.Debug("[codex] scanner error reading session file %s: %v", filePath, err)
	}
	return limits
}

func getAllLatestCodexRateLimits(profileName, profileDir string) []*codexRateLimits {
	// 1. Check profileDir/.codex/sessions
	profileSessionsDir := filepath.Join(profileDir, ".codex", "sessions")
	files := findRecentSessionFiles(profileSessionsDir)

	collected := make(map[string]*codexRateLimits)
	maxCheck := 20
	limit := maxCheck
	if len(files) < limit {
		limit = len(files)
	}
	for i := 0; i < limit; i++ {
		fileLimits := parseSessionFileAllRateLimits(files[i].path)
		for k, rl := range fileLimits {
			if _, exists := collected[k]; !exists {
				collected[k] = rl
			}
		}
		if len(collected) >= 2 {
			break
		}
	}

	// Strictly inspect profile-local sessions only (never mix host ~/.codex/sessions into profile quota).

	var results []*codexRateLimits
	// Guarantee stable ordering: "codex" (default) first, then Spark / others
	if codexRL, ok := collected["codex"]; ok {
		results = append(results, codexRL)
	}
	var otherKeys []string
	for k := range collected {
		if k != "codex" {
			otherKeys = append(otherKeys, k)
		}
	}
	sort.Strings(otherKeys)
	for _, k := range otherKeys {
		results = append(results, collected[k])
	}
	return results
}

// RunnableFlags returns the list of CLI flags supported by the codex executable.
func (a *Adapter) RunnableFlags() []agents.RunnableFlag {
	return []agents.RunnableFlag{
		{
			Flag:        "--approval-mode full-auto",
			Name:        "Full Auto Approval",
			Description: "Run commands and apply edits automatically without confirmation.",
			Type:        "choice",
			Choices:     []string{"full-auto", "auto-edit", "suggest"},
			Default:     "full-auto",
			Dangerous:   true,
		},
		{
			Flag:        "--stream",
			Name:        "Stream Output",
			Description: "Stream token completions in real time.",
			Type:        "bool",
			Dangerous:   false,
		},
		{
			Flag:        "--no-alt-screen",
			Name:        "Disable Alternate Screen",
			Description: "Keep conversation visible in the standard scrollback buffer.",
			Type:        "bool",
			Dangerous:   false,
		},
	}
}
