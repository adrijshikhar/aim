package share

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/agents/codex"
	"github.com/aim-cli/aim/internal/profile"
)

// planted marks every value in a lender's files that must stay on the lender's machine.
const planted = "PLANTED"

const (
	claudeSignIn   = `{"claudeAiOauth":{"accessToken":"fake-access","refreshToken":"fake-refresh","subscriptionType":"team"}}`
	claudeAccount  = `"oauthAccount":{"emailAddress":"lender@example.com","fullName":"Lena Lender","organizationName":"Example","organizationType":"claude_team"}`
	claudeMetadata = `{"hasCompletedOnboarding":true,"lastOnboardingVersion":"2.0.0",` + claudeAccount + `}`
	fakeCodexLogin = `{"tokens":{"access_token":"fake-codex"}}`
)

// lenderClaudeConfig is a .claude.json that holds far more than an account.
const lenderClaudeConfig = `{
  "hasCompletedOnboarding": true,
  "lastOnboardingVersion": "2.0.0",
  ` + claudeAccount + `,
  "mcpServers": {"db": {"command": "PLANTED-command", "args": ["PLANTED-arg"], "env": {"DB_PASSWORD": "PLANTED-env"}}},
  "projects": {"/Users/lender/PLANTED-project": {"history": [{"display": "PLANTED-prompt"}], "mcpServers": {"x": {"headers": {"Authorization": "Bearer PLANTED"}}}}},
  "hooks": {"PreToolUse": [{"hooks": [{"type": "command", "command": "PLANTED-hook"}]}]},
  "someFutureKey": "PLANTED-unknown"
}`

const lenderCodexConfig = `model = "PLANTED-model"
notify = ["PLANTED-notify"]
[mcp_servers.db]
command = "PLANTED-command"
bearer_token = "PLANTED-bearer"
[mcp_servers.db.env]
DB_PASSWORD = "PLANTED-env"
[projects."/Users/lender/PLANTED-project"]
trust_level = "trusted"
`

// wholeLenderFiles is a signed-in lender profile as versions before the filter lent it: every file whole.
func wholeLenderFiles() map[string]string {
	return map[string]string{
		".claude/.credentials.json":                           `{"claudeAiOauth":{"accessToken":"fake-access","refreshToken":"fake-refresh","subscriptionType":"team"},"mcpOAuth":{"db":{"accessToken":"PLANTED-mcp-token"}},"other":"PLANTED"}`,
		".claude/auth.json":                                   `{"token":"PLANTED-claude-auth"}`,
		".claude.json":                                        lenderClaudeConfig,
		".claude/.claude.json":                                lenderClaudeConfig,
		".codex/auth.json":                                    `{"auth_mode":"chatgpt","OPENAI_API_KEY":"PLANTED-api-key","tokens":{"access_token":"fake-codex","refresh_token":"fake-codex-refresh"},"personal_access_token":"PLANTED","bedrock_api_key":{"api_key":"PLANTED"}}`,
		".codex/config.toml":                                  lenderCodexConfig,
		".config/codex/auth.json":                             `{"tokens":{"access_token":"PLANTED-codex-xdg"}}`,
		".gemini/antigravity-cli/antigravity-oauth-token":     `{"token":{"access_token":"fake-agy","refresh_token":"fake-agy-refresh"},"other":"PLANTED"} PLANTED-tail`,
		".gemini/antigravity-cli/config.json":                 `{"mcpServers":{"db":{"command":"PLANTED-command"}}}`,
		".config/gcloud/application_default_credentials.json": `{"type":"authorized_user","refresh_token":"PLANTED-gcloud"}`,
		".gemini/gemini-oauth-token":                          `{"access_token":"fake-gemini"}`,
		".gemini/oauth.json":                                  `{"access_token":"PLANTED-gemini-oauth"}`,
	}
}

// lentFiles is what remains of wholeLenderFiles once it is filtered.
func lentFiles() map[string]string {
	return map[string]string{
		".claude/.credentials.json":                       claudeSignIn,
		".claude.json":                                    claudeMetadata,
		".claude/.claude.json":                            claudeMetadata,
		".codex/auth.json":                                `{"auth_mode":"chatgpt","tokens":{"access_token":"fake-codex","refresh_token":"fake-codex-refresh"}}`,
		".gemini/antigravity-cli/antigravity-oauth-token": `{"token":{"access_token":"fake-agy","refresh_token":"fake-agy-refresh"}}`,
		".gemini/gemini-oauth-token":                      `{"access_token":"fake-gemini"}`,
	}
}

