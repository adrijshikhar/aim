package profile

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aim-cli/aim/internal/agents"
	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/merge"
)

// IgnoredKeychainEntry defines an agent credential entry in the macOS Keychain
// that should be scrubbed and ignored to maintain strict profile sandboxing.
type IgnoredKeychainEntry struct {
	Agent       string `json:"agent"`
	Service     string `json:"service"`
	Account     string `json:"account,omitempty"`
	Description string `json:"description"`
}

// AgyUnifiedKeychainAccount is the macOS Keychain account name used by
// Antigravity CLI unified Google OAuth sessions (under service "gemini").
const AgyUnifiedKeychainAccount = "antigravity-unified"

// DefaultIgnoredKeychainEntries lists agent credentials known to store tokens
// in the macOS Keychain which would otherwise lead to cross-profile token leakage.
// Note: Host Claude Code credentials ("Claude Code-credentials") are NOT included here
// because Claude Code profile credentials are isolated by scoped hash names (Claude Code-credentials-<hash>).
// Purging unhashed host credentials would delete the user's host login outside AIM.
var DefaultIgnoredKeychainEntries = []IgnoredKeychainEntry{
	// Antigravity CLI / Gemini CLI
	{
		Agent:       agentAgy,
		Service:     agentGemini,
		Account:     AgyUnifiedKeychainAccount,
		Description: "Antigravity unified OAuth token (service: gemini, account: antigravity-unified)",
	},
	{
		Agent:       "agy",
		Service:     "gemini",
		Account:     agentAliasAntigravity,
		Description: "Antigravity OAuth token (service: gemini, account: antigravity)",
	},
	{
		Agent:       "agy",
		Service:     "gemini",
		Account:     "",
		Description: "Gemini CLI token (service: gemini)",
	},
	{
		Agent:       "agy",
		Service:     agentAliasAntigravity,
		Account:     "",
		Description: "Antigravity CLI token (service: antigravity)",
	},
	{
		Agent:       "agy",
		Service:     "antigravity-oauth-token",
		Account:     "",
		Description: "Antigravity token key",
	},

	// Legacy Claude Code CLI services
	{
		Agent:       "claude",
		Service:     "claude",
		Account:     "",
		Description: "Claude CLI token",
	},
	{
		Agent:       "claude",
		Service:     "claude-code",
		Account:     "",
		Description: "Claude Code CLI token",
	},
	{
		Agent:       "claude",
		Service:     "@anthropic-ai/claude-code",
		Account:     "",
		Description: "Anthropic Claude Code token",
	},

	// OpenAI Codex CLI
	{
		Agent:       "codex",
		Service:     "codex",
		Account:     "",
		Description: "Codex CLI token",
	},
	{
		Agent:       "codex",
		Service:     "openai-codex",
		Account:     "",
		Description: "OpenAI Codex CLI token",
	},
	{
		Agent:       "codex",
		Service:     "openai",
		Account:     "",
		Description: "OpenAI CLI token",
	},
}

// GetIgnoredKeychainEntries returns the full list of ignored keychain entries,
// combining default agent entries with any custom services specified in config.
func GetIgnoredKeychainEntries(customServices ...string) []IgnoredKeychainEntry {
	entries := make([]IgnoredKeychainEntry, len(DefaultIgnoredKeychainEntries))
	copy(entries, DefaultIgnoredKeychainEntries)
	for _, custom := range customServices {
		clean := strings.TrimSpace(custom)
		if clean != "" {
			entries = append(entries, IgnoredKeychainEntry{
				Agent:       "custom",
				Service:     clean,
				Description: fmt.Sprintf("Custom ignored keychain service: %s", clean),
			})
		}
	}
	return entries
}

