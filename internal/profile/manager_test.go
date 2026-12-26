package profile

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aim-cli/aim/internal/agents"
	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/usage"
)

func TestProfileManager(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "aim-profile-test-*")
	if err != nil {
		t.Fatalf("temp dir error: %v", err)
	}
	defer os.RemoveAll(tempDir)

	pm := NewProfileManager(tempDir)

	dir, err := pm.EnsureProfile("work")
	if err != nil {
		t.Fatalf("EnsureProfile failed: %v", err)
	}
	expected := filepath.Join(tempDir, "profiles", "work")
	if dir != expected {
		t.Errorf("expected dir %s, got %s", expected, dir)
	}

	profiles, err := pm.ListProfiles()
	if err != nil {
		t.Fatalf("ListProfiles failed: %v", err)
	}
	if len(profiles) != 1 || profiles[0] != "work" {
		t.Errorf("expected ['work'], got %v", profiles)
	}

	if err := pm.RemoveProfile("work"); err != nil {
		t.Fatalf("RemoveProfile failed: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("expected directory to be deleted")
	}
}

func TestProfileManager_EdgeCases(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "aim-profile-edge-*")
	if err != nil {
		t.Fatalf("temp dir error: %v", err)
	}
	defer os.RemoveAll(tempDir)

	pm := NewProfileManager(tempDir)

	// Empty profile name error
	if _, err := pm.EnsureProfile(""); err == nil {
		t.Errorf("expected error for empty profile name, got nil")
	}

	// Remove non-existent profile error
	if err := pm.RemoveProfile("nonexistent"); err == nil {
		t.Errorf("expected error removing nonexistent profile, got nil")
	}

	// List profiles when profiles root doesn't exist
	emptyPm := NewProfileManager(filepath.Join(tempDir, "nonexistent"))
	profiles, err := emptyPm.ListProfiles()
	if err != nil {
		t.Fatalf("unexpected error listing empty profiles: %v", err)
	}
	if len(profiles) != 0 {
		t.Errorf("expected 0 profiles, got %d", len(profiles))
	}

	// List profiles ignores files in profiles root
	_, err = pm.EnsureProfile("alpha")
	if err != nil {
		t.Fatalf("EnsureProfile alpha failed: %v", err)
	}
	regularFile := filepath.Join(pm.ProfilesRoot(), "not-a-dir.txt")
	if err := os.WriteFile(regularFile, []byte("hello"), 0644); err != nil {
		t.Fatalf("write file error: %v", err)
	}

	profiles, err = pm.ListProfiles()
	if err != nil {
		t.Fatalf("ListProfiles failed: %v", err)
	}
	if len(profiles) != 1 || profiles[0] != "alpha" {
		t.Errorf("expected ['alpha'], got %v", profiles)
	}
}

func TestProfileManager_ValidationAndTraversal(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "aim-profile-traversal-*")
	if err != nil {
		t.Fatalf("temp dir error: %v", err)
	}
	defer os.RemoveAll(tempDir)

	pm := NewProfileManager(tempDir)
	_, err = pm.EnsureProfile("legit")
	if err != nil {
		t.Fatalf("EnsureProfile failed: %v", err)
	}

	invalidNames := []string{"", ".", "..", "a/b", `a\b`, "../escaped", "/absolute"}

	for _, name := range invalidNames {
		t.Run("EnsureProfile_"+name, func(t *testing.T) {
			if _, err := pm.EnsureProfile(name); err == nil {
				t.Errorf("EnsureProfile(%q) expected error, got nil", name)
			}
		})

		t.Run("RemoveProfile_"+name, func(t *testing.T) {
			if err := pm.RemoveProfile(name); err == nil {
				t.Errorf("RemoveProfile(%q) expected error, got nil", name)
			}
		})
	}

	// Verify that ProfilesRoot and baseDir were NOT deleted
	if _, err := os.Stat(pm.ProfilesRoot()); os.IsNotExist(err) {
		t.Fatalf("ProfilesRoot was deleted by invalid RemoveProfile call")
	}
	if _, err := os.Stat(tempDir); os.IsNotExist(err) {
		t.Fatalf("baseDir was deleted by invalid RemoveProfile call")
	}

	// Verify "legit" profile still exists
	if _, err := os.Stat(pm.ProfileDir("legit")); os.IsNotExist(err) {
		t.Fatalf("legit profile was deleted by invalid RemoveProfile call")
	}
}

