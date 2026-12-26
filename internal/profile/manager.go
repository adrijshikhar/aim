package profile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aim-cli/aim/internal/agents"
	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/merge"
	"github.com/aim-cli/aim/internal/oauth"
)

// SessionChecker verifies whether a profile has running foreground sessions
// and returns the names of running agents.
type SessionChecker interface {
	ActiveSessions(profileName string) ([]string, error)
}

type ProfileManager struct {
	BaseDir        string
	profilesRoot   string
	SessionChecker SessionChecker
	// MergeStore overrides where session-merge state lives (tests); the zero
	// value means StateDir()/profile-merge, resolved at use time.
	MergeStore merge.Store
}

// MergeStateStore returns the session-merge state store for this manager.
func (m *ProfileManager) MergeStateStore() merge.Store {
	if m != nil && m.MergeStore.Dir != "" {
		return m.MergeStore
	}
	return merge.Store{Dir: filepath.Join(config.StateDir(), "profile-merge")}
}

// UnclaimedStore returns the stash store for crash-resilient OAuth rotation staging.
func (m *ProfileManager) UnclaimedStore() *oauth.StashStore {
	base := config.BaseDir()
	if m != nil && m.BaseDir != "" {
		base = m.BaseDir
	}
	return oauth.NewStashStore(base)
}

// AdoptStash retrieves an uncommitted OAuth credential from the unclaimed stash
// for the given spent token, agent, and profile.
func (m *ProfileManager) AdoptStash(agent, profileName, spentToken string) (*oauth.StashedCredential, error) {
	return m.UnclaimedStore().Adopt(spentToken, agent, profileName)
}

// RemoveStash deletes an unclaimed credential record from the stash after successful adoption and persistence.
func (m *ProfileManager) RemoveStash(spentToken string) error {
	return m.UnclaimedStore().Remove(spentToken)
}

// FindUnclaimedCredentials returns any stashed credentials matching the agent and profile.
func (m *ProfileManager) FindUnclaimedCredentials(agent, profileName string) ([]*oauth.StashedCredential, error) {
	all, err := m.UnclaimedStore().List()
	if err != nil {
		return nil, err
	}
	var matched []*oauth.StashedCredential
	for _, c := range all {
		if c.Agent == agent && c.Profile == profileName {
			matched = append(matched, c)
		}
	}
	return matched, nil
}

// PruneUnclaimed removes stash records older than maxAge (default 7 days).
func (m *ProfileManager) PruneUnclaimed(maxAge time.Duration) (int, error) {
	if maxAge <= 0 {
		maxAge = 7 * 24 * time.Hour
	}
	return m.UnclaimedStore().Prune(maxAge)
}

// WithSessionChecker sets the SessionChecker for the ProfileManager and returns it.
func (m *ProfileManager) WithSessionChecker(checker SessionChecker) *ProfileManager {
	if m != nil {
		m.SessionChecker = checker
	}
	return m
}

// refuseIfRunning fails while any agent has a running aim session in the
// profile: its exit step would write into a moved or deleted directory, or
// into merge state keyed by the old name.
func (m *ProfileManager) refuseIfRunning(profile string) error {
	var checker SessionChecker
	if m != nil && m.SessionChecker != nil {
		checker = m.SessionChecker
	} else if m != nil {
		checker = m.MergeStateStore()
	}
	if checker == nil {
		return nil
	}
	running, err := checker.ActiveSessions(profile)
	if err != nil {
		return fmt.Errorf("checking running sessions of %s: %w", profile, err)
	}
	if len(running) > 0 {
		return fmt.Errorf("profile %s has a running %s session; exit it first", profile, running[0])
	}
	return nil
}

func NewProfileManager(baseDir string, checker ...SessionChecker) *ProfileManager {
	pm := &ProfileManager{
		BaseDir:      baseDir,
		profilesRoot: filepath.Join(baseDir, "profiles"),
	}
	if len(checker) > 0 && checker[0] != nil {
		pm.SessionChecker = checker[0]
	}
	return pm
}