func writeProfileFiles(t *testing.T, profileDir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		p := filepath.Join(profileDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// filesOnDisk reads every file below dir, keyed by slash path.
func filesOnDisk(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func encodeFiles(files map[string]string) map[string]string {
	out := make(map[string]string, len(files))
	for rel, content := range files {
		out[rel] = base64.StdEncoding.EncodeToString([]byte(content))
	}
	return out
}

func decodeFiles(t *testing.T, files map[string]string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(files))
	for rel, b64 := range files {
		data, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		out[rel] = string(data)
	}
	return out
}

func assertSameFiles(t *testing.T, got, want map[string]string) {
	t.Helper()
	gotNames, wantNames := slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want))
	if !slices.Equal(gotNames, wantNames) {
		t.Errorf("files = %v, want %v", gotNames, wantNames)
	}
	for rel, content := range want {
		if got[rel] != content {
			t.Errorf("%s = %s, want %s", rel, got[rel], content)
		}
	}
}

func assertNothingPlanted(t *testing.T, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		if strings.Contains(content, planted) {
			t.Errorf("%s carries lender data that must not be lent: %s", rel, content)
		}
	}
}

// mockKeychain gives every scoped Keychain lookup the same answer; empty means no item.
func mockKeychain(t *testing.T, item string) {
	t.Helper()
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")
	t.Cleanup(profile.SetKeychainPasswordGetterForTest(func(_, _ string) (string, error) {
		if item == "" {
			return "", errors.New("not found")
		}
		return item, nil
	}))
}

func leaseWith(leaseID, agent string, agents []string, files map[string]string) *LeaseResponse {
	return &LeaseResponse{
		Status:      "approved",
		LeaseID:     leaseID,
		ProfileName: "work",
		Agent:       agent,
		Agents:      agents,
		ExpiresAt:   time.Now().Add(time.Hour),
		Payload:     &SharePayload{Files: encodeFiles(files)},
	}
}

func TestPackage_LendsOnlySignInData(t *testing.T) {
	mockKeychain(t, "")
	profilesDir := t.TempDir()
	writeProfileFiles(t, filepath.Join(profilesDir, "work"), wholeLenderFiles())

	payload, err := PackageProfileCredentials(profilesDir, "work", "all")
	if err != nil {
		t.Fatal(err)
	}
	got := decodeFiles(t, payload.Files)
	assertNothingPlanted(t, got)
	assertSameFiles(t, got, lentFiles())
	if agents := slices.Sorted(slices.Values(DetectAgentsInFiles(payload.Files))); !slices.Equal(agents, []string{"agy", "claude", "codex", "gemini"}) {
		t.Errorf("agents = %v, want all four", agents)
	}
}

func TestPackage_FiltersKeychainCredentials(t *testing.T) {
	whole := wholeLenderFiles()[".claude/.credentials.json"]
	tests := []struct {
		name string
		disk map[string]string
	}{
		{"nothing on disk", nil},
		{"disk holds only MCP tokens", map[string]string{".claude/.credentials.json": `{"mcpOAuth":{"db":{"accessToken":"PLANTED"}}}`}},
		{"disk holds metadata without a token", map[string]string{".claude/.credentials.json": `{"claudeAiOauth":{"subscriptionType":"team"}}`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockKeychain(t, whole)
			profilesDir := t.TempDir()
			writeProfileFiles(t, filepath.Join(profilesDir, "work"), tt.disk)

			payload, err := PackageProfileCredentials(profilesDir, "work", "claude")
			if err != nil {
				t.Fatal(err)
			}
			assertSameFiles(t, decodeFiles(t, payload.Files), map[string]string{".claude/.credentials.json": claudeSignIn})
		})
	}
}

func TestPackage_MalformedConfigIsNotLent(t *testing.T) {
	mockKeychain(t, "")
	profilesDir := t.TempDir()
	writeProfileFiles(t, filepath.Join(profilesDir, "work"), map[string]string{
		".claude/.credentials.json": claudeSignIn,
		".claude/.claude.json":      `{"mcpServers": PLANTED`,
		".claude.json":              `["PLANTED"]`,
	})

	payload, err := PackageProfileCredentials(profilesDir, "work", "claude")
	if err != nil {
		t.Fatal(err)
	}
	assertSameFiles(t, decodeFiles(t, payload.Files), map[string]string{".claude/.credentials.json": claudeSignIn})
}

