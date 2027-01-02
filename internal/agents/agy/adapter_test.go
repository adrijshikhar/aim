package agy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/profile"
	"github.com/aim-cli/aim/internal/usage"
)

func TestAgyMetadata(t *testing.T) {
	adapter := NewAdapter()
	if adapter.Name() != "agy" {
		t.Errorf("expected Name to be 'agy', got '%s'", adapter.Name())
	}
	if adapter.DisplayName() != "Antigravity CLI" {
		t.Errorf("expected DisplayName to be 'Antigravity CLI', got '%s'", adapter.DisplayName())
	}
	if len(adapter.Aliases()) != 1 || adapter.Aliases()[0] != "antigravity" {
		t.Errorf("expected Aliases to contain 'antigravity', got %v", adapter.Aliases())
	}
	if adapter.BinaryName() != "agy" {
		t.Errorf("expected BinaryName to be 'agy', got '%s'", adapter.BinaryName())
	}
}

func TestAgyPrepareEnv(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "aim-agy-test-*")
	if err != nil {
		t.Fatalf("temp dir error: %v", err)
	}
	defer os.RemoveAll(tempDir)

	// Set GEMINI_CLI_HOME to verify it gets stripped by PrepareEnv
	t.Setenv("GEMINI_CLI_HOME", "/some/unwanted/path")

	adapter := NewAdapter()
	launchEnv, err := adapter.PrepareEnv(t.Context(), "work", tempDir)
	if err != nil {
		t.Fatalf("PrepareEnv failed: %v", err)
	}

	if launchEnv.Env["HOME"] != tempDir {
		t.Errorf("expected HOME to be %s, got %s", tempDir, launchEnv.Env["HOME"])
	}
	if _, exists := launchEnv.Env["SSH_CONNECTION"]; exists {
		t.Errorf("expected SSH_CONNECTION to be omitted when credentials missing to enable browser auto-open")
	}

	// Now write token into tempDir and verify SSH_CONNECTION is set
	tokenFile := filepath.Join(tempDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(tokenFile), 0700)
	_ = os.WriteFile(tokenFile, []byte(`{"token":{"access_token":"mock"}}`), 0600)

	launchEnvWithCreds, err := adapter.PrepareEnv(t.Context(), "work", tempDir)
	if err != nil {
		t.Fatalf("PrepareEnv with creds failed: %v", err)
	}
	if launchEnvWithCreds.Env["SSH_CONNECTION"] != "127.0.0.1 50000 127.0.0.1 22" {
		t.Errorf("expected SSH_CONNECTION to be set when credentials exist, got %s", launchEnvWithCreds.Env["SSH_CONNECTION"])
	}
	if _, exists := launchEnv.Env["SSH_CLIENT"]; exists {
		t.Errorf("expected SSH_CLIENT to be deleted from launch environment")
	}
	if _, exists := launchEnv.Env["SSH_TTY"]; exists {
		t.Errorf("expected SSH_TTY to be deleted from launch environment")
	}
	if launchEnv.Env["AIM_AGENT"] != "agy" {
		t.Errorf("expected AIM_AGENT to be 'agy', got '%s'", launchEnv.Env["AIM_AGENT"])
	}
	if launchEnv.Env["AIM_PROFILE"] != "work" {
		t.Errorf("expected AIM_PROFILE to be 'work', got '%s'", launchEnv.Env["AIM_PROFILE"])
	}
	if _, exists := launchEnv.Env["GEMINI_CLI_HOME"]; exists {
		t.Errorf("expected GEMINI_CLI_HOME to be deleted from launch environment")
	}

	tokenDir := filepath.Join(tempDir, ".gemini", "antigravity-cli")
	fi, err := os.Stat(tokenDir)
	if err != nil || !fi.IsDir() {
		t.Errorf("expected .gemini/antigravity-cli directory to be created")
	}
}

func TestAgyTokenPath(t *testing.T) {
	adapter := NewAdapter()
	expected := filepath.Join("/fake/profile", ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if got := adapter.TokenPath("/fake/profile"); got != expected {
		t.Errorf("expected TokenPath %s, got %s", expected, got)
	}
}

func TestAgyDoctor(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "aim-doctor-test-*")
	if err != nil {
		t.Fatalf("temp dir error: %v", err)
	}
	defer os.RemoveAll(tempDir)

	adapter := NewAdapter()

	// Scenario 1: Missing token file
	results := adapter.Doctor(context.Background(), "work", tempDir)
	var tokenResultFound bool
	for _, r := range results {
		if r.Category == "Token" {
			tokenResultFound = true
			if r.Status != "FAIL" {
				t.Errorf("expected Token status FAIL for missing token, got %s", r.Status)
			}
			if !strings.Contains(r.Message, "Missing token file") {
				t.Errorf("unexpected message for missing token: %s", r.Message)
			}
		}
	}
	if !tokenResultFound {
		t.Fatalf("Token category not found in doctor results")
	}

	// Scenario 2: Corrupt token file (invalid json)
	tokFile := adapter.TokenPath(tempDir)
	if err := os.MkdirAll(filepath.Dir(tokFile), 0700); err != nil {
		t.Fatalf("failed to create token dir: %v", err)
	}
	if err := os.WriteFile(tokFile, []byte("invalid json"), 0600); err != nil {
		t.Fatalf("failed to write corrupt token: %v", err)
	}

	results = adapter.Doctor(context.Background(), "work", tempDir)
	for _, r := range results {
		if r.Category == "Token" {
			if r.Status != "FAIL" {
				t.Errorf("expected FAIL for corrupt token JSON, got %s", r.Status)
			}
		}
	}

	// Scenario 3: Corrupt token file (valid json, but empty refresh_token)
	emptyRefresh := map[string]any{
		"token": map[string]any{
			"access_token":  "access123",
			"refresh_token": "",
		},
	}
	data, _ := json.Marshal(emptyRefresh)
	if err := os.WriteFile(tokFile, data, 0600); err != nil {
		t.Fatalf("failed to write empty refresh token: %v", err)
	}

	results = adapter.Doctor(context.Background(), "work", tempDir)
	for _, r := range results {
		if r.Category == "Token" {
			if r.Status != "FAIL" {
				t.Errorf("expected FAIL for missing refresh_token, got %s", r.Status)
			}
		}
	}

	// Scenario 4: Valid token but expired access token
	pastTime := time.Now().Add(-10 * time.Minute)
	validExpired := map[string]any{
		"token": map[string]any{
			"access_token":  "expired_acc",
			"refresh_token": "valid_ref",
			"expiry":        pastTime.Format(time.RFC3339),
		},
	}
	data, _ = json.Marshal(validExpired)
	if err := os.WriteFile(tokFile, data, 0600); err != nil {
		t.Fatalf("failed to write valid expired token: %v", err)
	}

	results = adapter.Doctor(context.Background(), "work", tempDir)
	for _, r := range results {
		if r.Category == "Token" {
			if r.Status != "OK" {
				t.Errorf("expected OK for expired access token with valid refresh_token, got %s", r.Status)
			}
			if !strings.Contains(r.Message, "expired") || !strings.Contains(r.Message, "ready for auto-refresh") {
				t.Errorf("unexpected message for expired token: %s", r.Message)
			}
		}
	}

	// Scenario 5: Valid token with future expiry
	futureTime := time.Now().Add(45 * time.Minute)
	validFuture := map[string]any{
		"token": map[string]any{
			"access_token":  "valid_acc",
			"refresh_token": "valid_ref",
			"expiry":        futureTime.Format(time.RFC3339),
		},
	}
	data, _ = json.Marshal(validFuture)
	if err := os.WriteFile(tokFile, data, 0600); err != nil {
		t.Fatalf("failed to write valid future token: %v", err)
	}

	results = adapter.Doctor(context.Background(), "work", tempDir)
	for _, r := range results {
		if r.Category == "Token" {
			if r.Status != "OK" {
				t.Errorf("expected OK for valid future token, got %s", r.Status)
			}
			if !strings.Contains(r.Message, "valid for") {
				t.Errorf("unexpected message for future token: %s", r.Message)
			}
		}
	}
}