func TestProfileManager_ListProfilesForAgent(t *testing.T) {
	baseDir := t.TempDir()
	t.Setenv("AIM_HOME", baseDir)
	pm := NewProfileManager(baseDir)
	_, _ = pm.EnsureProfile("work")
	_, _ = pm.EnsureProfile("personal")
	_, _ = pm.EnsureProfile("bot")

	cfg := config.NewDefaultConfig()
	cfg.AddProfileAgent("work", "agy")
	cfg.AddProfileAgent("work", "claude")
	cfg.AddProfileAgent("personal", "claude")
	// "bot" has no config entry, but we mock credentials for "agy"
	agyToken := filepath.Join(pm.ProfileDir("bot"), ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(agyToken), 0755)
	_ = os.WriteFile(agyToken, []byte("token"), 0600)

	reg := agents.NewRegistry()
	reg.Register(&mockAgentAdapter{name: "agy"})
	reg.Register(&mockAgentAdapter{name: "claude"})

	// 1. List for agy: should return "bot" (detected) and "work" (config)
	agyProfiles, err := pm.ListProfilesForAgent("agy", cfg, reg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(agyProfiles) != 2 || agyProfiles[0] != "bot" || agyProfiles[1] != "work" {
		t.Errorf("expected [bot, work], got %v", agyProfiles)
	}

	// 2. List for claude: should return "personal" and "work"
	claudeProfiles, err := pm.ListProfilesForAgent("claude", cfg, reg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(claudeProfiles) != 2 || claudeProfiles[0] != "personal" || claudeProfiles[1] != "work" {
		t.Errorf("expected [personal, work], got %v", claudeProfiles)
	}

	// 3. List for gemini: should return empty
	gemProfiles, err := pm.ListProfilesForAgent("gemini", cfg, reg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(gemProfiles) != 0 {
		t.Errorf("expected [], got %v", gemProfiles)
	}

	// 4. List with empty agent / "all": returns all 3
	allProfiles, err := pm.ListProfilesForAgent("", cfg, reg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(allProfiles) != 3 {
		t.Errorf("expected 3 profiles, got %v", allProfiles)
	}

	// 5. List with "all": returns all 3
	allProfiles2, err := pm.ListProfilesForAgent("all", cfg, reg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(allProfiles2) != 3 {
		t.Errorf("expected 3 profiles, got %v", allProfiles2)
	}

	// 6. Nil config edge case (detects via credentials only)
	nilCfgProfiles, err := pm.ListProfilesForAgent("agy", nil, reg)
	if err != nil {
		t.Fatalf("unexpected error with nil config: %v", err)
	}
	if len(nilCfgProfiles) != 1 || nilCfgProfiles[0] != "bot" {
		t.Errorf("expected [bot] with nil config, got %v", nilCfgProfiles)
	}

	// 7. Nil registry edge case (matches via config only)
	nilRegProfiles, err := pm.ListProfilesForAgent("agy", cfg, nil)
	if err != nil {
		t.Fatalf("unexpected error with nil registry: %v", err)
	}
	if len(nilRegProfiles) != 1 || nilRegProfiles[0] != "work" {
		t.Errorf("expected [work] with nil registry, got %v", nilRegProfiles)
	}

	// 8. Nil ProfileManager receiver returns nil, nil
	var nilPM *ProfileManager
	nilPMProfiles, err := nilPM.ListProfilesForAgent("agy", cfg, reg)
	if err != nil {
		t.Fatalf("unexpected error with nil ProfileManager: %v", err)
	}
	if nilPMProfiles != nil {
		t.Errorf("expected nil profiles with nil ProfileManager, got %v", nilPMProfiles)
	}

	// 9. Profile configured with [codex] in config, but having claude credentials on disk MUST match claude
	_, _ = pm.EnsureProfile("office")
	cfg.AddProfileAgent("office", "codex") // Config only lists codex
	claudeCreds := filepath.Join(pm.ProfileDir("office"), ".claude", ".credentials.json")
	_ = os.MkdirAll(filepath.Dir(claudeCreds), 0755)
	_ = os.WriteFile(claudeCreds, []byte(`{"claudeAiOauth":{"accessToken":"tok"}}`), 0600)

	claudeMatches, err := pm.ListProfilesForAgent("claude", cfg, reg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	foundOffice := false
	for _, m := range claudeMatches {
		if m == "office" {
			foundOffice = true
			break
		}
	}
	if !foundOffice {
		t.Fatalf("expected profile 'office' to match 'claude' due to valid disk credentials even if config only lists codex")
	}
}

func TestProfileManager_DeleteProfileAndRemoveAgent(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	pm := NewProfileManager(tempDir)
	cfg := config.NewDefaultConfig()

	// 1. Create a shared profile with agy and gemini
	_, err := pm.EnsureProfile("shared")
	if err != nil {
		t.Fatalf("failed to create profile: %v", err)
	}
	cfg.AddProfileAgent("shared", "agy")
	cfg.AddProfileAgent("shared", "gemini")

	// 2. Remove non-existent agent returns error
	_, err = pm.RemoveAgent("shared", "claude", cfg)
	if err == nil {
		t.Errorf("expected error removing non-existent agent from shared profile")
	}

	// 2b. Remove unlinked agent that has on-disk credentials purges those credentials and keeps profile
	codexDir := filepath.Join(pm.ProfileDir("shared"), ".codex")
	if err := os.MkdirAll(codexDir, 0700); err != nil {
		t.Fatalf("failed to create .codex dir: %v", err)
	}
	codexAuth := filepath.Join(codexDir, "auth.json")
	if err := os.WriteFile(codexAuth, []byte(`{"token":"abc"}`), 0600); err != nil {
		t.Fatalf("failed to write codex auth.json: %v", err)
	}
	cleanedUp, err := pm.RemoveAgent("shared", "codex", cfg)
	if err != nil {
		t.Fatalf("unexpected error removing unlinked codex creds: %v", err)
	}
	if cleanedUp {
		t.Errorf("expected cleanedUp=false when configured agents remain")
	}
	if _, err := os.Stat(codexAuth); !os.IsNotExist(err) {
		t.Errorf("expected codex auth.json to be purged, stat err=%v", err)
	}
	if !cfg.HasAgent("shared", "agy") || !cfg.HasAgent("shared", "gemini") {
		t.Errorf("expected agy and gemini to remain in config")
	}

	// 3. Remove non-existent profile returns error
	_, err = pm.RemoveAgent("nonexistent", "agy", cfg)
	if err == nil {
		t.Errorf("expected error removing agent from non-existent profile")
	}

	// 4. Remove agy from shared profile (gemini remains, dir preserved)
	cleanedUp, err = pm.RemoveAgent("shared", "agy", cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cleanedUp {
		t.Errorf("expected cleanedUp=false since gemini remains")
	}
	if cfg.HasAgent("shared", "agy") {
		t.Errorf("expected agy to be removed from config")
	}
	if !cfg.HasAgent("shared", "gemini") {
		t.Errorf("expected gemini to remain in config")
	}
	// Directory must still exist
	if _, err := os.Stat(pm.ProfileDir("shared")); err != nil {
		t.Errorf("expected profile directory to still exist: %v", err)
	}

	// 5. Remove remaining agent gemini (now cleanedUp=true and dir deleted)
	cleanedUp, err = pm.RemoveAgent("shared", "gemini", cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cleanedUp {
		t.Errorf("expected cleanedUp=true when last agent removed")
	}
	if _, err := os.Stat(pm.ProfileDir("shared")); !os.IsNotExist(err) {
		t.Errorf("expected profile directory to be deleted")
	}
	if _, ok := cfg.Profiles["shared"]; ok {
		t.Errorf("expected shared profile config to be deleted")
	}

	// 6. DeleteProfile deletes directly
	_, err = pm.EnsureProfile("direct")
	if err != nil {
		t.Fatalf("failed to create profile: %v", err)
	}
	cfg.AddProfileAgent("direct", "agy")

	if err := pm.DeleteProfile("direct", cfg); err != nil {
		t.Fatalf("unexpected error deleting profile: %v", err)
	}
	if _, err := os.Stat(pm.ProfileDir("direct")); !os.IsNotExist(err) {
		t.Errorf("expected direct profile directory to be deleted")
	}
	if _, ok := cfg.Profiles["direct"]; ok {
		t.Errorf("expected direct profile config to be deleted")
	}

	// 7. Delete non-existent profile returns error
	if err := pm.DeleteProfile("ghost", cfg); err == nil {
		t.Errorf("expected error deleting ghost profile")
	}
}

func TestProfileManager_CloneProfile(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	pm := NewProfileManager(tempDir)
	cfg := config.NewDefaultConfig()

	// 1. Create source profile with files, dotfiles, and token
	srcDir, err := pm.EnsureProfile("src-work")
	if err != nil {
		t.Fatalf("EnsureProfile failed: %v", err)
	}
	cfg.AddProfileAgent("src-work", "agy")
	cfg.AddProfileAgent("src-work", "gemini")

	// Write custom settings file
	settingsFile := filepath.Join(srcDir, "settings.json")
	if err := os.WriteFile(settingsFile, []byte(`{"key": "value"}`), 0644); err != nil {
		t.Fatalf("failed to write settings file: %v", err)
	}

	// Write sensitive token file that should NOT be copied
	tokenDir := filepath.Join(srcDir, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(tokenDir, 0700)
	tokenFile := filepath.Join(tokenDir, "token.json")
	if err := os.WriteFile(tokenFile, []byte(`{"access_token": "secret123"}`), 0600); err != nil {
		t.Fatalf("failed to write token file: %v", err)
	}

	// 2. Clone all agents from src-work to dst-work
	if err := pm.CloneProfile("src-work", "dst-work", "", cfg); err != nil {
		t.Fatalf("CloneProfile failed: %v", err)
	}

	// Check dst-work directory exists
	dstDir := pm.ProfileDir("dst-work")
	if _, err := os.Stat(dstDir); err != nil {
		t.Fatalf("destination profile directory does not exist: %v", err)
	}

	// Check settings.json was copied
	dstSettings := filepath.Join(dstDir, "settings.json")
	if data, err := os.ReadFile(dstSettings); err != nil || string(data) != `{"key": "value"}` {
		t.Errorf("settings file was not copied correctly: err=%v, data=%s", err, string(data))
	}

	// Check token.json was NOT copied
	dstToken := filepath.Join(dstDir, ".gemini", "antigravity-cli", "token.json")
	if _, err := os.Stat(dstToken); !os.IsNotExist(err) {
		t.Errorf("expected token.json NOT to be copied to cloned profile")
	}

	// Check config has both agents
	if !cfg.HasAgent("dst-work", "agy") || !cfg.HasAgent("dst-work", "gemini") {
		t.Errorf("expected dst-work to inherit agents agy and gemini, got %v", cfg.GetProfileAgents("dst-work"))
	}

	// 3. Clone with specific agent only
	if err := pm.CloneProfile("src-work", "dst-agy-only", "agy", cfg); err != nil {
		t.Fatalf("CloneProfile with specific agent failed: %v", err)
	}
	if !cfg.HasAgent("dst-agy-only", "agy") || cfg.HasAgent("dst-agy-only", "gemini") {
		t.Errorf("expected dst-agy-only to only have agy, got %v", cfg.GetProfileAgents("dst-agy-only"))
	}

	// 4. Clone with unassociated agent returns error
	if err := pm.CloneProfile("src-work", "dst-fail", "claude", cfg); err == nil {
		t.Errorf("expected error when cloning with unassociated agent")
	}

	// 5. Clone to existing profile returns error
	if err := pm.CloneProfile("src-work", "dst-work", "", cfg); err == nil {
		t.Errorf("expected error cloning to existing profile")
	}

	// 6. Clone non-existent source profile returns error
	if err := pm.CloneProfile("ghost", "dst-ghost", "", cfg); err == nil {
		t.Errorf("expected error cloning non-existent profile")
	}
}

func TestProfileManager_CloneProfile_UnlinkedOnDiskCredentials(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	pm := NewProfileManager(tempDir)
	cfg := config.NewDefaultConfig()

	srcDir, err := pm.EnsureProfile("src")
	if err != nil {
		t.Fatalf("EnsureProfile failed: %v", err)
	}
	cfg.AddProfileAgent("src", "agy")

	// Add unlinked codex credentials on disk (not listed in cfg.Profiles["src"].Agents)
	codexDir := filepath.Join(srcDir, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"token":"abc"}`), 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	// Should succeed because codex credentials exist on disk
	if err := pm.CloneProfile("src", "dst-codex", "codex", cfg); err != nil {
		t.Fatalf("CloneProfile with unlinked on-disk codex creds failed: %v", err)
	}
	if !cfg.HasAgent("dst-codex", "codex") {
		t.Errorf("expected dst-codex to have codex agent in config")
	}

	// Should still fail for an agent that is neither in config nor on disk
	if err := pm.CloneProfile("src", "dst-missing", "claude", cfg); err == nil {
		t.Errorf("expected error cloning unassociated agent with no on-disk credentials")
	}

	// 7. Clone same source and destination returns error
	if err := pm.CloneProfile("src-work", "src-work", "", cfg); err == nil {
		t.Errorf("expected error cloning profile to itself")
	}

	// 8. Invalid profile names return error
	if err := pm.CloneProfile("src-work", "../bad", "", cfg); err == nil {
		t.Errorf("expected error with traversal in destination name")
	}

	// 9. Verify Env and Args are copied and isolated
	cfg.SetProfileEnv("src-work", map[string]string{
		"GIT_AUTHOR_EMAIL": "cloned@corp.internal",
	})
	cfg.SetProfileArgs("src-work", []string{"--proxy", "http://proxy:8080"})

	if err := pm.CloneProfile("src-work", "dst-with-env", "", cfg); err != nil {
		t.Fatalf("CloneProfile failed: %v", err)
	}

	clonedEnv := cfg.GetProfileEnv("dst-with-env")
	if clonedEnv["GIT_AUTHOR_EMAIL"] != "cloned@corp.internal" {
		t.Errorf("expected cloned profile to have GIT_AUTHOR_EMAIL, got %v", clonedEnv)
	}
	clonedArgs := cfg.GetProfileArgs("dst-with-env")
	if len(clonedArgs) != 2 || clonedArgs[0] != "--proxy" {
		t.Errorf("expected cloned profile to have launch args, got %v", clonedArgs)
	}

	// Mutating cloned profile config should not alter source profile config
	clonedEnv["GIT_AUTHOR_EMAIL"] = "mutated@corp.internal"
	cfg.SetProfileEnv("dst-with-env", clonedEnv)
	if cfg.GetProfileEnv("src-work")["GIT_AUTHOR_EMAIL"] == "mutated@corp.internal" {
		t.Errorf("mutating cloned profile env affected source profile")
	}
}

func TestProfileManager_RenameProfile(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	pm := NewProfileManager(tempDir)
	cfg := config.NewDefaultConfig()
	cfg.DefaultProfile = "alpha"

	// 1. Setup source profile "alpha" with files, sensitive tokens, and config
	srcDir, err := pm.EnsureProfile("alpha")
	if err != nil {
		t.Fatalf("failed to ensure profile: %v", err)
	}

	tokenDir := filepath.Join(srcDir, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(tokenDir, 0700); err != nil {
		t.Fatalf("failed to create token dir: %v", err)
	}
	tokenFile := filepath.Join(tokenDir, "token.json")
	if err := os.WriteFile(tokenFile, []byte(`{"access_token": "secret-token-123"}`), 0600); err != nil {
		t.Fatalf("failed to write token file: %v", err)
	}

	settingsFile := filepath.Join(srcDir, "settings.json")
	if err := os.WriteFile(settingsFile, []byte(`{"theme": "dark"}`), 0644); err != nil {
		t.Fatalf("failed to write settings file: %v", err)
	}

	cfg.AddProfileAgent("alpha", "agy")
	cfg.AddProfileAgent("alpha", "gemini")
	cfg.SetProfileEnv("alpha", map[string]string{"ENV_KEY": "env_val"})
	cfg.SetProfileArgs("alpha", []string{"--custom-flag"})
	if err := config.SaveConfig(cfg); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	// 2. Successful rename: alpha -> beta
	if err := pm.RenameProfile("alpha", "beta", cfg); err != nil {
		t.Fatalf("RenameProfile failed: %v", err)
	}

	// Old directory should not exist
	if _, err := os.Stat(pm.ProfileDir("alpha")); !os.IsNotExist(err) {
		t.Errorf("expected old profile directory 'alpha' to no longer exist")
	}

	// New directory must exist
	dstDir := pm.ProfileDir("beta")
	if _, err := os.Stat(dstDir); err != nil {
		t.Fatalf("expected new profile directory 'beta' to exist: %v", err)
	}

	// Sensitive tokens MUST be preserved on rename
	dstToken := filepath.Join(dstDir, ".gemini", "antigravity-cli", "token.json")
	data, err := os.ReadFile(dstToken)
	if err != nil || !strings.Contains(string(data), "secret-token-123") {
		t.Errorf("expected token.json to be preserved with credentials in renamed profile: %v, data=%s", err, string(data))
	}

	// Settings file must be preserved
	dstSettings := filepath.Join(dstDir, "settings.json")
	if data, err := os.ReadFile(dstSettings); err != nil || string(data) != `{"theme": "dark"}` {
		t.Errorf("expected settings.json to be preserved: %v", err)
	}

	// Config checks
	if cfg.HasAgent("alpha", "agy") || cfg.HasAgent("alpha", "gemini") {
		t.Errorf("old profile 'alpha' should have no agents in config")
	}
	if !cfg.HasAgent("beta", "agy") || !cfg.HasAgent("beta", "gemini") {
		t.Errorf("new profile 'beta' must have agy and gemini in config")
	}
	if cfg.GetProfileEnv("beta")["ENV_KEY"] != "env_val" {
		t.Errorf("expected beta to inherit custom env")
	}
	if len(cfg.GetProfileArgs("beta")) != 1 || cfg.GetProfileArgs("beta")[0] != "--custom-flag" {
		t.Errorf("expected beta to inherit custom launch args")
	}
	if cfg.DefaultProfile != "beta" {
		t.Errorf("expected DefaultProfile to be updated to 'beta', got %q", cfg.DefaultProfile)
	}

	// 3. Error: same source and destination
	if err := pm.RenameProfile("beta", "beta", cfg); err == nil {
		t.Errorf("expected error renaming profile to itself")
	}

	// 4. Error: destination already exists
	_, _ = pm.EnsureProfile("gamma")
	if err := pm.RenameProfile("beta", "gamma", cfg); err == nil {
		t.Errorf("expected error renaming to existing profile 'gamma'")
	}

	// 5. Error: source does not exist
	if err := pm.RenameProfile("non-existent", "delta", cfg); err == nil {
		t.Errorf("expected error renaming non-existent profile")
	}

	// 6. Error: path traversal in names
	if err := pm.RenameProfile("beta", "../escaped", cfg); err == nil {
		t.Errorf("expected error with path traversal in new name")
	}
	if err := pm.RenameProfile("../escaped", "delta", cfg); err == nil {
		t.Errorf("expected error with path traversal in old name")
	}
}

func TestProfileManager_RenameProfile_RollbackOnConfigError(t *testing.T) {
	tempDir := t.TempDir()
	pm := NewProfileManager(tempDir)
	cfg := config.NewDefaultConfig()
	cfg.AddProfileAgent("orig", "agy")
	_, err := pm.EnsureProfile("orig")
	if err != nil {
		t.Fatalf("failed to create profile 'orig': %v", err)
	}

	// Create a regular file so MkdirAll fails when trying to create a directory under it
	blocker := filepath.Join(tempDir, "blocker_file")
	if err := os.WriteFile(blocker, []byte("file"), 0644); err != nil {
		t.Fatalf("failed to create blocker file: %v", err)
	}
	t.Setenv("AIM_HOME", filepath.Join(blocker, "sub"))

	err = pm.RenameProfile("orig", "dst", cfg)
	if err == nil {
		t.Fatalf("expected RenameProfile to fail when SaveConfig fails")
	}

	// Verify in-memory config was rolled back
	if !cfg.HasAgent("orig", "agy") {
		t.Errorf("expected 'orig' to still exist in in-memory config after rollback")
	}
	if cfg.HasAgent("dst", "agy") {
		t.Errorf("expected 'dst' to be removed from in-memory config after rollback")
	}

	// Verify directory on disk was rolled back
	if _, err := os.Stat(pm.ProfileDir("orig")); err != nil {
		t.Errorf("expected 'orig' directory to still exist on disk after rollback: %v", err)
	}
	if _, err := os.Stat(pm.ProfileDir("dst")); !os.IsNotExist(err) {
		t.Errorf("expected 'dst' directory to NOT exist on disk after rollback")
	}
}

func TestProfileManager_ProfileExists(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "aim-profile-exists-*")
	if err != nil {
		t.Fatalf("temp dir error: %v", err)
	}
	defer os.RemoveAll(tempDir)

	t.Setenv("AIM_HOME", tempDir)
	pm := NewProfileManager(tempDir)

	// nil receiver
	var nilPm *ProfileManager
	if nilPm.ProfileExists("work") {
		t.Errorf("expected nil ProfileManager.ProfileExists to return false")
	}

	// empty name
	if pm.ProfileExists("") {
		t.Errorf("expected empty name to return false")
	}

	// non-existent profile
	if pm.ProfileExists("nonexistent") {
		t.Errorf("expected non-existent profile to return false")
	}

	// after EnsureProfile on disk
	if _, err := pm.EnsureProfile("work"); err != nil {
		t.Fatalf("EnsureProfile failed: %v", err)
	}
	if !pm.ProfileExists("work") {
		t.Errorf("expected 'work' to exist after EnsureProfile")
	}

	// profile only in config.json
	cfg := config.NewDefaultConfig()
	cfg.AddProfileAgent("configonly", "agy")
	if err := config.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}
	if !pm.ProfileExists("configonly") {
		t.Errorf("expected 'configonly' profile to exist via config")
	}

	// after removal
	if err := pm.RemoveProfile("work"); err != nil {
		t.Fatalf("RemoveProfile failed: %v", err)
	}
	if pm.ProfileExists("work") {
		t.Errorf("expected 'work' to NOT exist after removal")
	}
}

type mockAgentAdapter struct {
	name string
}

func (m *mockAgentAdapter) Name() string        { return m.name }
func (m *mockAgentAdapter) DisplayName() string { return m.name }
func (m *mockAgentAdapter) Aliases() []string   { return nil }
func (m *mockAgentAdapter) BinaryName() string  { return m.name }
func (m *mockAgentAdapter) HasCredentials(profileDir string) bool {
	if m.name == "agy" {
		p := filepath.Join(profileDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
		fi, err := os.Stat(p)
		return err == nil && fi.Size() > 0
	}
	if m.name == "claude" {
		p := filepath.Join(profileDir, ".claude", ".credentials.json")
		fi, err := os.Stat(p)
		return err == nil && fi.Size() > 0
	}
	return false
}
func (m *mockAgentAdapter) Login(ctx context.Context, profileName, profileDir string) error {
	return nil
}
func (m *mockAgentAdapter) PrepareEnv(ctx context.Context, profileName, profileDir string) (agents.LaunchEnv, error) {
	return agents.LaunchEnv{}, nil
}
func (m *mockAgentAdapter) Doctor(ctx context.Context, profileName, profileDir string) []agents.DiagnosticResult {
	return nil
}
func (m *mockAgentAdapter) GetUsage(ctx context.Context, profileName, profileDir string) (*usage.Report, error) {
	return nil, nil
}

func TestCloneProfile_CopiesMCPGlobal(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AIM_HOME", base)
	pm := NewProfileManager(base)
	_, _ = pm.EnsureProfile("src")
	off := false
	cfg := &config.Config{Profiles: map[string]config.ProfileConfig{"src": {MCPGlobal: &off}}}
	if err := pm.CloneProfile("src", "dst", "", cfg); err != nil {
		t.Fatal(err)
	}
	got := cfg.Profiles["dst"].MCPGlobal
	if got == nil || *got || got == cfg.Profiles["src"].MCPGlobal {
		t.Fatalf("clone must copy mcp_global by value, got %v", got)
	}
}

func TestCloneProfile_CopiesPluginsGlobal(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AIM_HOME", base)
	pm := NewProfileManager(base)
	_, _ = pm.EnsureProfile("src")
	off := false
	cfg := &config.Config{Profiles: map[string]config.ProfileConfig{"src": {PluginsGlobal: &off}}}
	if err := pm.CloneProfile("src", "dst", "", cfg); err != nil {
		t.Fatal(err)
	}
	got := cfg.Profiles["dst"].PluginsGlobal
	if got == nil || *got || got == cfg.Profiles["src"].PluginsGlobal {
		t.Fatalf("clone must copy plugins_global by value, got %v", got)
	}
}

func TestMergeStateStore_DefaultsUnderStateDir(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AIM_HOME", base)
	if got := NewProfileManager(base).MergeStateStore().Dir; got != filepath.Join(base, "profile-merge") {
		t.Fatalf("default store = %s", got)
	}
}

type stubSessionChecker struct {
	active bool
	agents []string
	err    error
}

func (s *stubSessionChecker) ActiveSessions(profileName string) ([]string, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.agents, nil
}

func TestProfileManager_SessionCheckerMock(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AIM_HOME", base)
	cfg := config.NewDefaultConfig()

	checker := &stubSessionChecker{agents: nil}
	pm := NewProfileManager(base, checker)
	_, err := pm.EnsureProfile("work")
	if err != nil {
		t.Fatal(err)
	}

	// Should succeed when no active sessions
	if err := pm.refuseIfRunning("work"); err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	// When active sessions exist, should refuse with agent name
	checker.agents = []string{"codex"}
	if err := pm.DeleteProfile("work", cfg); err == nil || !strings.Contains(err.Error(), "running codex session") {
		t.Fatalf("expected refusal with codex session, got %v", err)
	}
}

func TestProfileManager_StatuslineGlobalIntegration(t *testing.T) {
	tempDir := t.TempDir()
	hostHome := filepath.Join(tempDir, "host")
	aimHome := filepath.Join(tempDir, "aim")
	t.Setenv("AIM_REAL_HOME", hostHome)
	t.Setenv("HOME", hostHome)
	t.Setenv("AIM_HOME", aimHome)

	// Create host statusline directories
	for _, sl := range []string{
		filepath.Join(".config", "cxstatusline"),
		filepath.Join(".config", "agstatusline"),
		filepath.Join(".config", "ccstatusline"),
	} {
		hostDir := filepath.Join(hostHome, sl)
		if err := os.MkdirAll(hostDir, 0755); err != nil {
			t.Fatalf("failed to create host statusline dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(hostDir, "settings.json"), []byte(`{}`), 0644); err != nil {
			t.Fatalf("failed to write host settings: %v", err)
		}
	}

	fl := false
	cfg := config.NewDefaultConfig()
	cfg.Profiles["isolated"] = config.ProfileConfig{
		StatuslineGlobal: &fl,
	}
	cfg.Profiles["standard"] = config.ProfileConfig{}
	if err := config.SaveConfig(cfg); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	checker := &stubSessionChecker{}
	pm := NewProfileManager(aimHome, checker)

	// 1. EnsureProfile for "isolated" should NOT contain statusline symlinks
	isoDir, err := pm.EnsureProfile("isolated")
	if err != nil {
		t.Fatalf("EnsureProfile isolated failed: %v", err)
	}
	for _, sl := range []string{
		filepath.Join(".config", "cxstatusline"),
		filepath.Join(".config", "agstatusline"),
		filepath.Join(".config", "ccstatusline"),
	} {
		target := filepath.Join(isoDir, sl)
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Errorf("expected %s NOT to exist in isolated profile", sl)
		}
	}

	// 2. EnsureProfile for "standard" SHOULD share statusline directories with host
	stdDir, err := pm.EnsureProfile("standard")
	if err != nil {
		t.Fatalf("EnsureProfile standard failed: %v", err)
	}
	for _, sl := range []string{
		filepath.Join(".config", "cxstatusline"),
		filepath.Join(".config", "agstatusline"),
		filepath.Join(".config", "ccstatusline"),
	} {
		assertSharedWithHost(t, stdDir, hostHome, sl)
	}

	// 3. Toggle standard to disabled, run EnsureAllProfilesDotfiles, symlinks should be removed
	cfg.Profiles["standard"] = config.ProfileConfig{
		StatuslineGlobal: &fl,
	}
	if err := config.SaveConfig(cfg); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}
	if err := pm.EnsureAllProfilesDotfiles(); err != nil {
		t.Fatalf("EnsureAllProfilesDotfiles failed: %v", err)
	}
	for _, sl := range []string{
		filepath.Join(".config", "cxstatusline"),
		filepath.Join(".config", "agstatusline"),
		filepath.Join(".config", "ccstatusline"),
	} {
		target := filepath.Join(stdDir, sl)
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed from standard profile after disabling: %v", sl, err)
		}
	}
}

func TestCloneProfile_PreservesStatuslineGlobal(t *testing.T) {
	tempDir := t.TempDir()
	hostHome := filepath.Join(tempDir, "host")
	aimHome := filepath.Join(tempDir, "aim")
	t.Setenv("AIM_REAL_HOME", hostHome)
	t.Setenv("HOME", hostHome)
	t.Setenv("AIM_HOME", aimHome)

	// Create host statusline directories
	for _, sl := range []string{
		filepath.Join(".config", "cxstatusline"),
		filepath.Join(".config", "agstatusline"),
		filepath.Join(".config", "ccstatusline"),
	} {
		hostDir := filepath.Join(hostHome, sl)
		_ = os.MkdirAll(hostDir, 0755)
		_ = os.WriteFile(filepath.Join(hostDir, "settings.json"), []byte(`{}`), 0644)
	}

	fl := false
	cfg := config.NewDefaultConfig()
	cfg.Profiles["src-isolated"] = config.ProfileConfig{
		StatuslineGlobal: &fl,
	}
	if err := config.SaveConfig(cfg); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	checker := &stubSessionChecker{}
	pm := NewProfileManager(aimHome, checker)
	if _, err := pm.EnsureProfile("src-isolated"); err != nil {
		t.Fatalf("EnsureProfile failed: %v", err)
	}

	// Clone "src-isolated" to "dst-clone"
	if err := pm.CloneProfile("src-isolated", "dst-clone", "", cfg); err != nil {
		t.Fatalf("CloneProfile failed: %v", err)
	}

	// Verify cfg preserved StatuslineGlobal
	reloaded, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("failed to reload config: %v", err)
	}
	dstProf, ok := reloaded.Profiles["dst-clone"]
	if !ok {
		t.Fatalf("dst-clone profile not found in config")
	}
	if dstProf.StatuslineGlobal == nil || *dstProf.StatuslineGlobal != false {
		t.Fatalf("expected dst-clone to have StatuslineGlobal=false, got %v", dstProf.StatuslineGlobal)
	}

	// Verify cloned profile has no statusline symlinks
	cloneDir := pm.ProfileDir("dst-clone")
	for _, sl := range []string{
		filepath.Join(".config", "cxstatusline"),
		filepath.Join(".config", "agstatusline"),
		filepath.Join(".config", "ccstatusline"),
	} {
		target := filepath.Join(cloneDir, sl)
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Errorf("expected %s NOT to exist in cloned isolated profile", sl)
		}
	}
}

func TestCleanStatuslineSymlinksIfDisabled_PreservesCustomDir(t *testing.T) {
	tempDir := t.TempDir()
	hostHome := filepath.Join(tempDir, "host")
	aimHome := filepath.Join(tempDir, "aim")
	t.Setenv("AIM_REAL_HOME", hostHome)
	t.Setenv("HOME", hostHome)
	t.Setenv("AIM_HOME", aimHome)

	fl := false
	cfg := config.NewDefaultConfig()
	cfg.Profiles["custom-prof"] = config.ProfileConfig{
		StatuslineGlobal: &fl,
	}
	if err := config.SaveConfig(cfg); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	checker := &stubSessionChecker{}
	pm := NewProfileManager(aimHome, checker)
	profDir, err := pm.EnsureProfile("custom-prof")
	if err != nil {
		t.Fatalf("EnsureProfile failed: %v", err)
	}

	// Create a real directory with custom user settings.json in the profile
	customAgDir := filepath.Join(profDir, ".config", "agstatusline")
	if err := os.MkdirAll(customAgDir, 0755); err != nil {
		t.Fatalf("failed to create custom agstatusline dir: %v", err)
	}
	customSettings := filepath.Join(customAgDir, "settings.json")
	if err := os.WriteFile(customSettings, []byte(`{"custom":"user-profile-statusline"}`), 0644); err != nil {
		t.Fatalf("failed to write custom settings: %v", err)
	}

	// Call EnsureAllProfilesDotfiles (which triggers cleanStatuslineSymlinksIfDisabled)
	if err := pm.EnsureAllProfilesDotfiles(); err != nil {
		t.Fatalf("EnsureAllProfilesDotfiles failed: %v", err)
	}

	// Verify the custom settings.json was NOT deleted
	data, err := os.ReadFile(customSettings)
	if err != nil {
		t.Fatalf("custom settings.json was deleted! Data loss bug: %v", err)
	}
	if string(data) != `{"custom":"user-profile-statusline"}` {
		t.Fatalf("custom settings.json content altered: %s", string(data))
	}
}

func TestProfileManager_CloneAndMoveCursorIsolation(t *testing.T) {
	base := t.TempDir()
	host := t.TempDir()
	t.Setenv("AIM_HOME", base)
	t.Setenv("AIM_REAL_HOME", host)
	t.Setenv("HOME", host)
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")

	pm := NewProfileManager(base)
	srcDir, err := pm.EnsureProfile("src")
	if err != nil {
		t.Fatalf("EnsureProfile: %v", err)
	}
	mustWrite := func(rel, content string) {
		p := filepath.Join(srcDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	mustWrite(".codex/auth.json", `{"access_token":"secret"}`)
	mustWrite(".claude/auth.json", `{"oauth":"secret"}`)
	mustWrite(".claude/.claude.json", `{"oauthAccount":{"emailAddress":"a@b.com"}}`)
	mustWrite(".cursor/user-data/User/globalStorage/state.vscdb", "sqlite-cursor")
	mustWrite(".cursor/extensions/ext.txt", "ext-data")
	mustWrite(".aim-logged-out", "logged-out")
	mustWrite(".codex/config.toml", "model = \"gpt-5\"\n")

	cfg := config.NewDefaultConfig()
	cfg.Profiles["src"] = config.ProfileConfig{Agents: []string{"codex", "claude", "cursor"}}

	if err := pm.CloneProfile("src", "clone-clean", "", cfg); err != nil {
		t.Fatalf("CloneProfile: %v", err)
	}
	cloneDir := pm.ProfileDir("clone-clean")
	for _, secretRel := range []string{
		".codex/auth.json",
		".claude/auth.json",
		".claude/.claude.json",
		".cursor/user-data/User/globalStorage/state.vscdb",
		".aim-logged-out",
	} {
		if _, err := os.Stat(filepath.Join(cloneDir, secretRel)); !os.IsNotExist(err) {
			t.Fatalf("CloneProfile leaked sensitive file %s", secretRel)
		}
	}

	if err := pm.MoveAgent("cursor", "src", "cursor-dst", false, cfg, nil); err != nil {
		t.Fatalf("MoveAgent cursor: %v", err)
	}
	dstDB := filepath.Join(pm.ProfileDir("cursor-dst"), ".cursor", "user-data", "User", "globalStorage", "state.vscdb")
	if _, err := os.Stat(dstDB); err != nil {
		t.Fatalf("MoveAgent did not move Cursor state.vscdb: %v", err)
	}
}