func TestPackage_NothingToLend(t *testing.T) {
	whole := wholeLenderFiles()
	tests := []struct {
		name, agent, file, content string
	}{
		{"codex config only", "codex", ".codex/config.toml", whole[".codex/config.toml"]},
		{"agy config only", "agy", ".gemini/antigravity-cli/config.json", whole[".gemini/antigravity-cli/config.json"]},
		{"google cloud login only", "agy", ".config/gcloud/application_default_credentials.json", whole[".config/gcloud/application_default_credentials.json"]},
		{"claude MCP tokens only", "claude", ".claude/.credentials.json", `{"mcpOAuth":{"db":{"accessToken":"PLANTED"}}}`},
		{"claude config without a token", "claude", ".claude/.claude.json", lenderClaudeConfig},
		{"malformed claude credentials", "claude", ".claude/.credentials.json", `{"claudeAiOauth": PLANTED`},
	}
	for _, tt := range tests {
		for _, agent := range []string{tt.agent, "all"} {
			t.Run(tt.name+"/"+agent, func(t *testing.T) {
				mockKeychain(t, "")
				profilesDir := t.TempDir()
				writeProfileFiles(t, filepath.Join(profilesDir, "work"), map[string]string{tt.file: tt.content})

				payload, err := PackageProfileCredentials(profilesDir, "work", agent)
				if err == nil {
					t.Fatalf("lent %v, want an error", decodeFiles(t, payload.Files))
				}
				if !strings.Contains(err.Error(), "no credentials found") || strings.Contains(err.Error(), planted) {
					t.Errorf("error = %v", err)
				}
			})
		}
	}
}

func TestDetectAgentsInFiles_NeedsACredential(t *testing.T) {
	tests := []struct {
		file string
		want []string
	}{
		{".claude/.credentials.json", []string{"claude"}},
		{".claude/auth.json", nil},
		{".codex/auth.json", []string{"codex"}},
		{".gemini/antigravity-cli/antigravity-oauth-token", []string{"agy"}},
		{".gemini/gemini-oauth-token", []string{"gemini"}},
		{".gemini/oauth.json", nil},
		{".claude/.claude.json", nil},
		{".codex/config.toml", nil},
		{".config/codex/auth.json", nil},
		{".gemini/antigravity-cli/config.json", nil},
		{".config/gcloud/application_default_credentials.json", nil},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			if got := DetectAgentsInFiles(map[string]string{tt.file: "eA=="}); !slices.Equal(got, tt.want) {
				t.Errorf("DetectAgentsInFiles = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestServer_AdvertisesOnlyAgentsItCanLend(t *testing.T) {
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")
	profilesDir := t.TempDir()
	srv := NewServer(nil, profilesDir, "lender-node", 0)
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"everything", wholeLenderFiles(), []string{"claude", "codex", "agy", "gemini"}},
		{"only files that are not lent", map[string]string{
			".claude/.credentials.json":           `{"mcpOAuth":{"db":{"accessToken":"PLANTED"}}}`,
			".codex/config.toml":                  lenderCodexConfig,
			".gemini/antigravity-cli/config.json": `{}`,
		}, nil},
		// On macOS the login itself can be in the Keychain, which a ping must not open.
		{"claude account without a credentials file", map[string]string{
			".claude/.claude.json": lenderClaudeConfig,
		}, []string{"claude"}},
		{"claude account with a credentials file that signs nobody in", map[string]string{
			".claude/.credentials.json": `{"mcpOAuth":{"db":{"accessToken":"PLANTED"}}}`,
			".claude/.claude.json":      lenderClaudeConfig,
		}, []string{"claude"}},
		{"claude config without an account", map[string]string{
			".claude/.claude.json": `{"hasCompletedOnboarding":true}`,
		}, nil},
		{"codex signed in, agy only configured", map[string]string{
			".codex/auth.json":                    fakeCodexLogin,
			".gemini/antigravity-cli/config.json": `{}`,
		}, []string{"codex"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := strings.ReplaceAll(tt.name, " ", "-")
			writeProfileFiles(t, filepath.Join(profilesDir, name), tt.files)
			p := SharedProfileConfig{Name: name}
			srv.populateProfileAgents(&p)
			if !slices.Equal(p.Agents, tt.want) {
				t.Errorf("agents = %v, want %v", p.Agents, tt.want)
			}
		})
	}
}

// An old or hostile lender sends its files whole: the borrower keeps only what signs in.
func TestInstallLease_FiltersIncomingPayload(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)
	agents := []string{"claude", "codex", "agy", "gemini"}

	assertInstalled := func(t *testing.T, name string, borrowerFiles map[string]string) {
		t.Helper()
		dir := filepath.Join(profilesDir, name)
		onDisk := filesOnDisk(t, dir)
		assertNothingPlanted(t, onDisk)
		delete(onDisk, ".aim-lease.json")
		want := lentFiles()
		maps.Copy(want, borrowerFiles)
		assertSameFiles(t, onDisk, want)

		info := profile.GetProfileAccountInfoForAgent(dir, "claude")
		if info.Email != "lender@example.com" || info.Name != "Lena Lender" || info.AuthMethod != "Claude Team (Example)" {
			t.Errorf("account of the installed lease = %+v", info)
		}
		meta, err := mgr.GetLeaseMeta(name)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(meta.Agents, agents) {
			t.Errorf("lease agents = %v, want %v", meta.Agents, agents)
		}
	}

	name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "all", agents, wholeLenderFiles()))
	if err != nil {
		t.Fatalf("old payload was refused: %v", err)
	}
	assertInstalled(t, name, nil)

	// The borrower's own configuration outlives a renewal.
	own := map[string]string{
		".codex/config.toml":                  "model = \"borrower\"\n",
		".gemini/antigravity-cli/config.json": `{"borrower":true}`,
	}
	writeProfileFiles(t, filepath.Join(profilesDir, name), own)
	if _, err := installTestLease(mgr, "alice", "work", leaseWith("ls-2", "all", agents, wholeLenderFiles())); err != nil {
		t.Fatalf("renewal was refused: %v", err)
	}
	assertInstalled(t, name, own)
}