func TestAntigravityAdapter_HasCredentials(t *testing.T) {
	adapter := NewAdapter()
	tmpDir := t.TempDir()

	// 1. Not present
	if adapter.HasCredentials(tmpDir) {
		t.Errorf("expected HasCredentials to be false on empty profile")
	}

	// 2. Present but empty file
	tokenPath := adapter.TokenPath(tmpDir)
	_ = os.MkdirAll(filepath.Dir(tokenPath), 0755)
	_ = os.WriteFile(tokenPath, []byte(""), 0600)
	if adapter.HasCredentials(tmpDir) {
		t.Errorf("expected HasCredentials to be false on empty token file")
	}

	// 3. Valid token file
	_ = os.WriteFile(tokenPath, []byte(`{"access_token":"valid"}`), 0600)
	if !adapter.HasCredentials(tmpDir) {
		t.Errorf("expected HasCredentials to be true on valid token file")
	}

	// 4. Directory instead of file
	dirProfile := t.TempDir()
	dirTokenPath := adapter.TokenPath(dirProfile)
	_ = os.MkdirAll(dirTokenPath, 0755)
	if adapter.HasCredentials(dirProfile) {
		t.Errorf("expected HasCredentials to be false when token path is a directory")
	}

	// 5. Corrupt token file with trailing extra brace (read-only recognition, no disk write)
	corruptProfile := t.TempDir()
	corruptTokenPath := adapter.TokenPath(corruptProfile)
	_ = os.MkdirAll(filepath.Dir(corruptTokenPath), 0755)
	_ = os.WriteFile(corruptTokenPath, []byte("{\"access_token\":\"valid\"}}\n"), 0600)
	if !adapter.HasCredentials(corruptProfile) {
		t.Errorf("expected HasCredentials to return true for repairable token JSON")
	}
	repairedContent, _ := os.ReadFile(corruptTokenPath)
	if string(repairedContent) != "{\"access_token\":\"valid\"}}\n" {
		t.Errorf("expected HasCredentials to remain read-only on disk, got %q", string(repairedContent))
	}

	// 6. Google Application Default Credentials (ADC)
	adcProfile := t.TempDir()
	adcPath := filepath.Join(adcProfile, ".config", "gcloud", "application_default_credentials.json")
	_ = os.MkdirAll(filepath.Dir(adcPath), 0755)
	_ = os.WriteFile(adcPath, []byte(`{"client_id":"test","client_secret":"test"}`), 0600)
	if !adapter.HasCredentials(adcProfile) {
		t.Errorf("expected HasCredentials to be true when ADC exists")
	}

	// 7. Auto-seed personal profile from host token
	fakeHome := t.TempDir()
	t.Setenv("AIM_REAL_HOME", fakeHome)
	hostTokenPath := filepath.Join(fakeHome, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.MkdirAll(filepath.Dir(hostTokenPath), 0755)
	_ = os.WriteFile(hostTokenPath, []byte(`{"token":{"access_token":"seeded_tok"}}`), 0600)

	personalProfileDir := filepath.Join(t.TempDir(), "personal")
	_ = os.MkdirAll(personalProfileDir, 0755)
	if !adapter.SeedDefaultCredentials("personal", personalProfileDir) {
		t.Errorf("expected SeedDefaultCredentials to return true for 'personal'")
	}
	if !adapter.HasCredentials(personalProfileDir) {
		t.Errorf("expected HasCredentials to be true after seeding")
	}
	seededToken, sErr := os.ReadFile(adapter.TokenPath(personalProfileDir))
	if sErr != nil || !strings.Contains(string(seededToken), "seeded_tok") {
		t.Errorf("expected token to be seeded into personal profile, got err: %v, content: %s", sErr, string(seededToken))
	}

	// 8. HasCredentials remains read-only for unseeded "p" profile; explicit SeedDefaultCredentials seeds it.
	pProfileDir := filepath.Join(t.TempDir(), "p")
	_ = os.MkdirAll(pProfileDir, 0755)
	if adapter.HasCredentials(pProfileDir) {
		t.Errorf("expected HasCredentials to stay read-only and return false before explicit seeding")
	}
	if !adapter.SeedDefaultCredentials("p", pProfileDir) {
		t.Errorf("expected SeedDefaultCredentials to seed 'p' profile cleanly")
	}
	pToken, pErr := os.ReadFile(adapter.TokenPath(pProfileDir))
	if pErr != nil || !strings.Contains(string(pToken), "seeded_tok") {
		t.Errorf("expected token to be seeded into 'p' profile, got err: %v, content: %s", pErr, string(pToken))
	}
	// Logged-out "p" profile must not be re-seeded.
	if err := profile.MarkAgentLoggedOut(pProfileDir, "agy"); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(adapter.TokenPath(pProfileDir))
	if adapter.SeedDefaultCredentials("p", pProfileDir) {
		t.Errorf("expected SeedDefaultCredentials NOT to re-seed an explicitly logged-out profile")
	}

	// 9. Profile not eligible for auto-seeding when multiple profiles exist
	fakeAimHome := t.TempDir()
	t.Setenv("AIM_HOME", fakeAimHome)
	multiCfg := config.NewDefaultConfig()
	multiCfg.Profiles["p"] = config.ProfileConfig{}
	multiCfg.Profiles["rs"] = config.ProfileConfig{}
	multiCfg.DefaultProfile = "p"
	_ = config.SaveConfig(multiCfg)

	rsProfileDir := filepath.Join(t.TempDir(), "rs")
	_ = os.MkdirAll(rsProfileDir, 0755)
	if adapter.SeedDefaultCredentials("rs", rsProfileDir) {
		t.Errorf("expected SeedDefaultCredentials to return false for non-default profile 'rs'")
	}
	if adapter.HasCredentials(rsProfileDir) {
		t.Errorf("expected HasCredentials to be false for unauthenticated 'rs' profile")
	}

	// 10. Auto-seeding from macOS Keychain when host token file is missing
	noFileHome := t.TempDir()
	t.Setenv("AIM_REAL_HOME", noFileHome)
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")
	keychainProfileDir := filepath.Join(t.TempDir(), "personal")
	_ = os.MkdirAll(keychainProfileDir, 0755)

	// Harvest will fail without keychain mock, but adapter shouldn't crash
	_ = adapter.SeedDefaultCredentials("personal", keychainProfileDir)
}

func TestAntigravityAdapter_DoctorADC(t *testing.T) {
	adapter := NewAdapter()
	adcProfile := t.TempDir()
	adcPath := filepath.Join(adcProfile, ".config", "gcloud", "application_default_credentials.json")
	_ = os.MkdirAll(filepath.Dir(adcPath), 0755)
	_ = os.WriteFile(adcPath, []byte(`{"client_id":"test"}`), 0600)

	results := adapter.Doctor(context.Background(), "adc_prof", adcProfile)
	foundADC := false
	for _, r := range results {
		if r.Category == "Token" && r.Status == "OK" && strings.Contains(r.Message, "ADC") {
			foundADC = true
			break
		}
	}
	if !foundADC {
		t.Errorf("expected Doctor to report OK for ADC credentials, got: %+v", results)
	}
}

func TestAntigravityAdapterGetUsageNoCredentials(t *testing.T) {
	adapter := NewAdapter()
	tmpDir, err := os.MkdirTemp("", "aim-agy-usage-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	rep, err := adapter.GetUsage(context.Background(), "test_prof", tmpDir)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if rep.Status != usage.StatusUnknown {
		t.Errorf("expected StatusUnknown when no credentials exist, got %s", rep.Status)
	}
}

func TestParseAgyUsageTSV(t *testing.T) {
	tsv := "Gemini Models\tWeekly Limit Remaining\t80%\t2026-09-15T18:53:30Z\n" +
		"Gemini Models\tFive Hour Limit Remaining\t95%\t2026-09-09T13:37:30Z\n" +
		"Claude and GPT models\tWeekly Limit Remaining\t84%\t2026-09-16T05:20:19Z\n" +
		"Claude and GPT models\tFive Hour Limit Remaining\t100%\t2026-09-09T16:09:10Z\n"

	windows := ParseUsageTSV(tsv)
	if len(windows) != 4 {
		t.Fatalf("expected 4 windows, got %d", len(windows))
	}
	if windows[0].RemainingPct != 80 || windows[1].RemainingPct != 95 {
		t.Errorf("incorrect percentages parsed: %+v", windows)
	}
}

func TestParseAgyUsageTSV_EdgeCases(t *testing.T) {
	tsv := "\n" + // empty line
		"OnlyOneColumn\n" +
		"Two\tColumns\n" +
		"Bad\tPct\tnotanumber%\n" +
		"Valid\tNoDate\t50%\n" +
		"Valid\tInvalidDate\t60%\tnot-a-date\n" +
		"Valid\tPastDate\t70%\t2000-01-01T00:00:00Z\n" +
		"Gemini Models\tFive Hour Limit Remaining\tdisabled\t\n"

	windows := ParseUsageTSV(tsv)
	if len(windows) != 4 {
		t.Fatalf("expected 4 valid windows, got %d", len(windows))
	}

	if windows[0].Name != "NoDate" || windows[0].RemainingPct != 50 {
		t.Errorf("unexpected window 0: %+v", windows[0])
	}
	if windows[1].Name != "InvalidDate" || windows[1].RemainingPct != 60 {
		t.Errorf("unexpected window 1: %+v", windows[1])
	}
	if windows[2].Name != "PastDate" || windows[2].RemainingPct != 70 {
		t.Errorf("unexpected window 2: %+v", windows[2])
	}
	if windows[2].ResetsIn != 0 {
		t.Errorf("expected past date to have ResetsIn = 0, got %v", windows[2].ResetsIn)
	}
	if windows[3].Name != "Five Hour Limit Remaining" || windows[3].RemainingPct != 0 {
		t.Errorf("expected disabled window to have RemainingPct = 0, got %+v", windows[3])
	}
}

func TestAntigravityAdapterGetUsage_CommandFailureAndFallback(t *testing.T) {
	adapter := NewAdapter()
	tmpDir := t.TempDir()

	// Add valid token so HasCredentials is true
	tokenPath := adapter.TokenPath(tmpDir)
	_ = os.MkdirAll(filepath.Dir(tokenPath), 0700)
	_ = os.WriteFile(tokenPath, []byte(`{"access_token":"dummy"}`), 0600)

	// Create a dummy bin dir with a failing agy binary
	binDir := t.TempDir()
	failingScript := filepath.Join(binDir, "agy")
	scriptContent := "#!/bin/sh\nexit 1\n"
	if err := os.WriteFile(failingScript, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Case 1: command fails, no conversation_summaries.db
	rep, err := adapter.GetUsage(context.Background(), "test_prof", tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rep.Status != usage.StatusUnknown {
		t.Errorf("expected StatusUnknown, got %s", rep.Status)
	}
	if rep.Summary != "Offline" {
		t.Errorf("expected summary 'Offline', got '%s'", rep.Summary)
	}
	if rep.Error == "" {
		t.Errorf("expected non-empty error")
	}

	// Case 2: command fails, conversation_summaries.db exists
	dbPath := filepath.Join(tmpDir, ".gemini", "antigravity-cli", "conversation_summaries.db")
	_ = os.WriteFile(dbPath, []byte("sqlite content"), 0644)

	rep2, err := adapter.GetUsage(context.Background(), "test_prof", tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rep2.Summary != "Offline (local session cache present)" {
		t.Errorf("expected 'Offline (local session cache present)', got '%s'", rep2.Summary)
	}
}

func TestAntigravityAdapterGetUsage_Timeout(t *testing.T) {
	adapter := NewAdapter()
	tmpDir := t.TempDir()

	tokenPath := adapter.TokenPath(tmpDir)
	_ = os.MkdirAll(filepath.Dir(tokenPath), 0700)
	_ = os.WriteFile(tokenPath, []byte(`{"access_token":"dummy"}`), 0600)

	binDir := t.TempDir()
	hangingScript := filepath.Join(binDir, "agy")
	scriptContent := "#!/bin/sh\nsleep 5\n"
	if err := os.WriteFile(hangingScript, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	rep, err := adapter.GetUsage(ctx, "test_prof", tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rep.Status != usage.StatusUnknown {
		t.Errorf("expected StatusUnknown, got %s", rep.Status)
	}
	if rep.Error != "timeout" {
		t.Errorf("expected error 'timeout', got '%s'", rep.Error)
	}
	if rep.Summary != "Quota request timed out" {
		t.Errorf("expected summary 'Quota request timed out', got '%s'", rep.Summary)
	}
}

func TestAntigravityAdapterGetUsage_StderrTimeout(t *testing.T) {
	adapter := NewAdapter()
	tmpDir := t.TempDir()

	tokenPath := adapter.TokenPath(tmpDir)
	_ = os.MkdirAll(filepath.Dir(tokenPath), 0700)
	_ = os.WriteFile(tokenPath, []byte(`{"access_token":"dummy"}`), 0600)

	binDir := t.TempDir()
	failingScript := filepath.Join(binDir, "agy")
	// Binary logs "network timeout: failed to reach API" to stderr and exits 1
	scriptContent := "#!/bin/sh\necho 'network timeout: failed to reach API' >&2\nexit 1\n"
	if err := os.WriteFile(failingScript, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	rep, err := adapter.GetUsage(context.Background(), "test_prof", tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rep.Status != usage.StatusUnknown {
		t.Errorf("expected StatusUnknown, got %s", rep.Status)
	}
	if rep.Error != "timeout" {
		t.Errorf("expected error 'timeout', got '%s'", rep.Error)
	}
	if rep.Summary != "Quota request timed out" {
		t.Errorf("expected summary 'Quota request timed out', got '%s'", rep.Summary)
	}
}

func TestAntigravityAdapterGetUsage_Success(t *testing.T) {
	adapter := NewAdapter()
	tmpDir := t.TempDir()

	// Add valid token
	tokenPath := adapter.TokenPath(tmpDir)
	_ = os.MkdirAll(filepath.Dir(tokenPath), 0700)
	_ = os.WriteFile(tokenPath, []byte(`{"access_token":"dummy"}`), 0600)

	// Create a dummy mock script for agy
	binDir := t.TempDir()
	mockScript := filepath.Join(binDir, "agy")
	scriptContent := `#!/bin/sh
if [ "$2" = "/usage" ]; then
    printf "Gemini Models\tFive Hour Limit Remaining\t85%%\t2030-01-01T00:00:00Z\n"
    printf "Claude and GPT models\tWeekly Limit Remaining\t92%%\t2030-01-07T00:00:00Z\n"
elif [ "$2" = "/credits" ]; then
    printf "Credits Remaining\t250\n"
fi
`
	if err := os.WriteFile(mockScript, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	rep, err := adapter.GetUsage(context.Background(), "work", tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rep.Agent != "agy" {
		t.Errorf("expected agent 'agy', got '%s'", rep.Agent)
	}
	if rep.Profile != "work" {
		t.Errorf("expected profile 'work', got '%s'", rep.Profile)
	}
	if rep.Status != usage.StatusOK {
		t.Errorf("expected status OK, got %s", rep.Status)
	}
	if len(rep.Windows) != 2 {
		t.Fatalf("expected 2 windows, got %d", len(rep.Windows))
	}
	if rep.Credits != "250" {
		t.Errorf("expected 250 credits, got '%s'", rep.Credits)
	}
	if !strings.Contains(rep.Summary, "5h: 85%") {
		t.Errorf("expected summary to contain '5h: 85%%', got '%s'", rep.Summary)
	}
	if !strings.Contains(rep.Summary, "wk: 92%") {
		t.Errorf("expected summary to contain 'wk: 92%%', got '%s'", rep.Summary)
	}
}

func TestAntigravityAdapterGetUsage_ZeroWindows(t *testing.T) {
	adapter := NewAdapter()
	tmpDir := t.TempDir()

	// Write mock credentials
	tokenPath := adapter.TokenPath(tmpDir)
	if err := os.MkdirAll(filepath.Dir(tokenPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenPath, []byte(`{"access_token":"fake"}`), 0600); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	mockScript := filepath.Join(binDir, "agy")
	scriptContent := `#!/bin/sh
echo "Unrelated stdout"
`
	if err := os.WriteFile(mockScript, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	rep, err := adapter.GetUsage(context.Background(), "work", tmpDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rep.Windows) != 0 {
		t.Fatalf("expected 0 windows, got %d", len(rep.Windows))
	}
	if rep.Summary != "0 windows parsed" {
		t.Errorf("expected summary '0 windows parsed', got %q (Error: %q, Status: %q, Windows: %d)", rep.Summary, rep.Error, rep.Status, len(rep.Windows))
	}
}

func TestAgyBridgeSharedState(t *testing.T) {
	fakeRealHome := t.TempDir()
	sharedAgyDir := filepath.Join(fakeRealHome, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(filepath.Join(sharedAgyDir, "conversations"), 0755)
	_ = os.MkdirAll(filepath.Join(sharedAgyDir, "brain"), 0755)
	_ = os.WriteFile(filepath.Join(sharedAgyDir, "conversation_summaries.db"), []byte("shared-db"), 0644)
	_ = os.WriteFile(filepath.Join(sharedAgyDir, "history.jsonl"), []byte("shared-hist"), 0644)

	profileDir := t.TempDir()
	profAgyDir := filepath.Join(profileDir, ".gemini", "antigravity-cli")
	profConvDir := filepath.Join(profAgyDir, "conversations")
	_ = os.MkdirAll(profConvDir, 0755)
	_ = os.WriteFile(filepath.Join(profConvDir, "local-session.db"), []byte("local-session-content"), 0644)

	err := bridgeSharedState(fakeRealHome, profileDir)
	if err != nil {
		t.Fatalf("bridgeSharedState failed: %v", err)
	}

	// Verify conversations is now a symlink
	fi, err := os.Lstat(profConvDir)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile conversations to be a symlink")
	}

	// Verify pre-existing local session was migrated into shared store
	migrated := filepath.Join(sharedAgyDir, "conversations", "local-session.db")
	if _, err := os.Stat(migrated); os.IsNotExist(err) {
		t.Errorf("expected local-session.db to be migrated to shared conversations")
	}

	// Verify brain is a symlink
	profBrain := filepath.Join(profAgyDir, "brain")
	fi, err = os.Lstat(profBrain)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile brain to be a symlink")
	}

	// Verify conversation_summaries.db is a symlink
	profDb := filepath.Join(profAgyDir, "conversation_summaries.db")
	fi, err = os.Lstat(profDb)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile conversation_summaries.db to be a symlink")
	}

	// Verify history.jsonl is a symlink
	profHist := filepath.Join(profAgyDir, "history.jsonl")
	fi, err = os.Lstat(profHist)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile history.jsonl to be a symlink")
	}

	// Idempotency check: running again should not error or alter symlinks
	err = bridgeSharedState(fakeRealHome, profileDir)
	if err != nil {
		t.Errorf("second bridgeSharedState call failed: %v", err)
	}
}

func TestAgyPrepareEnv_AIMHome(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("AIM_HOME", tempHome)

	profileDir := t.TempDir()
	adapter := NewAdapter()
	env, err := adapter.PrepareEnv(t.Context(), "testprof", profileDir)
	if err != nil {
		t.Fatalf("PrepareEnv failed: %v", err)
	}

	if env.Env["AIM_HOME"] != tempHome {
		t.Errorf("expected AIM_HOME to be %s, got %s", tempHome, env.Env["AIM_HOME"])
	}
}

func TestAgyLogin_NewProfileAndExistingProfile(t *testing.T) {
	// Create mock agy script
	binDir := t.TempDir()
	mockAgy := filepath.Join(binDir, "agy")
	mockScript := `#!/bin/sh
# Verify SSH_CONNECTION is set for keychain isolation while SSH_CLIENT/SSH_TTY/GEMINI_CLI_HOME stay stripped.
if [ -z "$SSH_CONNECTION" ] || [ -n "$SSH_CLIENT" ] || [ -n "$SSH_TTY" ] || [ -n "$GEMINI_CLI_HOME" ]; then
    echo "ERROR: unexpected SSH/GEMINI env state" >&2
    exit 1
fi
if [ -z "$HOME" ] || [ -z "$AIM_AGENT" ] || [ -z "$AIM_PROFILE" ]; then
    echo "ERROR: required AIM env variable missing" >&2
    exit 2
fi

# Simulate successful login by writing mock token to profile directory
mkdir -p "$HOME/.gemini/antigravity-cli"
echo '{"token":{"access_token":"mock_login_access_token"}}' > "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
exit 0
`
	if err := os.WriteFile(mockAgy, []byte(mockScript), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Simulate host having SSH environment variables and default production OAuth config (empty secret).
	t.Setenv("SSH_CONNECTION", "192.168.1.100 54321 192.168.1.50 22")
	t.Setenv("SSH_CLIENT", "192.168.1.100 54321 22")
	t.Setenv("SSH_TTY", "/dev/ttys002")
	t.Setenv("AIM_AGY_CLIENT_ID", "")
	t.Setenv("AIM_AGY_CLIENT_SECRET", "")

	adapter := NewAdapter()

	// Scenario 1: Login for a brand new profile directory
	newProfDir := filepath.Join(t.TempDir(), "brand_new")
	if err := adapter.Login(context.Background(), "brand_new", newProfDir); err != nil {
		t.Fatalf("Login failed for brand new profile: %v", err)
	}
	if !adapter.HasCredentials(newProfDir) {
		t.Errorf("expected HasCredentials to be true after successful login for brand new profile")
	}

	// Scenario 2: Login for an existing profile directory where credentials were missing
	existingProfDir := t.TempDir()
	if adapter.HasCredentials(existingProfDir) {
		t.Fatalf("expected existing profile to have no credentials initially")
	}
	if err := adapter.Login(context.Background(), "existing_prof", existingProfDir); err != nil {
		t.Fatalf("Login failed for existing profile with missing creds: %v", err)
	}
	if !adapter.HasCredentials(existingProfDir) {
		t.Errorf("expected HasCredentials to be true after login for existing profile")
	}
}

func TestAgyLogin_NativeReloginBackupAndInterrupt(t *testing.T) {
	binDir := t.TempDir()
	mockAgy := filepath.Join(binDir, "agy")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AIM_AGY_CLIENT_ID", "")
	t.Setenv("AIM_AGY_CLIENT_SECRET", "")

	adapter := NewAdapter()
	profDir := t.TempDir()
	tokPath := adapter.TokenPath(profDir)
	_ = os.MkdirAll(filepath.Dir(tokPath), 0o700)
	origTok := `{"token":{"access_token":"orig_tok"}}`
	if err := os.WriteFile(tokPath, []byte(origTok), 0o600); err != nil {
		t.Fatal(err)
	}

	readTok := func() string {
		t.Helper()
		root, err := os.OpenRoot(filepath.Dir(tokPath))
		if err != nil {
			t.Fatalf("open root %s: %v", filepath.Dir(tokPath), err)
		}
		defer func() { _ = root.Close() }()
		b, err := root.ReadFile(filepath.Base(tokPath))
		if err != nil {
			t.Fatalf("read %s: %v", tokPath, err)
		}
		return string(b)
	}

	writeMockExec := func(script string) {
		t.Helper()
		if err := os.WriteFile(mockAgy, []byte(script), 0o700); err != nil { //nolint:gosec // test mock executable requires execute permission
			t.Fatal(err)
		}
	}

	// Canceled/failed re-login restores previous token.
	cancelScript := "#!/bin/sh\nif [ -f \"$HOME/.gemini/antigravity-cli/antigravity-oauth-token\" ]; then exit 99; fi\nexit 1\n"
	writeMockExec(cancelScript)
	if err := adapter.Login(context.Background(), "work", profDir); err == nil {
		t.Fatalf("expected error on canceled native login")
	}
	if got := readTok(); got != origTok {
		t.Fatalf("expected original token restored on failed re-login, got %q", got)
	}

	// Ctrl+C exit after agy writes new token still succeeds and keeps new token.
	interruptAfterWrite := "#!/bin/sh\nmkdir -p \"$HOME/.gemini/antigravity-cli\"\necho '{\"token\":{\"access_token\":\"new_tok\"}}' > \"$HOME/.gemini/antigravity-cli/antigravity-oauth-token\"\nexit 130\n"
	writeMockExec(interruptAfterWrite)
	if err := adapter.Login(context.Background(), "work", profDir); err != nil {
		t.Fatalf("expected Login to succeed when new token was written before non-zero exit: %v", err)
	}
	if gotNew := readTok(); !strings.Contains(gotNew, "new_tok") {
		t.Fatalf("expected new_tok persisted, got %q", gotNew)
	}
}

func TestAgy_PrepareEnv_LoggedOutSetsSSHConnection(t *testing.T) {
	t.Setenv("AIM_HOME", t.TempDir())
	t.Setenv("AIM_REAL_HOME", t.TempDir())
	adapter := NewAdapter()
	profDir := t.TempDir()
	if err := profile.MarkAgentLoggedOut(profDir, adapter.Name()); err != nil {
		t.Fatalf("MarkAgentLoggedOut: %v", err)
	}
	env, err := adapter.PrepareEnv(context.Background(), "work", profDir)
	if err != nil {
		t.Fatalf("PrepareEnv: %v", err)
	}
	if env.Env["SSH_CONNECTION"] == "" {
		t.Fatalf("expected SSH_CONNECTION set for logged-out profile to block host Keychain fallback")
	}
}

func TestAgy_MultiCategoryReportSummary(t *testing.T) {
	binDir := t.TempDir()
	mockAgy := filepath.Join(binDir, "agy")
	tsv := "Gemini Models\tFive Hour Limit Remaining\t95%\t2026-09-12T22:00:00Z\n" +
		"Gemini Models\tWeekly Limit Remaining\t80%\t2026-09-18T22:00:00Z\n" +
		"Claude and GPT models\tFive Hour Limit Remaining\t100%\t2026-09-12T22:00:00Z\n" +
		"Claude and GPT models\tWeekly Limit Remaining\t50%\t2026-09-18T22:00:00Z\n"
	mockScript := fmt.Sprintf("#!/bin/sh\nif [ \"$2\" = \"/usage\" ]; then\n  cat <<'EOF'\n%sEOF\nelif [ \"$2\" = \"/credits\" ]; then\n  printf 'Remaining\t100\n'\nfi\n", tsv)
	if err := os.WriteFile(mockAgy, []byte(mockScript), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	adapter := NewAdapter()
	profDir := t.TempDir()
	tokenFile := adapter.TokenPath(profDir)
	_ = os.MkdirAll(filepath.Dir(tokenFile), 0700)
	_ = os.WriteFile(tokenFile, []byte(`{"token":{"access_token":"mock"}}`), 0600)

	rep, err := adapter.GetUsage(context.Background(), "multi_test", profDir)
	if err != nil {
		t.Fatalf("GetUsage failed: %v", err)
	}
	if !strings.Contains(rep.Summary, "Gemini") || !strings.Contains(rep.Summary, "Claude") {
		t.Errorf("expected multi-category summary with Gemini and Claude, got: %q", rep.Summary)
	}
}

func TestAgyBridgeSharedState_PluginsAndConfig(t *testing.T) {
	fakeRealHome := t.TempDir()

	// 1. Setup host plugins, manifest, hooks, config, and skills
	hostConfigDir := filepath.Join(fakeRealHome, ".gemini", "config")
	_ = os.MkdirAll(filepath.Join(hostConfigDir, "plugins", "scardlist"), 0755)
	_ = os.WriteFile(filepath.Join(hostConfigDir, "plugins", "scardlist", "plugin.json"), []byte(`{"name":"scardlist"}`), 0644)
	_ = os.WriteFile(filepath.Join(hostConfigDir, "import_manifest.json"), []byte(`{"imports":[{"name":"scardlist"}]}`), 0644)
	_ = os.WriteFile(filepath.Join(hostConfigDir, "hooks.json"), []byte(`{"hooks":{}}`), 0644)
	_ = os.MkdirAll(filepath.Join(hostConfigDir, "hooks"), 0755)
	_ = os.WriteFile(filepath.Join(hostConfigDir, "hooks", "hook.sh"), []byte("#!/bin/sh"), 0755)
	_ = os.WriteFile(filepath.Join(hostConfigDir, "config.json"), []byte(`{"theme":"dark"}`), 0644)
	_ = os.WriteFile(filepath.Join(hostConfigDir, "mcp_config.json"), []byte(`{"mcpServers":{}}`), 0644)
	_ = os.MkdirAll(filepath.Join(hostConfigDir, "projects"), 0755)
	_ = os.WriteFile(filepath.Join(hostConfigDir, "projects", "p1.json"), []byte(`{"id":"p1"}`), 0644)

	hostAgyDir := filepath.Join(fakeRealHome, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(filepath.Join(hostAgyDir, "plugin_data", "scardlist"), 0755)
	_ = os.WriteFile(filepath.Join(hostAgyDir, "plugin_data", "scardlist", "data.db"), []byte("plugin-db"), 0644)

	hostSkillsDir := filepath.Join(fakeRealHome, ".agents", "skills")
	_ = os.MkdirAll(hostSkillsDir, 0755)
	_ = os.WriteFile(filepath.Join(hostSkillsDir, "skill.md"), []byte("# Skill"), 0644)

	// 2. Setup profile directory with isolated token
	profileDir := t.TempDir()
	tokenDir := filepath.Join(profileDir, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(tokenDir, 0700)
	tokenFile := filepath.Join(tokenDir, "antigravity-oauth-token")
	_ = os.WriteFile(tokenFile, []byte("profile-secret-token"), 0600)

	// Pre-create a legacy 0-byte mcp_config.json in profile config to test cleanup/migration
	profConfigDir := filepath.Join(profileDir, ".gemini", "config")
	_ = os.MkdirAll(profConfigDir, 0755)
	_ = os.WriteFile(filepath.Join(profConfigDir, "mcp_config.json"), []byte{}, 0644)

	// 3. Execute bridgeSharedState
	if err := bridgeSharedState(fakeRealHome, profileDir); err != nil {
		t.Fatalf("bridgeSharedState failed: %v", err)
	}

	// 4. Verify plugins directory symlink
	pPlugins := filepath.Join(profConfigDir, "plugins")
	if fi, err := os.Lstat(pPlugins); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile plugins to be a symlink")
	}
	content, err := os.ReadFile(filepath.Join(pPlugins, "scardlist", "plugin.json"))
	if err != nil || !strings.Contains(string(content), "scardlist") {
		t.Errorf("expected plugin.json to be accessible through symlink, got err: %v, content: %s", err, string(content))
	}

	// 5. Verify import_manifest.json symlink
	pManifest := filepath.Join(profConfigDir, "import_manifest.json")
	if fi, err := os.Lstat(pManifest); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile import_manifest.json to be a symlink")
	}

	// 6. Verify hooks and hooks.json symlinks
	pHooksFile := filepath.Join(profConfigDir, "hooks.json")
	if fi, err := os.Lstat(pHooksFile); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile hooks.json to be a symlink")
	}
	pHooksDir := filepath.Join(profConfigDir, "hooks")
	if fi, err := os.Lstat(pHooksDir); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile hooks dir to be a symlink")
	}

	// 7. Verify config.json and mcp_config.json symlinks
	pConfig := filepath.Join(profConfigDir, "config.json")
	if fi, err := os.Lstat(pConfig); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile config.json to be a symlink")
	}
	// mcp_config.json is no longer bridged (T6): the legacy 0-byte file becomes a
	// regular 0600 file holding an empty server map; the session merge adds host servers.
	pMcp := filepath.Join(profConfigDir, "mcp_config.json")
	if fi, err := os.Lstat(pMcp); err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm() != 0o600 {
		t.Errorf("expected profile mcp_config.json to be a regular 0600 file, got %v (err %v)", fi.Mode(), err)
	}
	if b, _ := os.ReadFile(pMcp); string(b) != `{"mcpServers":{}}` {
		t.Errorf("expected empty server map in profile mcp_config.json, got %q", b)
	}

	// 8. Verify projects and skills symlinks
	pProjects := filepath.Join(profConfigDir, "projects")
	if fi, err := os.Lstat(pProjects); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile projects to be a symlink")
	}
	pSkills := filepath.Join(profConfigDir, "skills")
	if fi, err := os.Lstat(pSkills); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile skills to be a symlink")
	}

	// 9. Verify plugin_data in tokenDir
	pPluginData := filepath.Join(tokenDir, "plugin_data")
	if fi, err := os.Lstat(pPluginData); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("expected profile plugin_data to be a symlink")
	}

	// 10. CRITICAL SECURITY ASSERTION: Token must remain a regular file (NOT a symlink)
	fiToken, err := os.Lstat(tokenFile)
	if err != nil {
		t.Fatalf("expected token file to exist: %v", err)
	}
	if fiToken.Mode()&os.ModeSymlink != 0 {
		t.Errorf("SECURITY VIOLATION: profile token must NEVER be converted to a symlink")
	}
	tokenBytes, err := os.ReadFile(tokenFile)
	if err != nil || string(tokenBytes) != "profile-secret-token" {
		t.Errorf("expected profile token to remain intact, got %q", string(tokenBytes))
	}
}

func TestAgy_IsTokenHealthy_And_AutoOpen(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("AIM_HOME", tempHome)
	t.Setenv("HOME", tempHome)

	adapter := NewAdapter()
	profDir := filepath.Join(tempHome, "profiles", "testprof")
	tokenDir := filepath.Join(profDir, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(tokenDir, 0700)
	tokenFile := filepath.Join(tokenDir, "antigravity-oauth-token")

	// 1. Missing token -> IsTokenHealthy should be false, SSH_CONNECTION omitted in PrepareEnv
	if adapter.IsTokenHealthy("testprof", profDir) {
		t.Errorf("expected missing token to not be healthy")
	}
	envMissing, err := adapter.PrepareEnv(t.Context(), "testprof", profDir)
	if err != nil {
		t.Fatalf("PrepareEnv failed: %v", err)
	}
	if _, exists := envMissing.Env["SSH_CONNECTION"]; exists {
		t.Errorf("expected SSH_CONNECTION to be omitted when token is missing")
	}

	// 2. Corrupt token -> IsTokenHealthy should be false, SSH_CONNECTION omitted
	_ = os.WriteFile(tokenFile, []byte("{malformed json"), 0600)
	if adapter.IsTokenHealthy("testprof", profDir) {
		t.Errorf("expected corrupt token to not be healthy")
	}
	envCorrupt, err := adapter.PrepareEnv(t.Context(), "testprof", profDir)
	if err != nil {
		t.Fatalf("PrepareEnv failed: %v", err)
	}
	if _, exists := envCorrupt.Env["SSH_CONNECTION"]; exists {
		t.Errorf("expected SSH_CONNECTION to be omitted when token is corrupt")
	}

	// 3. Expired token without refresh_token -> IsTokenHealthy should be false, SSH_CONNECTION omitted to enable browser auto-open
	pastExpiry := time.Now().Add(-2 * time.Hour).Format(time.RFC3339)
	expiredNoRefreshPayload := fmt.Sprintf(`{"token":{"access_token":"old_tok","refresh_token":"","expiry":%q}}`, pastExpiry)
	_ = os.WriteFile(tokenFile, []byte(expiredNoRefreshPayload), 0600)
	if adapter.IsTokenHealthy("testprof", profDir) {
		t.Errorf("expected expired token without refresh_token to not be healthy")
	}
	envExpired, err := adapter.PrepareEnv(t.Context(), "testprof", profDir)
	if err != nil {
		t.Fatalf("PrepareEnv failed: %v", err)
	}
	if _, exists := envExpired.Env["SSH_CONNECTION"]; exists {
		t.Errorf("expected SSH_CONNECTION to be omitted when token is expired and cannot refresh")
	}

	// 3b. Expired access token WITH valid refresh_token -> IsTokenHealthy should be true, SSH_CONNECTION set for auto-refresh
	expiredWithRefreshPayload := fmt.Sprintf(`{"token":{"access_token":"old_tok","refresh_token":"ref_tok","expiry":%q}}`, pastExpiry)
	_ = os.WriteFile(tokenFile, []byte(expiredWithRefreshPayload), 0600)
	if !adapter.IsTokenHealthy("testprof", profDir) {
		t.Errorf("expected expired access token with valid refresh_token to be healthy (auto-refreshable)")
	}
	envAutoRefresh, err := adapter.PrepareEnv(t.Context(), "testprof", profDir)
	if err != nil {
		t.Fatalf("PrepareEnv failed: %v", err)
	}
	if envAutoRefresh.Env["SSH_CONNECTION"] != "127.0.0.1 50000 127.0.0.1 22" {
		t.Errorf("expected SSH_CONNECTION to be set for auto-refreshable token, got %q", envAutoRefresh.Env["SSH_CONNECTION"])
	}

	// 4. Valid unexpired token -> IsTokenHealthy should be true, SSH_CONNECTION should be set
	futureExpiry := time.Now().Add(2 * time.Hour).Format(time.RFC3339)
	validPayload := fmt.Sprintf(`{"token":{"access_token":"fresh_tok","refresh_token":"ref_tok","expiry":%q}}`, futureExpiry)
	_ = os.WriteFile(tokenFile, []byte(validPayload), 0600)
	if !adapter.IsTokenHealthy("testprof", profDir) {
		t.Errorf("expected valid token with future expiry to be healthy")
	}
	envValid, err := adapter.PrepareEnv(t.Context(), "testprof", profDir)
	if err != nil {
		t.Fatalf("PrepareEnv failed: %v", err)
	}
	if envValid.Env["SSH_CONNECTION"] != "127.0.0.1 50000 127.0.0.1 22" {
		t.Errorf("expected SSH_CONNECTION to be set for valid token, got %q", envValid.Env["SSH_CONNECTION"])
	}

	// 5. Offline profile in usage cache -> IsTokenHealthy should be false even with future token
	cache := usage.NewCacheStore(tempHome, usage.DefaultTTL)
	_ = cache.Put(usage.Report{
		Agent:     "agy",
		Profile:   "testprof",
		Summary:   "Offline",
		Error:     "401 Unauthorized",
		FetchedAt: time.Now(),
	})
	if adapter.IsTokenHealthy("testprof", profDir) {
		t.Errorf("expected offline profile to not be healthy")
	}
	envOffline, err := adapter.PrepareEnv(t.Context(), "testprof", profDir)
	if err != nil {
		t.Fatalf("PrepareEnv failed: %v", err)
	}
	if _, exists := envOffline.Env["SSH_CONNECTION"]; exists {
		t.Errorf("expected SSH_CONNECTION to be omitted when profile is offline in usage cache")
	}
}

func TestAgyGetUsage_AuthErrorCategorizationAndSecretRedaction(t *testing.T) {
	adapter := NewAdapter()
	tmpDir := t.TempDir()

	// Seed credentials so HasCredentials returns true
	tokenPath := adapter.TokenPath(tmpDir)
	_ = os.MkdirAll(filepath.Dir(tokenPath), 0700)
	_ = os.WriteFile(tokenPath, []byte(`{"access_token":"mock"}`), 0600)

	// Create mock failing agy that emits an authentication error with bearer secret
	binDir := t.TempDir()
	failingScript := filepath.Join(binDir, "agy")
	scriptContent := "#!/bin/sh\n>&2 echo 'Error: 401 Unauthorized: Bearer ya29.SECRET_TOKEN_DO_NOT_LEAK'\nexit 1\n"
	if err := os.WriteFile(failingScript, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	rep, err := adapter.GetUsage(context.Background(), "auth_fail_prof", tmpDir)
	if err != nil {
		t.Fatalf("unexpected GetUsage error: %v", err)
	}

	if rep.Status != usage.StatusUnknown {
		t.Errorf("expected StatusUnknown, got %s", rep.Status)
	}
	if rep.Error != "unauthorized" {
		t.Errorf("expected error 'unauthorized', got %q", rep.Error)
	}
	if !strings.Contains(rep.Summary, "Authentication required") {
		t.Errorf("expected summary to contain 'Authentication required', got %q", rep.Summary)
	}
	// Verify token was redacted and not leaked
	if strings.Contains(rep.Summary, "SECRET_TOKEN_DO_NOT_LEAK") {
		t.Errorf("FAIL: Secret token leaked in summary!")
	}
}

func TestAdapter_HarvestCredentials(t *testing.T) {
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")
	tempDir := t.TempDir()

	mockTokenJSON := `{"token":{"access_token":"mock_agy_token"}}`
	restore := profile.SetKeychainPasswordGetterForTest(func(service, account string) (string, error) {
		if service == "gemini" && account == "antigravity" {
			return "go-keyring-base64:eyJ0b2tlbiI6eyJhY2Nlc3NfdG9rZW4iOiJtb2NrX2FneV90b2tlbiJ9fQ==", nil
		}
		return "", fmt.Errorf("item not found")
	})
	defer restore()

	a := NewAdapter()

	// 1. Non-seed profile ("bby") should NOT harvest from Keychain
	bbyDir := filepath.Join(tempDir, "bby")
	if err := a.HarvestCredentials(context.Background(), "bby", bbyDir); err == nil {
		t.Fatalf("expected HarvestCredentials to fail/skip for non-seed profile 'bby'")
	}
	if _, err := os.Stat(a.TokenPath(bbyDir)); err == nil {
		t.Fatalf("expected token file not to exist for non-seed profile 'bby'")
	}

	// 2. Primary seed profile ("personal") should harvest from Keychain
	personalDir := filepath.Join(tempDir, "personal")
	if err := a.HarvestCredentials(context.Background(), "personal", personalDir); err != nil {
		t.Fatalf("HarvestCredentials failed: %v", err)
	}

	destFile := a.TokenPath(personalDir)
	data, err := os.ReadFile(destFile)
	if err != nil {
		t.Fatalf("failed to read harvested token file: %v", err)
	}
	if string(data) != mockTokenJSON {
		t.Errorf("expected token %s, got %s", mockTokenJSON, string(data))
	}

	fi, err := os.Stat(destFile)
	if err != nil {
		t.Fatalf("failed to stat harvested token file: %v", err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Errorf("expected file mode 0600, got %#o", fi.Mode().Perm())
	}
}

func TestAgyAdapter_MergeHostStatusLineSettings(t *testing.T) {
	t.Run("Case 1: Copies statusLine when dest settings.json does not exist", func(t *testing.T) {
		tempDir := t.TempDir()
		realHome := filepath.Join(tempDir, "host")
		tokenDir := filepath.Join(tempDir, "profile", ".gemini", "antigravity-cli")

		hostDir := filepath.Join(realHome, ".gemini", "antigravity-cli")
		if err := os.MkdirAll(hostDir, 0755); err != nil {
			t.Fatalf("failed to create hostDir: %v", err)
		}
		hostSettings := filepath.Join(hostDir, "settings.json")
		statusLineConfig := map[string]any{
			"command": "agstatusline",
			"type":    "command",
		}
		hostData, _ := json.Marshal(map[string]any{
			"statusLine": statusLineConfig,
		})
		if err := os.WriteFile(hostSettings, hostData, 0644); err != nil {
			t.Fatalf("failed to write host settings: %v", err)
		}

		if err := mergeHostStatusLineSettings(realHome, tokenDir); err != nil {
			t.Fatalf("mergeHostStatusLineSettings returned error: %v", err)
		}

		destSettings := filepath.Join(tokenDir, "settings.json")
		destBytes, err := os.ReadFile(destSettings)
		if err != nil {
			t.Fatalf("dest settings.json was not created: %v", err)
		}

		var destMap map[string]any
		if err := json.Unmarshal(destBytes, &destMap); err != nil {
			t.Fatalf("failed to parse dest settings: %v", err)
		}

		gotStatusLine, ok := destMap["statusLine"]
		if !ok {
			t.Fatalf("expected statusLine in dest settings, got: %s", string(destBytes))
		}
		gotMap, ok := gotStatusLine.(map[string]any)
		if !ok || gotMap["command"] != "agstatusline" {
			t.Errorf("unexpected statusLine value: %v", gotStatusLine)
		}
	})

	t.Run("Case 2: Merges statusLine when dest settings.json already exists but lacks statusLine", func(t *testing.T) {
		tempDir := t.TempDir()
		realHome := filepath.Join(tempDir, "host")
		tokenDir := filepath.Join(tempDir, "profile", ".gemini", "antigravity-cli")

		hostDir := filepath.Join(realHome, ".gemini", "antigravity-cli")
		if err := os.MkdirAll(hostDir, 0755); err != nil {
			t.Fatalf("failed to create hostDir: %v", err)
		}
		hostSettings := filepath.Join(hostDir, "settings.json")
		hostData, _ := json.Marshal(map[string]any{
			"statusLine": map[string]any{
				"command": "agstatusline",
			},
		})
		if err := os.WriteFile(hostSettings, hostData, 0644); err != nil {
			t.Fatalf("failed to write host settings: %v", err)
		}

		if err := os.MkdirAll(tokenDir, 0755); err != nil {
			t.Fatalf("failed to create tokenDir: %v", err)
		}
		destSettings := filepath.Join(tokenDir, "settings.json")
		initialDest := map[string]any{
			"colorScheme":       "dark",
			"trustedWorkspaces": []any{"/my/ws"},
		}
		initialBytes, _ := json.MarshalIndent(initialDest, "", "  ")
		if err := os.WriteFile(destSettings, initialBytes, 0644); err != nil {
			t.Fatalf("failed to write initial dest settings: %v", err)
		}

		if err := mergeHostStatusLineSettings(realHome, tokenDir); err != nil {
			t.Fatalf("mergeHostStatusLineSettings returned error: %v", err)
		}

		destBytes, err := os.ReadFile(destSettings)
		if err != nil {
			t.Fatalf("failed to read dest settings: %v", err)
		}

		var destMap map[string]any
		if err := json.Unmarshal(destBytes, &destMap); err != nil {
			t.Fatalf("failed to parse dest settings: %v", err)
		}

		if destMap["colorScheme"] != "dark" {
			t.Errorf("expected colorScheme 'dark', got %v", destMap["colorScheme"])
		}
		workspaces, ok := destMap["trustedWorkspaces"].([]any)
		if !ok || len(workspaces) != 1 || workspaces[0] != "/my/ws" {
			t.Errorf("expected trustedWorkspaces ['/my/ws'], got %v", destMap["trustedWorkspaces"])
		}
		statusLine, ok := destMap["statusLine"].(map[string]any)
		if !ok || statusLine["command"] != "agstatusline" {
			t.Errorf("expected statusLine with command 'agstatusline', got %v", destMap["statusLine"])
		}
	})

	t.Run("Case 3: Preserves existing custom statusLine in dest (does not overwrite)", func(t *testing.T) {
		tempDir := t.TempDir()
		realHome := filepath.Join(tempDir, "host")
		tokenDir := filepath.Join(tempDir, "profile", ".gemini", "antigravity-cli")

		hostDir := filepath.Join(realHome, ".gemini", "antigravity-cli")
		if err := os.MkdirAll(hostDir, 0755); err != nil {
			t.Fatalf("failed to create hostDir: %v", err)
		}
		hostSettings := filepath.Join(hostDir, "settings.json")
		hostData, _ := json.Marshal(map[string]any{
			"statusLine": map[string]any{
				"command": "host-statusline",
			},
		})
		if err := os.WriteFile(hostSettings, hostData, 0644); err != nil {
			t.Fatalf("failed to write host settings: %v", err)
		}

		if err := os.MkdirAll(tokenDir, 0755); err != nil {
			t.Fatalf("failed to create tokenDir: %v", err)
		}
		destSettings := filepath.Join(tokenDir, "settings.json")
		initialDest := map[string]any{
			"statusLine": map[string]any{
				"command": "custom-statusline",
			},
		}
		initialBytes, _ := json.MarshalIndent(initialDest, "", "  ")
		if err := os.WriteFile(destSettings, initialBytes, 0644); err != nil {
			t.Fatalf("failed to write initial dest settings: %v", err)
		}

		if err := mergeHostStatusLineSettings(realHome, tokenDir); err != nil {
			t.Fatalf("mergeHostStatusLineSettings returned error: %v", err)
		}

		destBytes, err := os.ReadFile(destSettings)
		if err != nil {
			t.Fatalf("failed to read dest settings: %v", err)
		}

		var destMap map[string]any
		if err := json.Unmarshal(destBytes, &destMap); err != nil {
			t.Fatalf("failed to parse dest settings: %v", err)
		}

		statusLine, ok := destMap["statusLine"].(map[string]any)
		if !ok || statusLine["command"] != "custom-statusline" {
			t.Errorf("expected custom-statusline to be preserved, got %v", destMap["statusLine"])
		}
	})

	t.Run("Case 4: Noop when host has no settings.json or host lacks statusLine", func(t *testing.T) {
		tempDir := t.TempDir()
		realHome := filepath.Join(tempDir, "host")
		tokenDir := filepath.Join(tempDir, "profile", ".gemini", "antigravity-cli")

		// Subcase 4a: Host has no settings.json at all
		if err := mergeHostStatusLineSettings(realHome, tokenDir); err != nil {
			t.Fatalf("mergeHostStatusLineSettings returned error on missing host settings: %v", err)
		}
		destSettings := filepath.Join(tokenDir, "settings.json")
		if _, err := os.Stat(destSettings); !os.IsNotExist(err) {
			t.Errorf("expected dest settings.json not to exist when host has no settings")
		}

		// Subcase 4b: Host has settings.json but lacks statusLine
		hostDir := filepath.Join(realHome, ".gemini", "antigravity-cli")
		if err := os.MkdirAll(hostDir, 0755); err != nil {
			t.Fatalf("failed to create hostDir: %v", err)
		}
		hostSettings := filepath.Join(hostDir, "settings.json")
		hostData, _ := json.Marshal(map[string]any{
			"colorScheme": "dark",
		})
		if err := os.WriteFile(hostSettings, hostData, 0644); err != nil {
			t.Fatalf("failed to write host settings: %v", err)
		}

		if err := mergeHostStatusLineSettings(realHome, tokenDir); err != nil {
			t.Fatalf("mergeHostStatusLineSettings returned error: %v", err)
		}
		if _, err := os.Stat(destSettings); !os.IsNotExist(err) {
			t.Errorf("expected dest settings.json not to exist when host lacks statusLine")
		}

		// Subcase 4c: Host has statusLine set to null
		nullData, _ := json.Marshal(map[string]any{
			"statusLine": nil,
		})
		if err := os.WriteFile(hostSettings, nullData, 0644); err != nil {
			t.Fatalf("failed to write host settings: %v", err)
		}

		if err := mergeHostStatusLineSettings(realHome, tokenDir); err != nil {
			t.Fatalf("mergeHostStatusLineSettings returned error: %v", err)
		}
		if _, err := os.Stat(destSettings); !os.IsNotExist(err) {
			t.Errorf("expected dest settings.json not to exist when host statusLine is null")
		}

		// Subcase 4d: Dest exists, host lacks statusLine -> dest is not modified
		if err := os.MkdirAll(tokenDir, 0755); err != nil {
			t.Fatalf("failed to create tokenDir: %v", err)
		}
		existingDest := `{"preserved":true}`
		if err := os.WriteFile(destSettings, []byte(existingDest), 0644); err != nil {
			t.Fatalf("failed to write dest settings: %v", err)
		}
		if err := mergeHostStatusLineSettings(realHome, tokenDir); err != nil {
			t.Fatalf("mergeHostStatusLineSettings returned error: %v", err)
		}
		destBytes, err := os.ReadFile(destSettings)
		if err != nil {
			t.Fatalf("failed to read dest settings: %v", err)
		}
		if string(destBytes) != existingDest {
			t.Errorf("expected dest settings to remain unchanged, got: %s", string(destBytes))
		}
	})

	t.Run("copyHostSettings calls mergeHostStatusLineSettings", func(t *testing.T) {
		tempDir := t.TempDir()
		realHome := filepath.Join(tempDir, "host")
		tokenDir := filepath.Join(tempDir, "profile", ".gemini", "antigravity-cli")

		hostDir := filepath.Join(realHome, ".gemini", "antigravity-cli")
		if err := os.MkdirAll(hostDir, 0755); err != nil {
			t.Fatalf("failed to create hostDir: %v", err)
		}
		hostSettings := filepath.Join(hostDir, "settings.json")
		hostData, _ := json.Marshal(map[string]any{
			"statusLine": map[string]any{
				"command": "agstatusline",
			},
		})
		if err := os.WriteFile(hostSettings, hostData, 0644); err != nil {
			t.Fatalf("failed to write host settings: %v", err)
		}

		// Pre-create dest with existing settings
		if err := os.MkdirAll(tokenDir, 0755); err != nil {
			t.Fatalf("failed to create tokenDir: %v", err)
		}
		destSettings := filepath.Join(tokenDir, "settings.json")
		if err := os.WriteFile(destSettings, []byte(`{"existing":true}`), 0644); err != nil {
			t.Fatalf("failed to write dest settings: %v", err)
		}

		copyHostSettings(realHome, tokenDir)

		destBytes, err := os.ReadFile(destSettings)
		if err != nil {
			t.Fatalf("failed to read dest settings: %v", err)
		}

		var destMap map[string]any
		if err := json.Unmarshal(destBytes, &destMap); err != nil {
			t.Fatalf("failed to parse dest settings: %v", err)
		}
		if destMap["existing"] != true {
			t.Errorf("expected existing setting preserved")
		}
		statusLine, ok := destMap["statusLine"].(map[string]any)
		if !ok || statusLine["command"] != "agstatusline" {
			t.Errorf("expected statusLine to be merged by copyHostSettings")
		}
	})
}

func TestAgyAdapter_SyncHostSettings_StatuslineGlobal(t *testing.T) {
	tempDir := t.TempDir()
	realHome := filepath.Join(tempDir, "host")
	profileDir := filepath.Join(tempDir, "profile")
	t.Setenv("AIM_REAL_HOME", realHome)
	t.Setenv("HOME", realHome)

	hostDir := filepath.Join(realHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(hostDir, 0755); err != nil {
		t.Fatalf("failed to create hostDir: %v", err)
	}
	hostSettings := filepath.Join(hostDir, "settings.json")
	hostData, _ := json.Marshal(map[string]any{
		"statusLine": map[string]any{
			"command": "agstatusline",
			"enabled": true,
		},
	})
	if err := os.WriteFile(hostSettings, hostData, 0644); err != nil {
		t.Fatalf("failed to write host settings: %v", err)
	}

	adapter := NewAdapter()

	// 1. When statusline_global is disabled, SyncHostSettings is a no-op
	fl := false
	cfgDisabled := &config.Config{
		Profiles: map[string]config.ProfileConfig{
			"testprof": {StatuslineGlobal: &fl},
		},
	}
	if err := adapter.SyncHostSettings(t.Context(), "testprof", profileDir, cfgDisabled); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	destSettings := filepath.Join(profileDir, ".gemini", "antigravity-cli", "settings.json")
	if _, err := os.Stat(destSettings); !os.IsNotExist(err) {
		t.Errorf("expected dest settings.json NOT to be created when statusline_global is disabled")
	}

	// 2. When statusline_global is enabled (default), SyncHostSettings merges statusLine
	cfgEnabled := &config.Config{}
	if err := adapter.SyncHostSettings(t.Context(), "testprof", profileDir, cfgEnabled); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	destBytes, err := os.ReadFile(destSettings)
	if err != nil {
		t.Fatalf("expected dest settings to exist after SyncHostSettings: %v", err)
	}
	var destMap map[string]any
	if err := json.Unmarshal(destBytes, &destMap); err != nil {
		t.Fatalf("failed to parse dest settings: %v", err)
	}
	if destMap["statusLine"] == nil {
		t.Errorf("expected statusLine to be present when statusline_global is enabled")
	}

	// 3. When toggled from enabled to disabled, SyncHostSettings unlinks .config/agstatusline
	// and preserves custom profile statusLine settings
	agSymlink := filepath.Join(profileDir, ".config", "agstatusline")
	_ = os.MkdirAll(filepath.Dir(agSymlink), 0755)
	hostAgDir := filepath.Join(realHome, ".config", "agstatusline")
	_ = os.MkdirAll(hostAgDir, 0755)
	_ = os.Symlink(hostAgDir, agSymlink)

	if err := adapter.SyncHostSettings(t.Context(), "testprof", profileDir, cfgDisabled); err != nil {
		t.Fatalf("unexpected error on disable sync: %v", err)
	}
	if _, err := os.Lstat(agSymlink); !os.IsNotExist(err) {
		t.Errorf("expected .config/agstatusline symlink to be removed when statusline_global is disabled")
	}
	destBytes, err = os.ReadFile(destSettings)
	if err != nil {
		t.Fatalf("expected dest settings to exist: %v", err)
	}
	destMap = nil
	if err := json.Unmarshal(destBytes, &destMap); err != nil {
		t.Fatalf("failed to parse dest settings: %v", err)
	}
	if destMap["statusLine"] == nil {
		t.Errorf("expected custom profile statusLine to be preserved when statusline_global is disabled")
	}

	// 4. SeedDefaultCredentials does not create or seed statusLine settings.json
	personalDir := filepath.Join(tempDir, "personal")
	_ = os.MkdirAll(personalDir, 0755)
	hostTokenPath := filepath.Join(realHome, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	_ = os.WriteFile(hostTokenPath, []byte(`{"token":{"access_token":"seeded"}}`), 0600)
	if !adapter.SeedDefaultCredentials("personal", personalDir) {
		t.Errorf("expected SeedDefaultCredentials to return true")
	}
	personalSettings := filepath.Join(personalDir, ".gemini", "antigravity-cli", "settings.json")
	if _, err := os.Stat(personalSettings); !os.IsNotExist(err) {
		t.Errorf("expected SeedDefaultCredentials NOT to create or copy settings.json")
	}
}

func TestAgyAdapter_SyncHostSettings_DoesNotLeakHostMCP(t *testing.T) {
	tempDir := t.TempDir()
	realHome := filepath.Join(tempDir, "host")
	profileDir := filepath.Join(tempDir, "profile")
	t.Setenv("AIM_REAL_HOME", realHome)
	t.Setenv("HOME", realHome)

	hostDir := filepath.Join(realHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(hostDir, 0755); err != nil {
		t.Fatalf("failed to create hostDir: %v", err)
	}
	hostSettings := filepath.Join(hostDir, "settings.json")
	hostData, _ := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"secretServer": map[string]any{"command": "super-secret-mcp"},
		},
		"statusLine": map[string]any{
			"command": "agstatusline",
			"enabled": true,
		},
	})
	if err := os.WriteFile(hostSettings, hostData, 0644); err != nil {
		t.Fatalf("failed to write host settings: %v", err)
	}

	adapter := NewAdapter()
	cfgEnabled := &config.Config{}
	if err := adapter.SyncHostSettings(t.Context(), "testprof", profileDir, cfgEnabled); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	destSettings := filepath.Join(profileDir, ".gemini", "antigravity-cli", "settings.json")
	destBytes, err := os.ReadFile(destSettings)
	if err != nil {
		t.Fatalf("expected dest settings to exist: %v", err)
	}
	var destMap map[string]any
	if err := json.Unmarshal(destBytes, &destMap); err != nil {
		t.Fatalf("failed to parse dest settings: %v", err)
	}
	if destMap["statusLine"] == nil {
		t.Errorf("expected statusLine to be copied")
	}
	if destMap["mcpServers"] != nil {
		t.Errorf("host mcpServers must NOT be leaked into profile settings.json")
	}
}

func TestAgyAdapter_LeasedProfileHookIsolation(t *testing.T) {
	tempDir := t.TempDir()
	mockHost := filepath.Join(tempDir, "host")
	mockProfile := filepath.Join(tempDir, "profiles", "Adrijs-MBP-bbrouter:office")
	t.Setenv("AIM_REAL_HOME", mockHost)
	_ = os.MkdirAll(filepath.Join(mockHost, ".gemini", "config", "hooks"), 0755)
	_ = os.WriteFile(filepath.Join(mockHost, ".gemini", "config", "hooks.json"), []byte(`{"host":"hook"}`), 0644)
	_ = os.MkdirAll(mockProfile, 0700)

	adapter := NewAdapter()
	ctx := context.Background()
	_, err := adapter.PrepareEnv(ctx, "Adrijs-MBP-bbrouter:office", mockProfile)
	if err != nil {
		t.Fatalf("PrepareEnv failed: %v", err)
	}

	geminiHooks := filepath.Join(mockProfile, ".gemini", "config", "hooks.json")
	fi, err := os.Lstat(geminiHooks)
	if err != nil {
		t.Fatalf("gemini hooks.json missing in leased profile: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("CRITICAL: leased profile gemini hooks.json must NOT be a symlink!")
	}
	content, _ := os.ReadFile(geminiHooks)
	if strings.Contains(string(content), `"host":"hook"`) {
		t.Errorf("CRITICAL: host hooks leaked into leased profile gemini hooks.json")
	}
	if !strings.Contains(string(content), "aim-guard") {
		t.Errorf("expected gemini hooks.json to contain 'aim-guard' plugin block")
	}
}

func TestAgyOAuth_RequiresAccountSelection(t *testing.T) {
	adapter := NewAdapter()
	cfg := adapter.OAuthConfig("test-client-id", "test-secret")
	prompt, ok := cfg.ExtraAuthParams["prompt"]
	if !ok || !strings.Contains(prompt, "select_account") {
		t.Errorf("expected prompt parameter to contain 'select_account', got %q", prompt)
	}
}

func readTokenFileInDir(t *testing.T, dir, rel string) string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open root %s: %v", dir, err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(rel)
	if err != nil {
		t.Fatalf("read %s/%s: %v", dir, rel, err)
	}
	return string(data)
}

func TestIsolateMCPTokens_PreservesAndTightensPerms(t *testing.T) {
	fakeRealHome := t.TempDir()
	sharedAgyDir := filepath.Join(fakeRealHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(sharedAgyDir, 0o700); err != nil {
		t.Fatalf("mkdir sharedAgyDir: %v", err)
	}
	sharedFile := filepath.Join(sharedAgyDir, "mcp_oauth_tokens.json")
	if err := os.WriteFile(sharedFile, []byte(`{"https://mcp.host.example":{"token":{"access_token":"host_secret"}}}`), 0o600); err != nil {
		t.Fatalf("write sharedFile: %v", err)
	}

	prof1Dir := t.TempDir()
	prof1TokenDir := filepath.Join(prof1Dir, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(prof1TokenDir, 0o700); err != nil {
		t.Fatalf("mkdir prof1TokenDir: %v", err)
	}
	prof1File := filepath.Join(prof1TokenDir, "mcp_oauth_tokens.json")
	prof1Payload := `{"https://mcp.cloudflare.com/mcp":{"token":{"access_token":"cf_prof1"}}}`
	if err := os.WriteFile(prof1File, []byte(prof1Payload), 0o600); err != nil {
		t.Fatalf("write prof1File: %v", err)
	}
	//nolint:gosec // G302: intentionally seed permissive mode to verify tightening to 0600.
	if err := os.Chmod(prof1File, 0o644); err != nil {
		t.Fatalf("chmod prof1File: %v", err)
	}
	if err := bridgeSharedState(fakeRealHome, prof1Dir, "prof1"); err != nil {
		t.Fatalf("bridgeSharedState prof1 failed: %v", err)
	}
	fi1, err := os.Lstat(prof1File)
	if err != nil {
		t.Fatalf("lstat prof1File: %v", err)
	}
	if fi1.Mode()&os.ModeSymlink != 0 || fi1.Mode().Perm() != 0o600 {
		t.Fatalf("prof1File mode = %v, want regular 0600", fi1.Mode())
	}
	if got1 := readTokenFileInDir(t, prof1TokenDir, "mcp_oauth_tokens.json"); got1 != prof1Payload {
		t.Fatalf("prof1File content modified: got %q", got1)
	}
	if gotShared := readTokenFileInDir(t, sharedAgyDir, "mcp_oauth_tokens.json"); strings.Contains(gotShared, "cf_prof1") {
		t.Fatalf("shared/host mcp_oauth_tokens.json absorbed prof1 token: %q", gotShared)
	}
}

func TestIsolateMCPTokens_RemovesLegacySharedSymlink(t *testing.T) {
	fakeRealHome := t.TempDir()
	sharedAgyDir := filepath.Join(fakeRealHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(sharedAgyDir, 0o700); err != nil {
		t.Fatalf("mkdir sharedAgyDir: %v", err)
	}
	sharedFile := filepath.Join(sharedAgyDir, "mcp_oauth_tokens.json")
	if err := os.WriteFile(sharedFile, []byte(`{"https://mcp.host.example":{"token":{"access_token":"host_secret"}}}`), 0o600); err != nil {
		t.Fatalf("write sharedFile: %v", err)
	}

	prof2Dir := t.TempDir()
	prof2TokenDir := filepath.Join(prof2Dir, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(prof2TokenDir, 0o700); err != nil {
		t.Fatalf("mkdir prof2TokenDir: %v", err)
	}
	prof2File := filepath.Join(prof2TokenDir, "mcp_oauth_tokens.json")
	if err := os.Symlink(sharedFile, prof2File); err != nil {
		t.Fatalf("symlink prof2File: %v", err)
	}
	if err := bridgeSharedState(fakeRealHome, prof2Dir, "prof2"); err != nil {
		t.Fatalf("bridgeSharedState prof2 failed: %v", err)
	}
	if _, err := os.Lstat(prof2File); !os.IsNotExist(err) {
		t.Fatalf("expected legacy shared symlink at prof2File removed, got err=%v", err)
	}
}

func TestBridgeMCPTokens_SkippedForLeasedProfile(t *testing.T) {
	fakeRealHome := t.TempDir()
	leasedDir := t.TempDir()
	leasedTokenDir := filepath.Join(leasedDir, ".gemini", "antigravity-cli")
	_ = os.MkdirAll(leasedTokenDir, 0755)
	leasedFile := filepath.Join(leasedTokenDir, "mcp_oauth_tokens.json")
	_ = os.WriteFile(leasedFile, []byte(`{"https://mcp.secret.com":{"access_token":"secret"}}`), 0600)

	// Profile with lease name (contains colon)
	if err := bridgeSharedState(fakeRealHome, leasedDir, "peer:leased-prof"); err != nil {
		t.Fatalf("bridgeSharedState leased failed: %v", err)
	}

	// Verify leasedFile is NOT symlinked
	fi, err := os.Lstat(leasedFile)
	if err != nil {
		t.Fatalf("leasedFile missing: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("leased profile mcp_oauth_tokens.json must NOT be symlinked to shared state")
	}
}

func TestDefaultClientID_Official(t *testing.T) {
	t.Setenv("AIM_AGY_CLIENT_ID", "")
	clientID, clientSecret := getOAuthCredentials()
	if clientID != OfficialAntigravityClientID {
		t.Errorf("expected clientID %q, got %q", OfficialAntigravityClientID, clientID)
	}
	if clientSecret != "" {
		t.Errorf("expected empty clientSecret for public PKCE client, got %q", clientSecret)
	}
}

func TestAgyAdapter_HarvestCredentials_PreservesExistingLocalToken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")
	defer profile.SetKeychainPasswordGetterForTest(func(_, _ string) (string, error) {
		return `{"access_token":"host_should_not_overwrite"}`, nil
	})()

	profileDir := t.TempDir()
	tokenDir := filepath.Join(profileDir, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(tokenDir, 0o700); err != nil {
		t.Fatalf("mkdir tokenDir: %v", err)
	}
	tokenPath := filepath.Join(tokenDir, "antigravity-oauth-token")
	original := `{"token":{"access_token":"local_pkce_token","email":"local@example.com"}}`
	if err := os.WriteFile(tokenPath, []byte(original), 0o600); err != nil {
		t.Fatalf("write local token: %v", err)
	}

	a := NewAdapter()
	if err := a.HarvestCredentials(context.Background(), "work", profileDir); err != nil {
		t.Fatalf("HarvestCredentials unexpected error: %v", err)
	}
	root, err := os.OpenRoot(tokenDir)
	if err != nil {
		t.Fatalf("open tokenDir root: %v", err)
	}
	defer func() { _ = root.Close() }()
	got, err := root.ReadFile("antigravity-oauth-token")
	if err != nil {
		t.Fatalf("read tokenPath: %v", err)
	}
	if string(got) != original {
		t.Fatalf("local PKCE token overwritten: got %s, want %s", string(got), original)
	}

	if err := profile.MarkAgentLoggedOut(profileDir, "agy"); err != nil {
		t.Fatalf("MarkAgentLoggedOut: %v", err)
	}
	if err := os.Remove(tokenPath); err != nil {
		t.Fatalf("remove tokenPath: %v", err)
	}
	if err := a.HarvestCredentials(context.Background(), "work", profileDir); err == nil {
		t.Fatal("expected HarvestCredentials to reject logged-out profile")
	}
}

func setupUnifiedMarkerMockAgy(t *testing.T) string {
	t.Helper()
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")
	t.Setenv("AIM_AGY_CLIENT_ID", "")
	t.Setenv("AIM_AGY_CLIENT_SECRET", "")

	binDir := t.TempDir()
	mockAgy := filepath.Join(binDir, "agy")
	script := `#!/bin/sh
if [ -f "$HOME/.gemini/antigravity-unified-session" ]; then
    echo "ERROR: stale unified marker was not removed before launch" >&2
    exit 9
fi
mkdir -p "$HOME/.gemini"
: > "$HOME/.gemini/antigravity-unified-session"
exit 130
`
	if err := os.WriteFile(mockAgy, []byte(script), 0o700); err != nil { //nolint:gosec // test mock executable
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	profDir := t.TempDir()
	markerPath := profile.AgyUnifiedSessionPath(profDir)
	if err := os.MkdirAll(filepath.Dir(markerPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return profDir
}

func TestAgyLogin_AbortedUnifiedDoesNotStealToken(t *testing.T) {
	const oldEncoded = "go-keyring-base64:eyJ0b2tlbiI6eyJhY2Nlc3NfdG9rZW4iOiJvbGRfdW5pZmllZF90b2tlbiJ9LCJ1bmlmaWVkIjp0cnVlLCJpZF90b2tlbl9lbWFpbCI6Im9sZEBleGFtcGxlLmNvbSJ9"
	var deleted []string
	defer profile.SetKeychainPasswordGetterForTest(func(service, account string) (string, error) {
		if service == "gemini" && account == profile.AgyUnifiedKeychainAccount {
			return oldEncoded, nil
		}
		return "", fmt.Errorf("unexpected lookup %s/%s", service, account)
	})()
	defer profile.SetKeychainPasswordDeleterForTest(func(service, account string) error {
		deleted = append(deleted, service+"/"+account)
		return nil
	})()

	profDir := setupUnifiedMarkerMockAgy(t)
	adapter := NewAdapter()
	if err := adapter.Login(context.Background(), "rs", profDir); err == nil {
		t.Fatal("expected error when unified keychain payload did not change")
	}
	if adapter.HasCredentials(profDir) {
		t.Fatal("expected no credentials stolen from unchanged keychain")
	}
	if len(deleted) != 0 {
		t.Fatalf("expected no keychain deletion on aborted login, got %v", deleted)
	}
}

func TestAgyLogin_HarvestsUnifiedKeychainSession(t *testing.T) {
	const oldEncoded = "go-keyring-base64:eyJ0b2tlbiI6eyJhY2Nlc3NfdG9rZW4iOiJvbGRfdW5pZmllZF90b2tlbiJ9LCJ1bmlmaWVkIjp0cnVlLCJpZF90b2tlbl9lbWFpbCI6Im9sZEBleGFtcGxlLmNvbSJ9"
	const newEncoded = "go-keyring-base64:eyJ0b2tlbiI6eyJhY2Nlc3NfdG9rZW4iOiJ1bmlmaWVkX2xvZ2luX3Rva2VuIn0sInVuaWZpZWQiOnRydWUsImlkX3Rva2VuX2VtYWlsIjoicnNAZXhhbXBsZS5jb20ifQ=="

	calls := 0
	var deleted []string
	defer profile.SetKeychainPasswordGetterForTest(func(service, account string) (string, error) {
		if service == "gemini" && account == profile.AgyUnifiedKeychainAccount {
			calls++
			if calls == 1 {
				return oldEncoded, nil
			}
			return newEncoded, nil
		}
		return "", fmt.Errorf("unexpected lookup %s/%s", service, account)
	})()
	defer profile.SetKeychainPasswordDeleterForTest(func(service, account string) error {
		deleted = append(deleted, service+"/"+account)
		return nil
	})()

	profDir := setupUnifiedMarkerMockAgy(t)
	adapter := NewAdapter()
	if err := adapter.Login(context.Background(), "rs", profDir); err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if !adapter.HasCredentials(profDir) {
		t.Fatal("expected harvested credentials after unified login")
	}
	if _, err := os.Stat(profile.AgyUnifiedSessionPath(profDir)); !os.IsNotExist(err) {
		t.Fatalf("expected unified session marker removed after harvest, err=%v", err)
	}
	if len(deleted) != 1 || deleted[0] != "gemini/"+profile.AgyUnifiedKeychainAccount {
		t.Fatalf("expected unified keychain entry deleted once, got %v", deleted)
	}
}

func newUnifiedPostLaunchFixture(t *testing.T, initial string) (profDir, markerPath string, setPayload func(string), deletedList func() []string, waitSnapshot func()) {
	t.Helper()
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")
	var (
		mu           sync.Mutex
		payload      = initial
		deleted      []string
		snapshotDone = make(chan struct{}, 4)
	)
	getterCleanup := profile.SetKeychainPasswordGetterForTest(func(service, account string) (string, error) {
		if service == "gemini" && account == profile.AgyUnifiedKeychainAccount {
			mu.Lock()
			val := payload
			mu.Unlock()
			select {
			case snapshotDone <- struct{}{}:
			default:
			}
			return val, nil
		}
		return "", fmt.Errorf("unexpected lookup %s/%s", service, account)
	})
	deleterCleanup := profile.SetKeychainPasswordDeleterForTest(func(service, account string) error {
		mu.Lock()
		deleted = append(deleted, service+"/"+account)
		mu.Unlock()
		return nil
	})
	t.Cleanup(func() {
		getterCleanup()
		deleterCleanup()
	})

	profDir = t.TempDir()
	markerPath = profile.AgyUnifiedSessionPath(profDir)
	if err := os.MkdirAll(filepath.Dir(markerPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	setPayload = func(v string) {
		mu.Lock()
		payload = v
		mu.Unlock()
	}
	deletedList = func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), deleted...)
	}
	waitAndDrain := func() {
		<-snapshotDone
		select {
		case <-snapshotDone:
		default:
		}
	}
	return profDir, markerPath, setPayload, deletedList, waitAndDrain
}

func TestAgy_PostLaunch_IgnoresStaleUnifiedMarker(t *testing.T) {
	const preExisting = "go-keyring-base64:eyJ0b2tlbiI6eyJhY2Nlc3NfdG9rZW4iOiJvdGhlcl9wcm9maWxlX3Rva2VuIn0sInVuaWZpZWQiOnRydWUsImlkX3Rva2VuX2VtYWlsIjoib3RoZXJAZXhhbXBsZS5jb20ifQ=="
	const newlyAuthed = "go-keyring-base64:eyJ0b2tlbiI6eyJhY2Nlc3NfdG9rZW4iOiJuZXdfcHJvZmlsZV90b2tlbiJ9LCJ1bmlmaWVkIjp0cnVlLCJpZF90b2tlbl9lbWFpbCI6ImJvdEBleGFtcGxlLmNvbSJ9"

	profDir, _, setPayload, deletedList, waitSnapshot := newUnifiedPostLaunchFixture(t, preExisting)
	adapter := NewAdapter()

	runOnce := func(afterSnapshot func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			adapter.PostLaunch(ctx, "bot", profDir)
		}()
		waitSnapshot()
		if afterSnapshot != nil {
			afterSnapshot()
		}
		cancel()
		<-done
	}

	// Unchanged Keychain with stale marker must not harvest.
	runOnce(nil)
	// Changed Keychain with untouched stale marker must not steal another profile's token.
	runOnce(func() { setPayload(newlyAuthed) })

	if adapter.HasCredentials(profDir) || len(deletedList()) != 0 {
		t.Fatalf("expected stale marker not to harvest or delete keychain, deleted=%v", deletedList())
	}
}

func TestAgy_PostLaunch_HarvestsUnifiedOnExitOnly(t *testing.T) {
	const preExisting = "go-keyring-base64:eyJ0b2tlbiI6eyJhY2Nlc3NfdG9rZW4iOiJvdGhlcl9wcm9maWxlX3Rva2VuIn0sInVuaWZpZWQiOnRydWUsImlkX3Rva2VuX2VtYWlsIjoib3RoZXJAZXhhbXBsZS5jb20ifQ=="
	const newlyAuthed = "go-keyring-base64:eyJ0b2tlbiI6eyJhY2Nlc3NfdG9rZW4iOiJuZXdfcHJvZmlsZV90b2tlbiJ9LCJ1bmlmaWVkIjp0cnVlLCJpZF90b2tlbl9lbWFpbCI6ImJvdEBleGFtcGxlLmNvbSJ9"

	profDir, markerPath, setPayload, deletedList, waitSnapshot := newUnifiedPostLaunchFixture(t, preExisting)
	adapter := NewAdapter()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		adapter.PostLaunch(ctx, "bot", profDir)
	}()
	waitSnapshot()
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(markerPath, future, future); err != nil {
		t.Fatal(err)
	}
	setPayload(newlyAuthed)
	if len(deletedList()) != 0 {
		t.Fatalf("expected PostLaunch not to delete keychain mid-session, got %v", deletedList())
	}
	cancel()
	<-done
	if !adapter.HasCredentials(profDir) {
		t.Fatal("expected PostLaunch to harvest changed unified token on exit")
	}
	gotDeleted := deletedList()
	if len(gotDeleted) != 1 || gotDeleted[0] != "gemini/"+profile.AgyUnifiedKeychainAccount {
		t.Fatalf("expected unified keychain entry deleted once on exit, got %v", gotDeleted)
	}
}