// ValidateProfileName validates that a profile name is non-empty, not "." or "..",
// and does not contain path traversal characters.
func ValidateProfileName(name string) error {
	if name == "" {
		return fmt.Errorf("profile name cannot be empty")
	}
	if name == "." || name == ".." {
		return fmt.Errorf("invalid profile name %q", name)
	}
	if strings.ContainsAny(name, "/\\") || filepath.Base(name) != name {
		return fmt.Errorf("invalid profile name %q: path traversal not allowed", name)
	}
	return nil
}

func validateProfileName(name string) error {
	return ValidateProfileName(name)
}

func (m *ProfileManager) ProfilesRoot() string {
	if m == nil {
		return ""
	}
	if m.profilesRoot != "" {
		return m.profilesRoot
	}
	return filepath.Join(m.BaseDir, "profiles")
}

func (m *ProfileManager) ProfileDir(name string) string {
	if m == nil {
		return ""
	}
	root := m.profilesRoot
	if root == "" {
		root = m.ProfilesRoot()
	}
	return filepath.Join(root, name)
}

// ResolveProfile validates the profile name and returns the resolved profile directory path.
func (m *ProfileManager) ResolveProfile(name string) (string, error) {
	if err := validateProfileName(name); err != nil {
		return "", err
	}
	return m.ProfileDir(name), nil
}

// ProfileExists returns true if the profile directory exists on disk or is registered in config.
func (m *ProfileManager) ProfileExists(name string) bool {
	if m == nil || strings.TrimSpace(name) == "" {
		return false
	}
	pDir := m.ProfileDir(name)
	if info, err := os.Stat(pDir); err == nil && info.IsDir() {
		return true
	}
	cfg, err := config.LoadConfig()
	if err == nil && cfg != nil && cfg.Profiles != nil {
		if _, ok := cfg.Profiles[name]; ok {
			return true
		}
	}
	return false
}

func (m *ProfileManager) EnsureProfile(name string) (string, error) {
	if err := validateProfileName(name); err != nil {
		return "", err
	}
	pDir := m.ProfileDir(name)
	logger.Debug("[profile] Ensuring profile %q at %s", name, pDir)
	if err := os.MkdirAll(pDir, 0700); err != nil {
		return "", fmt.Errorf("failed to create profile directory: %w", err)
	}
	realHome := config.RealHomeDir()
	cfg, _ := config.LoadConfig()
	extraPaths := ProfileExtraPaths(cfg, name)
	_ = EnsureDotfiles(realHome, pDir, extraPaths...)
	cleanStatuslineSymlinksIfDisabled(pDir, name, cfg)
	m.ensureMCPAuthIsolation(pDir, name)
	return pDir, nil
}

// EnsureAllProfilesDotfiles ensures that all existing profiles on disk have up-to-date
// bridged developer configurations, tools, and keychains.
func (m *ProfileManager) EnsureAllProfilesDotfiles() error {
	profiles, err := m.ListProfiles()
	if err != nil {
		return err
	}
	realHome := config.RealHomeDir()
	cfg, _ := config.LoadConfig()
	var errs []error
	for _, p := range profiles {
		pDir := m.ProfileDir(p)
		extraPaths := ProfileExtraPaths(cfg, p)
		if err := EnsureDotfiles(realHome, pDir, extraPaths...); err != nil {
			errs = append(errs, err)
		}
		cleanStatuslineSymlinksIfDisabled(pDir, p, cfg)
		m.ensureMCPAuthIsolation(pDir, p)
	}
	return errors.Join(errs...)
}

func (m *ProfileManager) ensureMCPAuthIsolation(pDir, profileName string) {
	if m != nil && m.IsLeased(profileName) {
		profAuth := filepath.Join(pDir, ".mcp-auth")
		if fi, err := os.Lstat(profAuth); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				_ = os.Remove(profAuth)
			} else {
				_ = os.RemoveAll(profAuth)
			}
		}
		return
	}
	_ = m.EnsureMCPAuth(profileName)
}

// EnsureMCPAuth provisions a profile-isolated 0700 ~/.mcp-auth directory for non-leased profiles,
// migrating away from any legacy shared or dangling symlink without touching symlink targets.
func (m *ProfileManager) EnsureMCPAuth(profileName string) error {
	if m == nil || m.IsLeased(profileName) {
		return nil
	}
	pDir := m.ProfileDir(profileName)
	return BridgeMCPAuthDirectory("", pDir)
}