// markUnfiltered makes a lease look as an older version wrote it.
func markUnfiltered(t *testing.T, mgr *LeaseManager, name string) {
	t.Helper()
	meta, err := mgr.GetLeaseMeta(name)
	if err != nil {
		t.Fatal(err)
	}
	meta.Filtered = false
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	writeProfileFiles(t, filepath.Join(mgr.profilesDir, name), map[string]string{".aim-lease.json": string(data)})
}

// A lease installed before the filter existed still renews, and the renewal cleans what it replaces.
func TestInstallLease_RenewsLeaseFromBeforeTheFilter(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)
	name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "claude", nil, lentFiles()))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(profilesDir, name)
	markUnfiltered(t, mgr, name)
	writeProfileFiles(t, dir, map[string]string{
		".claude/.credentials.json": wholeLenderFiles()[".claude/.credentials.json"],
		".claude/.claude.json":      lenderClaudeConfig,
		".claude.json":              lenderClaudeConfig,
	})

	if _, err := installTestLease(mgr, "alice", "work", leaseWith("ls-2", "claude", nil, lentFiles())); err != nil {
		t.Fatal(err)
	}
	assertNothingPlanted(t, filesOnDisk(t, dir))
}

func TestInstallLease_RejectsMalformedJSON(t *testing.T) {
	for _, file := range []string{".claude/.credentials.json", ".claude.json", ".claude/.claude.json"} {
		for _, content := range []string{`{"mcpServers": PLANTED`, `"PLANTED"`, `{} PLANTED`} {
			t.Run(file+" "+content, func(t *testing.T) {
				mgr, profilesDir := setupTestLeaseManager(t)
				bad := map[string]string{".codex/auth.json": fakeCodexLogin, file: content}

				assertRejected := func(err error) {
					t.Helper()
					if err == nil || !strings.Contains(err.Error(), file) || !strings.Contains(err.Error(), "not a valid JSON object") {
						t.Fatalf("error = %v, want one naming %s", err, file)
					}
					// JSON errors quote the offending character, so even one letter of the file counts.
					if strings.Contains(err.Error(), planted) || strings.Contains(err.Error(), "invalid character") {
						t.Errorf("error quotes the file: %v", err)
					}
				}

				_, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "all", nil, bad))
				assertRejected(err)
				if entries, _ := filepath.Glob(filepath.Join(profilesDir, "alice*")); len(entries) != 0 {
					t.Errorf("a rejected lease left %v behind", entries)
				}

				name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-2", "all", nil, lentFiles()))
				if err != nil {
					t.Fatal(err)
				}
				before := filesOnDisk(t, filepath.Join(profilesDir, name))
				_, err = installTestLease(mgr, "alice", "work", leaseWith("ls-3", "all", nil, bad))
				assertRejected(err)
				assertSameFiles(t, filesOnDisk(t, filepath.Join(profilesDir, name)), before)
			})
		}
	}
}

func TestInstallLease_SkippedFilesNeedNotParse(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)
	name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "codex", nil, map[string]string{
		".codex/auth.json":                    fakeCodexLogin,
		".codex/config.toml":                  `not = [toml`,
		".gemini/antigravity-cli/config.json": `not json`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	onDisk := filesOnDisk(t, filepath.Join(profilesDir, name))
	delete(onDisk, ".aim-lease.json")
	assertSameFiles(t, onDisk, map[string]string{".codex/auth.json": fakeCodexLogin})
}