// PurgeIgnoredKeychains scrubs agent credentials from the macOS Keychain for a given agent
// (or all agents if agent is empty) so that profile isolation is preserved even when
// Library/Keychains is mounted into the profile.
func PurgeIgnoredKeychains(agent string, customServices ...string) error {
	if runtime.GOOS != "darwin" {
		return nil
	}

	entries := GetIgnoredKeychainEntries(customServices...)
	var (
		mu   sync.Mutex
		errs []error
		wg   sync.WaitGroup
	)

	for _, entry := range entries {
		if agent != "" && entry.Agent != "" && entry.Agent != agent && entry.Agent != "custom" {
			continue
		}

		ent := entry
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := deleteGenericPassword(context.Background(), ent.Service, ent.Account); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
			if err := deleteInternetPassword(context.Background(), ent.Service, ent.Account); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

var (
	keychainMu                  sync.RWMutex
	deleteGenericPasswordCtxFn  = deleteGenericPasswordReal
	deleteInternetPasswordCtxFn = deleteInternetPasswordReal
	getGenericPasswordCtxFn     = getGenericPasswordReal
)

func deleteGenericPassword(ctx context.Context, service, account string) error {
	keychainMu.RLock()
	fn := deleteGenericPasswordCtxFn
	keychainMu.RUnlock()
	return fn(ctx, service, account)
}

func deleteInternetPassword(ctx context.Context, service, account string) error {
	keychainMu.RLock()
	fn := deleteInternetPasswordCtxFn
	keychainMu.RUnlock()
	return fn(ctx, service, account)
}

func deleteGenericPasswordReal(ctx context.Context, service, account string) error {
	if os.Getenv("AIM_MOCK_KEYCHAIN") != "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	args := []string{"delete-generic-password", "-s", service}
	if account != "" {
		args = append(args, "-a", account)
	}

	for {
		cmd := exec.CommandContext(ctx, "security", args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
				// Exit code 44 means item not found in keychain, which is completely expected
				return nil
			}
			logger.Debug("[keychain] security delete-generic-password error: %v (output: %s)", err, strings.TrimSpace(string(out)))
			return fmt.Errorf("security delete-generic-password: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

func deleteInternetPasswordReal(ctx context.Context, service, account string) error {
	if os.Getenv("AIM_MOCK_KEYCHAIN") != "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	args := []string{"delete-internet-password", "-s", service}
	if account != "" {
		args = append(args, "-a", account)
	}

	for {
		cmd := exec.CommandContext(ctx, "security", args...)
		_, err := cmd.CombinedOutput()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
				return nil
			}
			return fmt.Errorf("security delete-internet-password: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// FindIgnoredKeychains returns any ignored keychain entries that currently exist in the macOS Keychain.
func FindIgnoredKeychains(agent string, customServices ...string) []IgnoredKeychainEntry {
	if runtime.GOOS != "darwin" || os.Getenv("AIM_MOCK_KEYCHAIN") != "" {
		return nil
	}

	var found []IgnoredKeychainEntry
	entries := GetIgnoredKeychainEntries(customServices...)

	for _, entry := range entries {
		if agent != "" && entry.Agent != "" && entry.Agent != agent && entry.Agent != "custom" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		args := []string{"find-generic-password", "-s", entry.Service}
		if entry.Account != "" {
			args = append(args, "-a", entry.Account)
		}
		cmd := exec.CommandContext(ctx, "security", args...)
		foundItem := (cmd.Run() == nil)
		if !foundItem {
			args[0] = "find-internet-password"
			cmd2 := exec.CommandContext(ctx, "security", args...)
			foundItem = (cmd2.Run() == nil)
		}
		if foundItem {
			found = append(found, entry)
		}
		cancel()
	}
	return found
}

func getGenericPasswordReal(ctx context.Context, service, account string) (string, error) {
	if os.Getenv("AIM_MOCK_KEYCHAIN") != "" {
		return "", fmt.Errorf("item not found in mock keychain: service=%q, account=%q", service, account)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	args := []string{"find-generic-password", "-s", service}
	if account != "" {
		args = append(args, "-a", account)
	}
	args = append(args, "-w")

	cmd := exec.CommandContext(ctx, "security", args...)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func getGenericPasswordHook(ctx context.Context, service, account string) (string, error) {
	keychainMu.RLock()
	fn := getGenericPasswordCtxFn
	keychainMu.RUnlock()
	return fn(ctx, service, account)
}

// GetGenericPassword retrieves a generic password from the macOS Keychain.
func GetGenericPassword(service, account string) (string, error) {
	return getGenericPasswordHook(context.Background(), service, account)
}

// GetGenericPasswordWithContext retrieves a generic password from the macOS Keychain with context cancellation.
func GetGenericPasswordWithContext(ctx context.Context, service, account string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return getGenericPasswordHook(ctx, service, account)
}

// DeleteGenericPassword deletes a generic password from the macOS Keychain.
func DeleteGenericPassword(service, account string) error {
	return deleteGenericPassword(context.Background(), service, account)
}

// DeleteGenericPasswordWithContext deletes a generic password from the macOS Keychain with context cancellation.
func DeleteGenericPasswordWithContext(ctx context.Context, service, account string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return deleteGenericPassword(ctx, service, account)
}

// SetKeychainPasswordGetterForTest replaces the generic keychain getter hook for testing.
func SetKeychainPasswordGetterForTest(fn func(service, account string) (string, error)) func() {
	keychainMu.Lock()
	orig := getGenericPasswordCtxFn
	getGenericPasswordCtxFn = func(ctx context.Context, service, account string) (string, error) {
		if ctx != nil && ctx.Err() != nil {
			return "", ctx.Err()
		}
		return fn(service, account)
	}
	keychainMu.Unlock()
	return func() {
		keychainMu.Lock()
		getGenericPasswordCtxFn = orig
		keychainMu.Unlock()
	}
}

// SetKeychainPasswordDeleterForTest replaces the generic keychain deleter hook for testing.
func SetKeychainPasswordDeleterForTest(fn func(service, account string) error) func() {
	keychainMu.Lock()
	orig := deleteGenericPasswordCtxFn
	deleteGenericPasswordCtxFn = func(ctx context.Context, service, account string) error {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return fn(service, account)
	}
	keychainMu.Unlock()
	return func() {
		keychainMu.Lock()
		deleteGenericPasswordCtxFn = orig
		keychainMu.Unlock()
	}
}

// SetKeychainInternetDeleterForTest replaces the internet keychain deleter hook for testing.
func SetKeychainInternetDeleterForTest(fn func(service, account string) error) func() {
	keychainMu.Lock()
	orig := deleteInternetPasswordCtxFn
	deleteInternetPasswordCtxFn = func(ctx context.Context, service, account string) error {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return fn(service, account)
	}
	keychainMu.Unlock()
	return func() {
		keychainMu.Lock()
		deleteInternetPasswordCtxFn = orig
		keychainMu.Unlock()
	}
}

// DecodeKeychainPassword parses a raw keychain password string, decoding any
// go-keyring-base64: prefixes if present and ensuring valid JSON.
func DecodeKeychainPassword(raw string) []byte {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	const prefix = "go-keyring-base64:"
	if strings.HasPrefix(raw, prefix) {
		encoded := strings.TrimPrefix(raw, prefix)
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err == nil && len(decoded) > 0 {
			var js json.RawMessage
			if json.Unmarshal(decoded, &js) == nil {
				return decoded
			}
		}
		return nil
	}
	var js json.RawMessage
	if json.Unmarshal([]byte(raw), &js) == nil {
		return []byte(raw)
	}
	return nil
}

// GetAgentKeychainToken searches the macOS Keychain for any credentials
// belonging to the specified agent and returns the decoded token JSON.
func GetAgentKeychainToken(agent string) ([]byte, error) {
	if runtime.GOOS != "darwin" && os.Getenv("AIM_MOCK_KEYCHAIN") == "" {
		return nil, errors.New("keychain is only supported on darwin")
	}

	entries := GetIgnoredKeychainEntries()
	for _, entry := range entries {
		if entry.Agent != agent {
			continue
		}
		// Never auto-seed arbitrary profiles from the shared agy unified Keychain slot;
		// it is harvested explicitly only when a profile's own session updates it.
		if entry.Agent == "agy" && entry.Account == AgyUnifiedKeychainAccount {
			continue
		}
		raw, err := getGenericPasswordHook(context.Background(), entry.Service, entry.Account)
		if err != nil || raw == "" {
			continue
		}
		data := DecodeKeychainPassword(raw)
		if len(data) > 0 {
			logger.Debug("[keychain] Found valid keychain token for agent %q (service=%q, account=%q)", agent, entry.Service, entry.Account)
			return data, nil
		}
	}
	return nil, fmt.Errorf("no keychain credentials found for agent %q", agent)
}

// ClaudeScopedKeychainService returns the macOS Keychain service name scoped to a Claude config dir.
// Matches Claude Code's native hashing: "Claude Code-credentials-" + sha256(configDir)[:8].
func ClaudeScopedKeychainService(claudeConfigDir string) string {
	sum := sha256.Sum256([]byte(claudeConfigDir))
	return fmt.Sprintf("Claude Code-credentials-%x", sum[:4])
}

// UsesClaudeKeychain reports whether Claude can keep a login in a Keychain on this system.
func UsesClaudeKeychain() bool {
	return runtime.GOOS == "darwin" || os.Getenv("AIM_MOCK_KEYCHAIN") != ""
}

// ReadScopedClaudeKeychainCredentials reads credentials exclusively from the profile's
// scoped macOS Keychain service, without falling back to any host or other profile's account.
func ReadScopedClaudeKeychainCredentials(claudeConfigDir string) []byte {
	if !UsesClaudeKeychain() {
		return nil
	}
	scopedService := ClaudeScopedKeychainService(claudeConfigDir)
	if raw, err := getGenericPasswordHook(context.Background(), scopedService, ""); err == nil && raw != "" {
		data := DecodeKeychainPassword(raw)
		if HasClaudeCredentials(data) {
			return data
		}
	}
	return nil
}

// HasClaudeCredentials checks if the raw JSON payload contains usable Claude OAuth credentials.
// Requires claudeAiOauth with a non-empty accessToken or refreshToken.
// Metadata-only payloads (such as oauthAccount in .claude.json) or mcpOAuth-only entries return false.
func HasClaudeCredentials(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	var creds struct {
		ClaudeAiOauth *struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(data, &creds); err != nil {
		return false
	}
	if creds.ClaudeAiOauth == nil {
		return false
	}
	return strings.TrimSpace(creds.ClaudeAiOauth.AccessToken) != "" || strings.TrimSpace(creds.ClaudeAiOauth.RefreshToken) != ""
}

func writeProfileCredentials(destTokenPath string, data []byte) bool {
	if err := merge.AtomicWrite(destTokenPath, data, 0600); err != nil {
		logger.Debug("[keychain] Failed to write token atomically to %s: %v", destTokenPath, err)
		return false
	}
	return true
}

// AgyUnifiedSessionPath returns the marker file created by Antigravity CLI
// when it stores OAuth credentials under the shared unified macOS Keychain slot.
func AgyUnifiedSessionPath(profileDir string) string {
	return filepath.Join(profileDir, ".gemini", "antigravity-unified-session")
}

// SnapshotAgyUnifiedMarker reports whether profileDir holds a regular
// antigravity-unified-session marker file and its modification timestamp.
func SnapshotAgyUnifiedMarker(profileDir string) (exists bool, modTime time.Time) {
	if profileDir == "" {
		return false, time.Time{}
	}
	fi, err := os.Lstat(AgyUnifiedSessionPath(profileDir))
	if err != nil || !fi.Mode().IsRegular() {
		return false, time.Time{}
	}
	return true, fi.ModTime()
}

func readAgyUnifiedKeychain(ctx context.Context) (raw, hash string, ok bool) {
	if runtime.GOOS != "darwin" && os.Getenv("AIM_MOCK_KEYCHAIN") == "" {
		return "", "", false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := getGenericPasswordHook(ctx, agentGemini, AgyUnifiedKeychainAccount)
	if err != nil {
		return "", "", false
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false
	}
	sum := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(sum[:]), true
}

// SnapshotAgyUnifiedKeychainHash returns a SHA-256 hex fingerprint of the current
// shared Antigravity unified Keychain entry, or "" when absent/unsupported.
func SnapshotAgyUnifiedKeychainHash(ctx context.Context) string {
	_, hash, ok := readAgyUnifiedKeychain(ctx)
	if !ok {
		return ""
	}
	return hash
}

func hasAgyOAuthCredentials(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	var tok struct {
		Token struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		} `json:"token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(data, &tok); err != nil {
		return false
	}
	return strings.TrimSpace(tok.Token.AccessToken) != "" ||
		strings.TrimSpace(tok.Token.RefreshToken) != "" ||
		strings.TrimSpace(tok.AccessToken) != "" ||
		strings.TrimSpace(tok.RefreshToken) != ""
}

func canHarvestAgyUnifiedMarker(profileDir string) (markerPath, destTokenPath string, ok bool) {
	if profileDir == "" {
		return "", "", false
	}
	markerPath = AgyUnifiedSessionPath(profileDir)
	fi, err := os.Lstat(markerPath)
	if err != nil || !fi.Mode().IsRegular() {
		return "", "", false
	}
	destTokenPath = filepath.Join(profileDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if existing, statErr := os.Stat(destTokenPath); statErr == nil && existing.Size() > 0 {
		return "", "", false
	}
	return markerPath, destTokenPath, true
}

// HarvestAgyUnifiedKeychainToken migrates an Antigravity CLI unified Google OAuth
// token from the shared macOS Keychain slot (service "gemini", account "antigravity-unified")
// into profileDir/.gemini/antigravity-cli/antigravity-oauth-token when the profile
// holds the antigravity-unified-session marker and the Keychain payload has changed
// relative to prevKeychainHash. On success, it removes the marker and deletes the
// shared Keychain entry so subsequent launches stay file-isolated.
func HarvestAgyUnifiedKeychainToken(ctx context.Context, profileDir, prevKeychainHash string) bool {
	markerPath, destTokenPath, ok := canHarvestAgyUnifiedMarker(profileDir)
	if !ok {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	harvestCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	raw, hash, found := readAgyUnifiedKeychain(harvestCtx)
	if !found || hash == prevKeychainHash {
		return false
	}
	tokData := DecodeKeychainPassword(raw)
	if !hasAgyOAuthCredentials(tokData) || !writeProfileCredentials(destTokenPath, tokData) {
		return false
	}
	if rmErr := os.Remove(markerPath); rmErr != nil && !os.IsNotExist(rmErr) {
		logger.Debug("[keychain] Failed to remove unified session marker %s: %v", markerPath, rmErr)
	}
	if delErr := deleteGenericPassword(harvestCtx, agentGemini, AgyUnifiedKeychainAccount); delErr != nil {
		logger.Debug("[keychain] Failed to delete unified agy keychain entry: %v", delErr)
	}
	logger.Debug("[keychain] Migrated unified agy keychain token into %s", destTokenPath)
	return true
}

// HarvestKeychainTokenToProfile extracts any existing agent credentials from the macOS
// Keychain and saves them into the isolated profile directory.
func HarvestKeychainTokenToProfile(agent, profileDir string) bool {
	if runtime.GOOS != "darwin" && os.Getenv("AIM_MOCK_KEYCHAIN") == "" {
		return false
	}
	if IsAgentLoggedOut(profileDir, agent) {
		return false
	}
	switch agent {
	case "agy":
		destTokenPath := filepath.Join(profileDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
		if fi, err := os.Stat(destTokenPath); err == nil && fi.Size() > 0 {
			return true
		}
		if ShouldSeedCredentials(filepath.Base(profileDir)) {
			tokData, err := GetAgentKeychainToken(agent)
			if err == nil && len(tokData) > 0 {
				if writeProfileCredentials(destTokenPath, tokData) {
					logger.Debug("[keychain] Successfully harvested keychain token for %s into %s", agent, destTokenPath)
					return true
				}
				return false
			}
		}
		return false

	case "claude":
		destTokenPath := filepath.Join(profileDir, ".claude", ".credentials.json")
		claudeDir := filepath.Join(profileDir, ".claude")
		scopedService := ClaudeScopedKeychainService(claudeDir)

		// 1. Check existing profile credentials on disk first.
		if data, err := readFileInDir(claudeDir, ".credentials.json"); err == nil && len(data) > 0 {
			if HasClaudeCredentials(data) {
				return true
			}
		}

		// 2. Check scoped service in macOS Keychain (Claude Code's primary store on macOS).
		if raw, err := getGenericPasswordHook(context.Background(), scopedService, ""); err == nil && raw != "" {
			data := DecodeKeychainPassword(raw)
			if HasClaudeCredentials(data) {
				if writeProfileCredentials(destTokenPath, data) {
					logger.Debug("[keychain] Successfully harvested scoped token from %s into %s", scopedService, destTokenPath)
					return true
				}
			}
		}

		// 3. Explicit host seeding only for eligible uninitialized primary profiles.
		if ShouldSeedCredentials(filepath.Base(profileDir)) {
			for _, svc := range claudeKeychainServices {
				if raw, err := getGenericPasswordHook(context.Background(), svc, ""); err == nil && raw != "" {
					data := DecodeKeychainPassword(raw)
					if HasClaudeCredentials(data) {
						if writeProfileCredentials(destTokenPath, data) {
							logger.Debug("[keychain] Successfully harvested token from %s into %s", svc, destTokenPath)
							return true
						}
					}
				}
			}
		}

		return false

	default:
		return false
	}
}

var claudeKeychainServices = []string{
	"Claude Safe Storage",
	"Claude Code-credentials",
}

// KnownKeychainServices returns a list of known keychain service names.
// If an agent is specified, only services associated with that agent are returned.
// If no agent is specified, all known keychain services across all agents are returned.
func KnownKeychainServices(agent ...string) []string {
	var targetAgent string
	if len(agent) > 0 {
		targetAgent = agent[0]
	}

	var services []string
	seen := make(map[string]bool)

	for _, entry := range DefaultIgnoredKeychainEntries {
		if targetAgent != "" && entry.Agent != targetAgent {
			continue
		}
		if !seen[entry.Service] {
			seen[entry.Service] = true
			services = append(services, entry.Service)
		}
	}

	// Ensure claudeKeychainServices are present when querying for claude or all
	if targetAgent == "" || targetAgent == "claude" {
		for _, s := range claudeKeychainServices {
			if !seen[s] {
				seen[s] = true
				services = append(services, s)
			}
		}
	}

	return services
}

// PurgeAgentKeychain scrubs credentials for the specified agent from the macOS Keychain.
func PurgeAgentKeychain(agent string) error {
	return PurgeIgnoredKeychains(agent)
}

// PurgeProfileKeychain deletes agent credentials scoped specifically to a profile.
// All non-nil CredentialPurgers are invoked and errors are joined; if none are supplied,
// it cleans up known profile-scoped Keychain items directly.
func PurgeProfileKeychain(agent, profileDir string, purgers ...agents.CredentialPurger) error {
	return PurgeProfileKeychainWithContext(context.Background(), agent, profileDir, purgers...)
}

// PurgeProfileKeychainWithContext deletes profile-scoped Keychain credentials honoring ctx.
func PurgeProfileKeychainWithContext(ctx context.Context, agent, profileDir string, purgers ...agents.CredentialPurger) error {
	var errs []error
	called := false
	for _, cp := range purgers {
		if cp != nil {
			called = true
			if err := cp.PurgeCredentials(ctx, filepath.Base(profileDir), profileDir); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if called {
		return errors.Join(errs...)
	}
	if runtime.GOOS != "darwin" && os.Getenv("AIM_MOCK_KEYCHAIN") == "" {
		return nil
	}
	switch canonicalAuthAgent(agent) {
	case agentClaude:
		claudeDir := filepath.Join(profileDir, ".claude")
		scopedService := ClaudeScopedKeychainService(claudeDir)
		return DeleteGenericPasswordWithContext(ctx, scopedService, "")
	default:
		return nil
	}
}

// MigrateClaudeScopedKeychain preserves credentials stored in the old path-hashed
// macOS Keychain service when a Claude profile directory moves, writing them to
// newClaudeDir/.credentials.json if needed before purging the old Keychain entry.
func MigrateClaudeScopedKeychain(oldClaudeDir, newClaudeDir string) error {
	if (runtime.GOOS != "darwin" && os.Getenv("AIM_MOCK_KEYCHAIN") == "") ||
		oldClaudeDir == "" || newClaudeDir == "" || filepath.Clean(oldClaudeDir) == filepath.Clean(newClaudeDir) {
		return nil
	}
	oldService := ClaudeScopedKeychainService(oldClaudeDir)
	if data := ReadScopedClaudeKeychainCredentials(oldClaudeDir); len(data) > 0 {
		newCredsPath := filepath.Join(newClaudeDir, ".credentials.json")
		hasDest := false
		if existing, err := readFileInDir(newClaudeDir, ".credentials.json"); err == nil && HasClaudeCredentials(existing) {
			hasDest = true
		}
		if !hasDest && !writeProfileCredentials(newCredsPath, data) {
			return fmt.Errorf("failed to persist migrated claude credentials to %s", newCredsPath)
		}
	}
	return deleteGenericPassword(context.Background(), oldService, "")
}

func readFileInDir(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(name)
}