// BridgeMCPAuthDirectory ensures ~/.mcp-auth in profileDir is an isolated 0700 directory
// (unlinking any legacy shared symlink instead of cross-contaminating profiles or host).
func BridgeMCPAuthDirectory(_, profileDir string) error {
	if strings.TrimSpace(profileDir) == "" {
		return nil
	}
	profAuth := filepath.Join(profileDir, ".mcp-auth")
	fi, err := os.Lstat(profAuth)
	if os.IsNotExist(err) {
		return os.MkdirAll(profAuth, 0o700)
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		// Remove only the symlink entry so host/shared files are never disturbed.
		if rmErr := os.Remove(profAuth); rmErr != nil {
			return fmt.Errorf("remove legacy mcp-auth symlink: %w", rmErr)
		}
		return os.MkdirAll(profAuth, 0o700)
	}
	if !fi.IsDir() {
		return fmt.Errorf("unexpected file at %s", profAuth)
	}
	if fi.Mode().Perm() != 0o700 {
		//nolint:gosec // G302: profAuth is verified fi.IsDir(); private directory requires 0700 traverse bit.
		_ = os.Chmod(profAuth, 0o700)
	}
	return nil
}

func cleanStatuslineSymlinksIfDisabled(pDir, profileName string, cfg *config.Config) {
	if cfg == nil {
		return
	}
	configDir := filepath.Join(pDir, ".config")
	if !cfg.StatuslineGlobalEnabled(profileName) {
		fi, err := os.Lstat(configDir)
		if err != nil {
			return
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			// .config itself is a symlink to host. We must unpack it so statusline configs are isolated.
			realHostConfig, err := filepath.EvalSymlinks(configDir)
			if err != nil {
				logger.Debug("[statusline] Failed to resolve .config symlink %s: %v", configDir, err)
				return
			}
			tmpDir, err := os.MkdirTemp(pDir, ".config.tmp*")
			if err != nil {
				logger.Debug("[statusline] Failed to create temp dir for unpacking .config: %v", err)
				return
			}
			defer os.RemoveAll(tmpDir)

			if err := os.Chmod(tmpDir, 0755); err != nil {
				logger.Debug("[statusline] Failed to chmod temp dir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(tmpDir, ".aim-statusline-isolated"), []byte("1"), 0644); err != nil {
				logger.Debug("[statusline] Failed to write isolation marker: %v", err)
			}
			if entries, err := os.ReadDir(realHostConfig); err == nil {
				for _, e := range entries {
					name := e.Name()
					if name == "cxstatusline" || name == "agstatusline" || name == "ccstatusline" {
						continue
					}
					if err := os.Symlink(filepath.Join(realHostConfig, name), filepath.Join(tmpDir, name)); err != nil {
						logger.Debug("[statusline] Failed to symlink %s in temp config: %v", name, err)
					}
				}
			} else {
				logger.Debug("[statusline] Failed to read real host config %s: %v", realHostConfig, err)
			}
			// Atomically replace configDir symlink with unpacked directory
			if err := os.Rename(tmpDir, configDir); err != nil {
				// Fallback if direct rename over symlink fails on certain filesystems
				if errRemove := os.Remove(configDir); errRemove == nil {
					if errRename := os.Rename(tmpDir, configDir); errRename != nil {
						logger.Debug("[statusline] Failed to rename temp config over symlink: %v", errRename)
					}
				} else {
					logger.Debug("[statusline] Failed to remove .config symlink for replacement: %v", errRemove)
				}
			}
			return
		}

		if fi.IsDir() {
			for _, sl := range StatuslineBridgedPaths {
				target := filepath.Join(pDir, sl)
				if lfi, err := os.Lstat(target); err == nil {
					if lfi.Mode()&os.ModeSymlink != 0 {
						if err := os.Remove(target); err != nil {
							logger.Debug("[statusline] Failed to remove statusline symlink %s: %v", target, err)
						}
					}
				}
			}
		}
	} else {
		// When enabled, remove isolation marker if present
		marker := filepath.Join(configDir, ".aim-statusline-isolated")
		if _, err := os.Lstat(marker); err == nil {
			if err := os.Remove(marker); err != nil {
				logger.Debug("[statusline] Failed to remove isolation marker: %v", err)
			}
			// Re-link statusline directories from host if host has them
			realHome := config.RealHomeDir()
			for _, sl := range StatuslineBridgedPaths {
				hostSl := filepath.Join(realHome, sl)
				destSl := filepath.Join(pDir, sl)
				if sfi, err := os.Stat(hostSl); err == nil && sfi.IsDir() {
					if _, err := os.Lstat(destSl); os.IsNotExist(err) {
						if err := os.Symlink(hostSl, destSl); err != nil {
							logger.Debug("[statusline] Failed to relink %s: %v", destSl, err)
						}
					}
				}
			}
		}
	}
}

// IsLeased reports whether a profile name represents an ephemeral peer lease.
func IsLeased(name string) bool {
	return strings.Contains(name, ":") || strings.HasPrefix(name, "p2p-")
}

// IsLeased reports whether a profile directory represents an ephemeral peer lease.
func (m *ProfileManager) IsLeased(name string) bool {
	if m == nil || name == "" {
		return false
	}
	if IsLeased(name) {
		return true
	}
	pDir := m.ProfileDir(name)
	_, err := os.Stat(filepath.Join(pDir, ".aim-lease.json"))
	return err == nil
}

// ListConfiguredProfiles returns all local user-configured profiles, excluding ephemeral peer leases.
func (m *ProfileManager) ListConfiguredProfiles() ([]string, error) {
	all, err := m.ListProfiles()
	if err != nil {
		return nil, err
	}
	res := make([]string, 0, len(all))
	for _, p := range all {
		if !m.IsLeased(p) {
			res = append(res, p)
		}
	}
	return res, nil
}

func (m *ProfileManager) ListProfiles() ([]string, error) {
	root := m.ProfilesRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, err
	}
	var res []string
	for _, e := range entries {
		if e.IsDir() {
			res = append(res, e.Name())
		}
	}
	sort.Strings(res)
	return res, nil
}