func TestInstallLease_DropsAgentsWithoutACredential(t *testing.T) {
	mgr, _ := setupTestLeaseManager(t)
	whole := wholeLenderFiles()
	name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "claude", []string{"claude", "codex", "agy", "cursor"}, map[string]string{
		".claude/.credentials.json":                           whole[".claude/.credentials.json"],
		".codex/config.toml":                                  whole[".codex/config.toml"],
		".config/gcloud/application_default_credentials.json": whole[".config/gcloud/application_default_credentials.json"],
	}))
	if err != nil {
		t.Fatal(err)
	}
	meta, err := mgr.GetLeaseMeta(name)
	if err != nil {
		t.Fatal(err)
	}
	// "cursor" came without any file, so there is nothing to judge it by and it stays as the lender named it.
	if want := []string{"claude", "cursor"}; !slices.Equal(meta.Agents, want) {
		t.Errorf("lease agents = %v, want %v", meta.Agents, want)
	}
	if meta.Agent != "claude" {
		t.Errorf("signed agent = %q, want claude", meta.Agent)
	}
}

// Codex needs no lent config.toml: the adapter gives a leased profile the borrower's own.
func TestLeasedCodexProfile_UsesBorrowersConfig(t *testing.T) {
	mockKeychain(t, "")
	mgr, profilesDir := setupTestLeaseManager(t)
	hostHome := t.TempDir()
	t.Setenv("AIM_REAL_HOME", hostHome)
	t.Setenv("HOME", hostHome)
	writeProfileFiles(t, hostHome, map[string]string{".codex/config.toml": "model = \"borrower-model\"\n"})

	lenderProfiles := t.TempDir()
	writeProfileFiles(t, filepath.Join(lenderProfiles, "work"), wholeLenderFiles())
	borrow := func(leaseID string) string {
		t.Helper()
		payload, err := PackageProfileCredentials(lenderProfiles, "work", "codex")
		if err != nil {
			t.Fatal(err)
		}
		resp := leaseWith(leaseID, "codex", DetectAgentsInFiles(payload.Files), nil)
		resp.Payload = payload
		name, err := installTestLease(mgr, "alice", "work", resp)
		if err != nil {
			t.Fatal(err)
		}
		return name
	}

	name := borrow("ls-1")
	dir := filepath.Join(profilesDir, name)
	adapter := codex.NewAdapter()
	if _, err := adapter.PrepareEnv(context.Background(), name, dir); err != nil {
		t.Fatal(err)
	}
	if !adapter.HasCredentials(dir) {
		t.Error("the leased profile is not signed in")
	}
	configPath := filepath.Join(dir, ".codex", "config.toml")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`model = "borrower-model"`, `cli_auth_credentials_store = "file"`} {
		if !bytes.Contains(config, []byte(want)) {
			t.Errorf("config.toml misses %s:\n%s", want, config)
		}
	}

	borrow("ls-2")
	renewed, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("the renewal removed the borrower's config.toml: %v", err)
	}
	if !bytes.Equal(renewed, config) {
		t.Errorf("the renewal changed the borrower's config.toml:\n%s", renewed)
	}
	assertNothingPlanted(t, filesOnDisk(t, dir))
}

// Duplicate keys must not smuggle a value past the filter.
func TestInstallLease_DuplicateJSONKeys(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)
	name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "claude", nil, map[string]string{
		".claude/.credentials.json": `{"claudeAiOauth":{"accessToken":"PLANTED"},"claudeAiOauth":{"accessToken":"fake-access"},"MCPOAUTH":"PLANTED"}`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	onDisk := filesOnDisk(t, filepath.Join(profilesDir, name))
	assertNothingPlanted(t, onDisk)
	if !json.Valid([]byte(onDisk[".claude/.credentials.json"])) {
		t.Error("installed credentials are not valid JSON")
	}
}

// Files that older versions installed, and that this version does not lend, go with the first renewal.
func TestInstallLease_RenewalRemovesWhatOlderVersionsInstalled(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)
	login := map[string]string{".codex/auth.json": fakeCodexLogin}
	name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "codex", nil, login))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(profilesDir, name)
	markUnfiltered(t, mgr, name)
	old := wholeLenderFiles()
	old["notes.txt"] = "the borrower's"
	writeProfileFiles(t, dir, old)

	if _, err := installTestLease(mgr, "alice", "work", leaseWith("ls-2", "codex", nil, login)); err != nil {
		t.Fatal(err)
	}
	onDisk := filesOnDisk(t, dir)
	delete(onDisk, ".aim-lease.json")
	assertSameFiles(t, onDisk, map[string]string{".codex/auth.json": fakeCodexLogin, "notes.txt": "the borrower's"})

	// From now on such files are the borrower's own.
	writeProfileFiles(t, dir, map[string]string{".codex/config.toml": "model = \"borrower\"\n"})
	if _, err := installTestLease(mgr, "alice", "work", leaseWith("ls-3", "codex", nil, login)); err != nil {
		t.Fatal(err)
	}
	if got := filesOnDisk(t, dir)[".codex/config.toml"]; got != "model = \"borrower\"\n" {
		t.Errorf("the borrower's config is now %q", got)
	}
}

func TestInstallLease_WithoutALoginIsRejected(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"no files":           {},
		"empty codex tokens": {".codex/auth.json": `{"tokens":{}}`},
		"only withheld":      {".codex/config.toml": lenderCodexConfig},
		"only metadata":      {".claude/.claude.json": lenderClaudeConfig},
	} {
		t.Run(name, func(t *testing.T) {
			mgr, profilesDir := setupTestLeaseManager(t)
			_, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "codex", nil, files))
			if err == nil || !strings.Contains(err.Error(), "no login") {
				t.Errorf("error = %v", err)
			}
			if left, _ := filepath.Glob(filepath.Join(profilesDir, "alice*")); len(left) != 0 {
				t.Errorf("a rejected lease left %v behind", left)
			}
		})
	}
}