func (m *ProfileManager) RemoveProfile(name string) error {
	if err := validateProfileName(name); err != nil {
		return err
	}
	pDir := m.ProfileDir(name)
	if _, err := os.Stat(pDir); os.IsNotExist(err) {
		return fmt.Errorf("profile '%s' does not exist", name)
	}
	return os.RemoveAll(pDir)
}

func purgeCredentialPurgers(profileName, pDir string, purgers []agents.CredentialPurger) []error {
	var errs []error
	for _, cp := range purgers {
		if cp != nil {
			if err := cp.PurgeCredentials(context.Background(), profileName, pDir); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errs
}

// DeleteProfile removes the profile directory on disk and cleans up its entry in config.
func (m *ProfileManager) DeleteProfile(profileName string, cfg *config.Config, purgers ...agents.CredentialPurger) error {
	if err := validateProfileName(profileName); err != nil {
		return err
	}
	if err := m.refuseIfRunning(profileName); err != nil {
		return err
	}
	if cfg == nil {
		var err error
		cfg, err = config.LoadConfig()
		if err != nil {
			cfg = config.NewDefaultConfig()
		}
	}
	pDir := m.ProfileDir(profileName)
	_, statErr := os.Stat(pDir)
	dirExists := statErr == nil
	_, cfgExists := cfg.Profiles[profileName]
	if !dirExists && !cfgExists {
		return fmt.Errorf("profile '%s' does not exist", profileName)
	}

	var cleanupErrs []error
	if dirExists {
		if err := PurgeProfileKeychain("claude", pDir); err != nil {
			cleanupErrs = append(cleanupErrs, err)
		}
		cleanupErrs = append(cleanupErrs, purgeCredentialPurgers(profileName, pDir, purgers)...)
		if err := m.RemoveProfile(profileName); err != nil {
			cleanupErrs = append(cleanupErrs, err)
		}
	}
	cfg.DeleteProfile(profileName)
	if err := m.MergeStateStore().Remove(profileName); err != nil {
		cleanupErrs = append(cleanupErrs, err)
	}
	if err := config.SaveConfig(cfg); err != nil {
		cleanupErrs = append(cleanupErrs, err)
	}
	return errors.Join(cleanupErrs...)
}

func (m *ProfileManager) cleanupRemovedAgentDir(profileName, agentName, pDir string, dirExists, hasRemaining bool, purgers []agents.CredentialPurger) []error {
	if !dirExists {
		return nil
	}
	var errs []error
	if err := PurgeProfileKeychain(agentName, pDir); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, purgeCredentialPurgers(profileName, pDir, purgers)...)
	if hasRemaining {
		if err := PurgeLocalAgentCredentials(pDir, agentName); err != nil {
			errs = append(errs, err)
		}
	} else if err := m.RemoveProfile(profileName); err != nil {
		errs = append(errs, err)
	}
	return errs
}

// RemoveAgent unlinks an agent from a profile in config.
// If other agents remain associated with the profile, the directory is preserved and cleanedUp is false.
// If no agents remain, the entire profile directory is deleted and cleanedUp is true.
func (m *ProfileManager) RemoveAgent(profileName, agentName string, cfg *config.Config, purgers ...agents.CredentialPurger) (bool, error) {
	if err := validateProfileName(profileName); err != nil {
		return false, err
	}
	if err := m.refuseIfRunning(profileName); err != nil {
		return false, err
	}
	if cfg == nil {
		var err error
		cfg, err = config.LoadConfig()
		if err != nil {
			cfg = config.NewDefaultConfig()
		}
	}
	pDir := m.ProfileDir(profileName)
	_, statErr := os.Stat(pDir)
	dirExists := statErr == nil
	_, cfgExists := cfg.Profiles[profileName]
	if !dirExists && !cfgExists {
		return false, fmt.Errorf("profile '%s' does not exist", profileName)
	}
	inConfig := cfg.HasAgent(profileName, agentName)
	if !inConfig && !(dirExists && hasAgentCredentialsOnDisk(canonicalAuthAgent(agentName), pDir)) {
		return false, fmt.Errorf("agent %q is not associated with profile %q", agentName, profileName)
	}

	cfg.RemoveProfileAgent(profileName, agentName)
	remaining := cfg.GetProfileAgents(profileName)
	cleanupErrs := m.cleanupRemovedAgentDir(profileName, agentName, pDir, dirExists, len(remaining) > 0, purgers)

	if len(remaining) == 0 {
		cfg.DeleteProfile(profileName)
		if err := m.MergeStateStore().Remove(profileName); err != nil {
			cleanupErrs = append(cleanupErrs, err)
		}
	}
	if err := config.SaveConfig(cfg); err != nil {
		cleanupErrs = append(cleanupErrs, err)
	}
	return len(remaining) == 0, errors.Join(cleanupErrs...)
}

// ListProfilesForAgent returns profile names associated with the given agent.
// Resolution logic:
// 1. If agentName is empty or "all", returns all profiles.
// 2. Checks if profile has agentName in cfg.Profiles[p].Agents.
// 3. Falls back to detecting credentials via adapter.HasCredentials(profileDir).
// 4. Returns sorted, deduplicated slice of matching profile names.
func (m *ProfileManager) ListProfilesForAgent(agentName string, cfg *config.Config, reg *agents.Registry) ([]string, error) {
	if m == nil {
		return nil, nil
	}
	all, err := m.ListConfiguredProfiles()
	if err != nil {
		return nil, err
	}
	if agentName == "" || agentName == "all" {
		return all, nil
	}

	var adapter agents.AgentAdapter
	if reg != nil {
		adapter, _ = reg.Get(agentName)
	}

	matched := make([]string, 0)
	for _, p := range all {
		pDir := m.ProfileDir(p)
		if cfg != nil && cfg.HasAgent(p, agentName) {
			matched = append(matched, p)
			continue
		}
		if adapter != nil && adapter.HasCredentials(pDir) {
			matched = append(matched, p)
			continue
		}
	}
	sort.Strings(matched)
	return matched, nil
}

const claudeJSONFileName = ".claude.json"

func isSensitiveProfileFile(name string) bool {
	lower := strings.ToLower(name)
	if strings.Contains(lower, "token") || strings.Contains(lower, "credential") {
		return true
	}
	if strings.HasSuffix(lower, ".db") || strings.HasSuffix(lower, ".db-wal") || strings.HasSuffix(lower, ".db-shm") ||
		strings.HasSuffix(lower, ".vscdb") || strings.HasSuffix(lower, ".vscdb-wal") || strings.HasSuffix(lower, ".vscdb-shm") ||
		strings.Contains(lower, "state.vscdb") {
		return true
	}
	if strings.HasPrefix(lower, ".aim-logged-out") {
		return true
	}
	switch lower {
	case "auth.json", claudeJSONFileName, ".mcp-auth", "mcp_oauth_tokens.json", ".aim-lease.json":
		return true
	}
	return false
}

// CloneProfile duplicates a profile's non-sensitive configuration and dotfile symlinks to a new profile.
// Authentication tokens and session history databases are intentionally omitted.
func (m *ProfileManager) CloneProfile(sourceProfile, newProfile, agentName string, cfg *config.Config) error {
	if err := validateProfileName(sourceProfile); err != nil {
		return fmt.Errorf("invalid source profile: %w", err)
	}
	if err := validateProfileName(newProfile); err != nil {
		return fmt.Errorf("invalid new profile: %w", err)
	}
	if sourceProfile == newProfile {
		return fmt.Errorf("source and destination profile names cannot be the same")
	}

	if cfg == nil {
		var err error
		cfg, err = config.LoadConfig()
		if err != nil {
			cfg = config.NewDefaultConfig()
		}
	}

	srcDir := m.ProfileDir(sourceProfile)
	_, srcDirErr := os.Stat(srcDir)
	srcDirExists := srcDirErr == nil
	_, srcCfgExists := cfg.Profiles[sourceProfile]
	if !srcDirExists && !srcCfgExists {
		return fmt.Errorf("source profile '%s' does not exist", sourceProfile)
	}

	dstDir := m.ProfileDir(newProfile)
	_, dstDirErr := os.Stat(dstDir)
	_, dstCfgExists := cfg.Profiles[newProfile]
	if dstDirErr == nil || dstCfgExists {
		return fmt.Errorf("profile '%s' already exists", newProfile)
	}

	if agentName != "" {
		inConfig := cfg.HasAgent(sourceProfile, agentName)
		if !inConfig && !(srcDirExists && hasAgentCredentialsOnDisk(canonicalAuthAgent(agentName), srcDir)) {
			return fmt.Errorf("agent %q is not associated with profile %q", agentName, sourceProfile)
		}
	}

	// Create destination directory
	if err := os.MkdirAll(dstDir, 0700); err != nil {
		return fmt.Errorf("failed to create destination profile directory: %w", err)
	}

	// If source directory exists, copy non-sensitive files and symlinks
	if srcDirExists {
		if err := cloneDirectory(srcDir, dstDir); err != nil {
			_ = os.RemoveAll(dstDir)
			return fmt.Errorf("failed to clone profile files: %w", err)
		}
	}

	// Update config
	srcAgents := cfg.GetProfileAgents(sourceProfile)
	var dstAgents []string
	if agentName != "" {
		dstAgents = []string{agentName}
	} else if len(srcAgents) > 0 {
		dstAgents = append([]string(nil), srcAgents...)
	}

	if cfg.Profiles == nil {
		cfg.Profiles = make(map[string]config.ProfileConfig)
	}
	srcProf := cfg.Profiles[sourceProfile]
	dstProf := config.ProfileConfig{
		Agents: dstAgents,
	}
	if len(srcProf.Env) > 0 {
		dstProf.Env = make(map[string]string, len(srcProf.Env))
		for k, v := range srcProf.Env {
			dstProf.Env[k] = v
		}
	}
	if len(srcProf.Args) > 0 {
		dstProf.Args = append([]string(nil), srcProf.Args...)
	}
	if srcProf.MCPGlobal != nil {
		v := *srcProf.MCPGlobal
		dstProf.MCPGlobal = &v
	}
	if srcProf.PluginsGlobal != nil {
		v := *srcProf.PluginsGlobal
		dstProf.PluginsGlobal = &v
	}
	if srcProf.StatuslineGlobal != nil {
		v := *srcProf.StatuslineGlobal
		dstProf.StatuslineGlobal = &v
	}
	cfg.Profiles[newProfile] = dstProf

	// Guarantee dotfiles are linked
	realHome := config.RealHomeDir()
	extraPaths := ProfileExtraPaths(cfg, newProfile)
	_ = EnsureDotfiles(realHome, dstDir, extraPaths...)
	cleanStatuslineSymlinksIfDisabled(dstDir, newProfile, cfg)
	m.ensureMCPAuthIsolation(dstDir, newProfile)

	if err := config.SaveConfig(cfg); err != nil {
		cfg.DeleteProfile(newProfile)
		_ = os.RemoveAll(dstDir)
		return err
	}
	return nil
}

// RenameProfile renames an existing profile to a new name.
// It moves the profile directory on disk, preserving all tokens, credentials,
// session databases, custom env, and launch arguments, and updates config.json.
func (m *ProfileManager) RenameProfile(oldName, newName string, cfg *config.Config) error {
	if err := validateProfileName(oldName); err != nil {
		return fmt.Errorf("invalid old profile name: %w", err)
	}
	if err := validateProfileName(newName); err != nil {
		return fmt.Errorf("invalid new profile name: %w", err)
	}
	if oldName == newName {
		return fmt.Errorf("source and destination profile names cannot be the same")
	}
	if err := m.refuseIfRunning(oldName); err != nil {
		return err
	}

	if cfg == nil {
		var err error
		cfg, err = config.LoadConfig()
		if err != nil {
			cfg = config.NewDefaultConfig()
		}
	}

	oldDir := m.ProfileDir(oldName)
	_, oldDirErr := os.Stat(oldDir)
	oldDirExists := oldDirErr == nil
	_, oldCfgExists := cfg.Profiles[oldName]
	if !oldDirExists && !oldCfgExists {
		return fmt.Errorf("profile '%s' does not exist", oldName)
	}

	newDir := m.ProfileDir(newName)
	_, newDirErr := os.Stat(newDir)
	newDirExists := newDirErr == nil
	_, newCfgExists := cfg.Profiles[newName]
	if newDirExists || newCfgExists {
		return fmt.Errorf("profile '%s' already exists", newName)
	}

	// Rename directory on disk if it exists
	if oldDirExists {
		if err := os.Rename(oldDir, newDir); err != nil {
			return fmt.Errorf("failed to rename profile directory: %w", err)
		}
	}

	// Update config
	cfg.RenameProfile(oldName, newName)
	if err := config.SaveConfig(cfg); err != nil {
		// Rollback directory rename and in-memory config if saving config fails
		cfg.RenameProfile(newName, oldName)
		errs := []error{fmt.Errorf("failed to update config for renamed profile: %w", err)}
		if oldDirExists {
			if rbErr := os.Rename(newDir, oldDir); rbErr != nil {
				errs = append(errs, fmt.Errorf("rollback directory rename: %w", rbErr))
			}
		}
		return errors.Join(errs...)
	}
	if err := m.MergeStateStore().Rename(oldName, newName); err != nil {
		cfg.RenameProfile(newName, oldName)
		errs := []error{fmt.Errorf("failed to rename merge state: %w", err)}
		if rbErr := config.SaveConfig(cfg); rbErr != nil {
			errs = append(errs, fmt.Errorf("rollback config save: %w", rbErr))
		}
		if oldDirExists {
			if rbErr := os.Rename(newDir, oldDir); rbErr != nil {
				errs = append(errs, fmt.Errorf("rollback directory rename: %w", rbErr))
			}
		}
		return errors.Join(errs...)
	}
	if oldDirExists {
		if err := MigrateClaudeScopedKeychain(filepath.Join(oldDir, ".claude"), filepath.Join(newDir, ".claude")); err != nil {
			logger.Warn("[profile] Failed to migrate scoped keychain during rename %s -> %s: %v", oldName, newName, err)
		}
	}

	// Ensure dotfile symlinks in new location are intact
	realHome := config.RealHomeDir()
	extraPaths := ProfileExtraPaths(cfg, newName)
	_ = EnsureDotfiles(realHome, newDir, extraPaths...)
	cleanStatuslineSymlinksIfDisabled(newDir, newName, cfg)
	m.ensureMCPAuthIsolation(newDir, newName)

	return nil
}