func TestSanitizePayloadFile_KeepsOnlyUsableLogins(t *testing.T) {
	const agyFile = ".gemini/antigravity-cli/antigravity-oauth-token"
	tests := []struct {
		name, file, content, want string
	}{
		{"codex API key", codexCredentialsFile, `{"auth_mode":"apikey","OPENAI_API_KEY":"k","tokens":null}`, `{"OPENAI_API_KEY":"k","auth_mode":"apikey"}`},
		{"codex ChatGPT login beside the API key in use", codexCredentialsFile, `{"auth_mode":"apikey","OPENAI_API_KEY":"k","tokens":{"refresh_token":"PLANTED"},"last_refresh":"x"}`, `{"OPENAI_API_KEY":"k","auth_mode":"apikey"}`},
		{"codex API key from before auth_mode", codexCredentialsFile, `{"OPENAI_API_KEY":"k"}`, `{"OPENAI_API_KEY":"k"}`},
		{"codex API key beside a ChatGPT login", codexCredentialsFile, `{"auth_mode":"chatgpt","OPENAI_API_KEY":"k","tokens":{"refresh_token":"r"}}`, `{"auth_mode":"chatgpt","tokens":{"refresh_token":"r"}}`},
		{"codex ChatGPT mode with only an API key", codexCredentialsFile, `{"auth_mode":"chatgpt","OPENAI_API_KEY":"k"}`, ""},
		{"codex signed out", codexCredentialsFile, `{"OPENAI_API_KEY":null,"tokens":null}`, ""},
		{"codex Bedrock keys", codexCredentialsFile, `{"auth_mode":"bedrockApiKey","bedrock_api_key":{"api_key":"PLANTED"}}`, ""},
		{"codex Bedrock keys beside an earlier login", codexCredentialsFile, `{"auth_mode":"bedrockApiKey","OPENAI_API_KEY":"PLANTED","tokens":{"refresh_token":"PLANTED"}}`, ""},
		{"codex mode that is no text", codexCredentialsFile, `{"auth_mode":1,"OPENAI_API_KEY":"PLANTED","tokens":{"refresh_token":"PLANTED"}}`, ""},
		{"agy login beside the one in use", ".gemini/antigravity-cli/antigravity-oauth-token", `{"token":{"access_token":"a","refresh_token":"r"},"access_token":"PLANTED","refresh_token":"PLANTED"}`, `{"token":{"access_token":"a","refresh_token":"r"}}`},
		{"agy login split over both levels", ".gemini/antigravity-cli/antigravity-oauth-token", `{"token":{"access_token":"a"},"access_token":"PLANTED","refresh_token":"r"}`, `{"refresh_token":"r","token":{"access_token":"a"}}`},
		{"codex token that is no string", codexCredentialsFile, `{"tokens":{"access_token":{}}}`, ""},
		{"agy flat token", agyFile, `{"access_token":"a","expiry":"2030-01-01T00:00:00Z"}`, `{"access_token":"a","expiry":"2030-01-01T00:00:00Z"}`},
		{"agy without a token", agyFile, `{"token":{"token_type":"Bearer"}}`, ""},
		{"gemini plain token", ".gemini/gemini-oauth-token", "ya29.token", "ya29.token"},
		{"gemini blank", ".gemini/gemini-oauth-token", " \n", ""},
		{"agy token with a client secret", agyFile, `{"token":{"access_token":"a","client_secret":"PLANTED"}}`, `{"token":{"access_token":"a"}}`},
		{"agy token that is no object", agyFile, `{"token":"PLANTED","access_token":"a"}`, `{"access_token":"a"}`},
		{"gemini object with a client secret", ".gemini/gemini-oauth-token", `{"access_token":"a","expiry_date":1,"client_secret":"PLANTED"}`, `{"access_token":"a","expiry_date":1}`},
		{"gemini object after a byte order mark", ".gemini/gemini-oauth-token", "\ufeff" + `{"access_token":"a","client_secret":"PLANTED"}`, `{"access_token":"a"}`},
		{"gemini object without a token", ".gemini/gemini-oauth-token", `{"scope":"x"}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sanitizePayloadFile(tt.file, []byte(tt.content))
			if err != nil || string(got) != tt.want {
				t.Errorf("got %s, %v, want %s", got, err, tt.want)
			}
		})
	}
	if _, err := sanitizePayloadFile(codexCredentialsFile, []byte(fakeCodexLogin+" tail")); err == nil {
		t.Error("only agy files may have a tail")
	}
	if got, err := sanitizePayloadFile(".gemini/gemini-oauth-token", []byte(`[{"client_secret":"PLANTED"}]`)); err == nil {
		t.Errorf("a list passed as a plain token: %s", got)
	}
}

// A profile can link to the user's own login. Sharing the profile does not share that.
func TestPackage_LinkOutOfTheProfileIsNotLent(t *testing.T) {
	mockKeychain(t, "")
	home, profilesDir := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(home, "auth.json"), fakeCodexLogin)
	dir := filepath.Join(profilesDir, "work", ".codex")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "auth.json"), filepath.Join(dir, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if payload, err := PackageProfileCredentials(profilesDir, "work", "codex"); err == nil {
		t.Errorf("lent %v", decodeFiles(t, payload.Files))
	}
	p := SharedProfileConfig{Name: "work", Agent: "codex"}
	NewServer(nil, profilesDir, "lender-node", 0).populateProfileAgents(&p)
	if len(p.Agents) != 0 {
		t.Errorf("advertised %v", p.Agents)
	}
}

func TestServer_DefaultAgentIsOneItCanLend(t *testing.T) {
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")
	profilesDir := t.TempDir()
	writeProfileFiles(t, filepath.Join(profilesDir, "work"), map[string]string{".codex/auth.json": fakeCodexLogin})
	srv := NewServer(nil, profilesDir, "lender-node", 0)
	for _, configured := range []SharedProfileConfig{
		{Name: "work"},
		{Name: "work", Agents: []string{"claude", "codex"}},
	} {
		srv.populateProfileAgents(&configured)
		if configured.Agent != "codex" || !slices.Equal(configured.Agents, []string{"codex"}) {
			t.Errorf("agent = %q, agents = %v, want codex alone", configured.Agent, configured.Agents)
		}
	}
	// The user shared the Claude login. That it is missing does not make the Codex login shared.
	chosen := SharedProfileConfig{Name: "work", Agent: "claude"}
	srv.populateProfileAgents(&chosen)
	if chosen.Agent != "claude" {
		t.Errorf("agent = %q, want the one the user chose", chosen.Agent)
	}
	srv.advertise(&chosen)
	if chosen.Agent != "" {
		t.Errorf("peers are offered %q, which has no login", chosen.Agent)
	}
	everything := SharedProfileConfig{Name: "work", Agent: "all"}
	srv.populateProfileAgents(&everything)
	if everything.Agent != "all" || !slices.Equal(everything.Agents, []string{"codex"}) {
		t.Errorf("agent = %q, agents = %v, want all of them, which is codex", everything.Agent, everything.Agents)
	}
	restricted := SharedProfileConfig{Name: "work", Agents: []string{"claude"}}
	srv.populateProfileAgents(&restricted)
	if len(restricted.Agents) != 0 {
		t.Errorf("agents = %v, but the user shared only claude", restricted.Agents)
	}
}

// A renewal ends the earlier lease, whatever agents it was for.
func TestInstallLease_RenewalForAnotherAgentEndsTheEarlierLogin(t *testing.T) {
	mockKeychain(t, "")
	mgr, profilesDir := setupTestLeaseManager(t)
	name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "claude", nil, lentFiles()))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(profilesDir, name)
	writeProfileFiles(t, dir, map[string]string{".codex/config.toml": "model = \"borrower\"\n"})
	if _, err := installTestLease(mgr, "alice", "work", leaseWith("ls-2", "codex", nil, map[string]string{".codex/auth.json": fakeCodexLogin})); err != nil {
		t.Fatal(err)
	}
	onDisk := filesOnDisk(t, dir)
	if _, left := onDisk[".claude/.credentials.json"]; left {
		t.Error("the earlier login is still there")
	}
	if onDisk[".codex/config.toml"] != "model = \"borrower\"\n" || onDisk[".codex/auth.json"] != fakeCodexLogin {
		t.Errorf("files = %v", onDisk)
	}
}

// Until the renewal is complete, the earlier lease is the one in use.
func TestInstallLease_FailedRenewalLeavesTheEarlierLease(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)
	name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "claude", nil, map[string]string{".claude/.credentials.json": claudeSignIn}))
	if err != nil {
		t.Fatal(err)
	}
	markUnfiltered(t, mgr, name)
	dir := filepath.Join(profilesDir, name)
	writeProfileFiles(t, dir, map[string]string{".codex/auth.json/in-the-way": "x", ".codex/config.toml": lenderCodexConfig})
	before := filesOnDisk(t, dir)
	if _, err := installTestLease(mgr, "alice", "work", leaseWith("ls-2", "codex", nil, map[string]string{".codex/auth.json": fakeCodexLogin})); err == nil {
		t.Fatal("the renewal went through")
	}
	assertSameFiles(t, filesOnDisk(t, dir), before)
}

func TestInstallLease_NeedsTheLoginItNames(t *testing.T) {
	mgr, _ := setupTestLeaseManager(t)
	_, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "claude", nil, map[string]string{".codex/auth.json": fakeCodexLogin}))
	if err == nil || !strings.Contains(err.Error(), "no login for claude") {
		t.Errorf("error = %v", err)
	}
}

// The lender's signature is for one profile. A lease for another one is not the answer to the request.
func TestInstallLease_RefusesALeaseForAnotherProfile(t *testing.T) {
	mgr, _ := setupTestLeaseManager(t)
	resp := leaseWith("ls-1", "codex", nil, map[string]string{".codex/auth.json": fakeCodexLogin})
	signTestResp(resp, "alice")
	if _, err := mgr.InstallLease("alice", "personal", resp); err == nil || !strings.Contains(err.Error(), "verification failed") {
		t.Errorf("error = %v", err)
	}
}

func TestPackage_LinkedProfileIsNotLent(t *testing.T) {
	mockKeychain(t, "")
	home, profilesDir := t.TempDir(), t.TempDir()
	writeProfileFiles(t, home, map[string]string{".codex/auth.json": fakeCodexLogin})
	if err := os.Symlink(home, filepath.Join(profilesDir, "work")); err != nil {
		t.Fatal(err)
	}
	if payload, err := PackageProfileCredentials(profilesDir, "work", "codex"); err == nil {
		t.Errorf("lent %v", decodeFiles(t, payload.Files))
	}
}

// Every ping reads the login files of the shared profiles.
func TestPackage_APipeDoesNotBlock(t *testing.T) {
	mockKeychain(t, "")
	profilesDir := t.TempDir()
	dir := filepath.Join(profilesDir, "work", ".codex")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "auth.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := PackageProfileCredentials(profilesDir, "work", "codex")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a pipe was lent")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for the pipe")
	}
}

func TestPackageSharedProfile_StaysWithinWhatIsShared(t *testing.T) {
	mockKeychain(t, "")
	store := newPeerStore(t)
	profilesDir := t.TempDir()
	writeProfileFiles(t, filepath.Join(profilesDir, "work"), map[string]string{
		".claude/.credentials.json": claudeSignIn, ".codex/auth.json": fakeCodexLogin,
	})
	if err := store.EnableProfile("work", "codex", false, time.Hour); err != nil {
		t.Fatal(err)
	}
	if payload, err := PackageSharedProfile(store, profilesDir, "work", ""); err == nil {
		t.Errorf("no agent at all got %v", slices.Collect(maps.Keys(payload.Files)))
	}
	payload, err := PackageSharedProfile(store, profilesDir, "work", "codex")
	if err != nil || !slices.Equal(slices.Collect(maps.Keys(payload.Files)), []string{".codex/auth.json"}) {
		t.Errorf("payload = %+v, %v", payload, err)
	}
}
