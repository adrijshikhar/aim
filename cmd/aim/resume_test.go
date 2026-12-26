package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/agents"
	"github.com/aim-cli/aim/internal/agents/agy"
	"github.com/aim-cli/aim/internal/agents/claude"
	"github.com/aim-cli/aim/internal/agents/codex"
	"github.com/aim-cli/aim/internal/profile"
	"github.com/aim-cli/aim/internal/session"
)

func TestResumeCmd_ArgValidation(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("AIM_REAL_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(agy.NewAdapter())
	reg.Register(codex.NewAdapter())
	pm := profile.NewProfileManager(tempDir)

	var buf bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)

	// Missing args
	cmd.SetArgs([]string{"resume"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "requires <agent> and <profile>") {
		t.Errorf("expected error requiring agent and profile, got: %v", err)
	}

	// Missing session ID
	buf.Reset()
	cmd.SetArgs([]string{"resume", "agy", "work"})
	err = cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "session ID") {
		t.Errorf("expected error requiring session ID, got: %v", err)
	}
}

func TestResumeCmd_NotFound(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("AIM_REAL_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(agy.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	_, _ = pm.EnsureProfile("work")

	var buf bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"resume", "agy", "work", "nonexistent-session-id"})

	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "session not found") {
		t.Errorf("expected session not found error, got: %v", err)
	}
}

func TestResumeCmd_CatalystBriefCreation(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not found in PATH")
	}

	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("AIM_REAL_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	// Initialize git repo in tempDir
	_ = exec.Command(gitBin, "-C", tempDir, "init").Run()
	_ = exec.Command(gitBin, "-C", tempDir, "checkout", "-b", "feat/my-feature").Run()

	reg := agents.NewRegistry()
	reg.Register(agy.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	_, _ = pm.EnsureProfile("work")

	// Create mock Antigravity session in profile "work"
	agyDbDir := filepath.Join(tempDir, "profiles", "work", ".gemini", "antigravity-cli")
	_ = os.MkdirAll(agyDbDir, 0755)
	dbPath := filepath.Join(agyDbDir, "conversation_summaries.db")

	schema := `
CREATE TABLE conversation_summaries (
	conversation_id TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT '',
	preview TEXT NOT NULL DEFAULT '',
	last_modified_time DATETIME NOT NULL
);
INSERT INTO conversation_summaries (conversation_id, title, preview, last_modified_time)
VALUES ('775e6ada-1595-4e7e-84fa-ce0ea71e3007', 'Resume Handoff Request', 'Summary of handoff', '2026-09-14 10:00:00');
`
	if err := exec.Command(sqliteBin, dbPath, schema).Run(); err != nil {
		t.Fatalf("failed to seed mock sqlite DB: %v", err)
	}

	// Also create mock fake binary for agy so executeRun doesn't fail on LookPath
	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeAgy := filepath.Join(fakeBinDir, "agy")
	_ = os.WriteFile(fakeAgy, []byte("#!/bin/sh\nexit 0\n"), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	var buf bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"resume", "agy", "work", "775e6ada", "--catalyst", "--force"})

	// Change working dir to git repo
	t.Chdir(tempDir)

	_ = cmd.Execute()

	// Verify Catalyst handoff brief was created
	handoffPath := filepath.Join(tempDir, ".catalyst", "handoffs", "feat-my-feature.json")
	if fi, err := os.Stat(handoffPath); err != nil || fi.Size() == 0 {
		t.Errorf("expected handoff brief at %s, err: %v", handoffPath, err)
	}
}

func TestResumeCmd_CatalystBriefCreation_UsesSessionWorkingDirRepo(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not found in PATH")
	}

	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}

	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("AIM_REAL_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	// Caller repo (repo A)
	repoA := filepath.Join(tempDir, "repo-a")
	_ = os.MkdirAll(repoA, 0755)
	_ = exec.Command(gitBin, "-C", repoA, "init").Run()
	_ = exec.Command(gitBin, "-C", repoA, "checkout", "-b", "caller-branch").Run()

	// Session repo (repo B)
	repoB := filepath.Join(tempDir, "repo-b")
	_ = os.MkdirAll(repoB, 0755)
	_ = exec.Command(gitBin, "-C", repoB, "init").Run()
	_ = exec.Command(gitBin, "-C", repoB, "checkout", "-b", "session-branch").Run()

	reg := agents.NewRegistry()
	reg.Register(agy.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	_, _ = pm.EnsureProfile("work")

	// Create mock Antigravity session in profile "work" pointing to repoB as CWD
	agyDbDir := filepath.Join(tempDir, "profiles", "work", ".gemini", "antigravity-cli")
	_ = os.MkdirAll(agyDbDir, 0755)
	dbPath := filepath.Join(agyDbDir, "conversation_summaries.db")

	schema := fmt.Sprintf(`
CREATE TABLE conversation_summaries (
	conversation_id TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT '',
	preview TEXT NOT NULL DEFAULT '',
	last_modified_time DATETIME NOT NULL,
	workspace_uris TEXT DEFAULT '',
	step_count INTEGER DEFAULT 1
);
INSERT INTO conversation_summaries (conversation_id, title, preview, last_modified_time, workspace_uris, step_count)
VALUES ('885e6ada-1595-4e7e-84fa-ce0ea71e3008', 'Remote Repo Handoff', 'Handoff preview', '2026-09-14 10:00:00', '["%s"]', 1);
`, repoB)
	if err := exec.Command(sqliteBin, dbPath, schema).Run(); err != nil {
		t.Fatalf("failed to seed mock sqlite DB: %v", err)
	}

	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeAgy := filepath.Join(fakeBinDir, "agy")
	_ = os.WriteFile(fakeAgy, []byte("#!/bin/sh\nexit 0\n"), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	// Caller is currently inside repoA
	t.Chdir(repoA)

	var buf bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"resume", "agy", "work", "885e6ada", "--catalyst", "--force"})

	_ = cmd.Execute()

	// Verify Catalyst handoff brief was created in repoB (session repo), NOT repoA
	handoffPathB := filepath.Join(repoB, ".catalyst", "handoffs", "session-branch.json")
	if fi, err := os.Stat(handoffPathB); err != nil || fi.Size() == 0 {
		t.Errorf("expected handoff brief at session working dir %s, err: %v", handoffPathB, err)
	}

	handoffPathA := filepath.Join(repoA, ".catalyst", "handoffs", "caller-branch.json")
	if _, err := os.Stat(handoffPathA); err == nil {
		t.Errorf("handoff brief should NOT have been created in caller repo %s", handoffPathA)
	}
}

func TestResume_SyncsLatestSession(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not found in PATH")
	}

	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("AIM_REAL_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(codex.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	pDirA, _ := pm.EnsureProfile("profile-a")
	_, _ = pm.EnsureProfile("profile-b")

	sessionID := "12345678-abcd-ef01-2345-6789abcdef01"

	// Profile A has a stale copy of the session (updated_at = 1700000000)
	codexDirA := filepath.Join(tempDir, "profiles", "profile-a", ".codex")
	_ = os.MkdirAll(codexDirA, 0755)
	dbA := filepath.Join(codexDirA, "state_5.sqlite")
	schemaA := fmt.Sprintf(`
CREATE TABLE threads (
	id TEXT PRIMARY KEY,
	rollout_path TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	title TEXT NOT NULL,
	preview TEXT NOT NULL DEFAULT ''
);
INSERT INTO threads (id, rollout_path, created_at, updated_at, title, preview)
VALUES ('%s', '/tmp/fake-a.jsonl', 1700000000, 1700000000, 'Stale Title Profile A', 'Preview A');
`, sessionID)
	if err := exec.Command(sqliteBin, dbA, schemaA).Run(); err != nil {
		t.Fatalf("failed to seed profile A codex DB: %v", err)
	}

	// Profile B has a newer copy of the session (updated_at = 1800000000)
	codexDirB := filepath.Join(tempDir, "profiles", "profile-b", ".codex")
	_ = os.MkdirAll(codexDirB, 0755)
	dbB := filepath.Join(codexDirB, "state_5.sqlite")
	schemaB := fmt.Sprintf(`
CREATE TABLE threads (
	id TEXT PRIMARY KEY,
	rollout_path TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	title TEXT NOT NULL,
	preview TEXT NOT NULL DEFAULT ''
);
INSERT INTO threads (id, rollout_path, created_at, updated_at, title, preview)
VALUES ('%s', '/tmp/fake-b.jsonl', 1700000000, 1800000000, 'Updated Title Profile B', 'Preview B');
`, sessionID)
	if err := exec.Command(sqliteBin, dbB, schemaB).Run(); err != nil {
		t.Fatalf("failed to seed profile B codex DB: %v", err)
	}

	// Fake codex binary so runner exits cleanly
	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeCodex := filepath.Join(fakeBinDir, "codex")
	_ = os.WriteFile(fakeCodex, []byte("#!/bin/sh\nexit 0\n"), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	var buf bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)

	mgr := NewDefaultSessionManager()

	// Initial stale session pointing to profile-a
	sessStale := &session.Session{
		ID:           sessionID,
		ShortID:      session.ComputeShortID(sessionID),
		Title:        "Stale Title Profile A",
		Agent:        "codex",
		Profile:      "profile-a",
		IsHost:       false,
		LastActiveAt: time.Unix(1700000000, 0),
		Status:       session.StatusIdle,
	}

	// Execute exact resume into profile-a with the stale session
	err = executeExactResume(cmd, reg, pm, mgr, "codex", "profile-a", pDirA, sessStale, false, nil)
	if err != nil {
		t.Fatalf("executeExactResume failed: %v", err)
	}

	// Verify profile-a's state_5.sqlite now has the updated title from profile B
	checkCmd := exec.Command(sqliteBin, dbA, fmt.Sprintf("SELECT title FROM threads WHERE id='%s';", sessionID))
	checkOut, err := checkCmd.Output()
	if err != nil {
		t.Fatalf("failed to query profile A DB: %v", err)
	}
	if !strings.Contains(string(checkOut), "Updated Title Profile B") {
		t.Errorf("expected hydrated thread with title 'Updated Title Profile B' in profile A, got: %q", string(checkOut))
	}
}

type testSessionProvider struct {
	agent    string
	sessions []session.Session
}

func (m *testSessionProvider) Agent() string { return m.agent }
func (m *testSessionProvider) ListSessions(ctx context.Context, profileDir string, isHost bool) ([]session.Session, error) {
	return m.sessions, nil
}
func (m *testSessionProvider) GetSession(ctx context.Context, idOrPrefix string, profileDir string, isHost bool) (*session.Session, error) {
	profName := filepath.Base(profileDir)
	for _, s := range m.sessions {
		if s.Profile == profName && strings.HasPrefix(s.ID, idOrPrefix) {
			res := s
			return &res, nil
		}
	}
	return nil, nil
}
func (m *testSessionProvider) Hydrate(ctx context.Context, srcSession *session.Session, destProfileDir string, fork bool) (string, error) {
	return srcSession.ID, nil
}
func (m *testSessionProvider) ResolveCwd(ctx context.Context, s *session.Session) (string, error) {
	if s != nil {
		return s.Cwd, nil
	}
	return "", nil
}
func (m *testSessionProvider) ResolveSummary(ctx context.Context, s *session.Session) (session.SessionSummary, error) {
	if s != nil {
		return session.SessionSummary{Goal: s.Summary, Raw: s.Summary}, nil
	}
	return session.SessionSummary{}, nil
}

func TestResume_AmbiguousPrefixAcrossProfiles(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("AIM_REAL_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	pm := profile.NewProfileManager(tempDir)
	_, _ = pm.EnsureProfile("prof-a")
	_, _ = pm.EnsureProfile("prof-b")

	mgr := session.NewManager()
	s1 := session.NewSession("ambig-1111-aaaa", "Session A", "mock", "prof-a", false, time.Now())
	s2 := session.NewSession("ambig-2222-bbbb", "Session B", "mock", "prof-b", false, time.Now())

	mockP := &testSessionProvider{
		agent:    "mock",
		sessions: []session.Session{s1, s2},
	}
	mgr.RegisterProvider(mockP)

	ctx := context.Background()
	_, err := findLatestSessionAcrossProfiles(ctx, mgr, "mock", "ambig")
	if err == nil {
		t.Fatalf("expected error for ambiguous prefix, got nil")
	}
	if !strings.Contains(err.Error(), "ambiguous prefix") {
		t.Errorf("expected ambiguous prefix error, got: %v", err)
	}
}

func TestResume_NilManager(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("AIM_REAL_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeCodex := filepath.Join(fakeBinDir, "codex")
	_ = os.WriteFile(fakeCodex, []byte("#!/bin/sh\nexit 0\n"), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	reg := agents.NewRegistry()
	reg.Register(codex.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	pDir, _ := pm.EnsureProfile("default")

	var buf bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)

	sess := &session.Session{
		ID:           "test-id-12345",
		ShortID:      "test-id",
		Title:        "Test",
		Agent:        "codex",
		Profile:      "default",
		IsHost:       false,
		LastActiveAt: time.Now(),
		Status:       session.StatusIdle,
	}

	// executeExactResume should not panic with nil mgr
	err := executeExactResume(cmd, reg, pm, nil, "codex", "default", pDir, sess, false, nil)
	if err != nil {
		t.Fatalf("executeExactResume with nil mgr returned unexpected error: %v", err)
	}
}

func TestResume_AIMSessionIDPropagation(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("AIM_REAL_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	dumpFile := filepath.Join(tempDir, "env_dump.txt")
	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeCodex := filepath.Join(fakeBinDir, "codex")
	fakeScript := fmt.Sprintf("#!/bin/sh\necho \"SESSION=$AIM_SESSION_ID\" > %q\nexit 0\n", dumpFile)
	_ = os.WriteFile(fakeCodex, []byte(fakeScript), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	reg := agents.NewRegistry()
	reg.Register(codex.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	pDir, _ := pm.EnsureProfile("default")

	var buf bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)

	sess := &session.Session{
		ID:           "test-uuid-99999999",
		ShortID:      "test-short-99",
		Title:        "Test Title",
		Agent:        "codex",
		Profile:      "default",
		IsHost:       false,
		LastActiveAt: time.Now(),
		Status:       session.StatusIdle,
	}

	err := executeExactResume(cmd, reg, pm, nil, "codex", "default", pDir, sess, false, nil)
	if err != nil {
		t.Fatalf("executeExactResume failed: %v", err)
	}

	content, err := os.ReadFile(dumpFile)
	if err != nil {
		t.Fatalf("failed to read env dump: %v", err)
	}
	if strings.TrimSpace(string(content)) != "SESSION=test-short-99" {
		t.Errorf("expected SESSION=test-short-99, got %q", string(content))
	}
	if !strings.Contains(buf.String(), "Resuming codex session test-short-99 under profile \"default\"") {
		t.Errorf("expected regular resuming output, got: %s", buf.String())
	}

	// Case 2: forked resume with custom session ID
	_ = os.Remove(dumpFile)
	buf.Reset()
	forkMgr := session.NewManager()
	forkProv := &mockForkProvider{agent: "codex"}
	forkMgr.RegisterProvider(forkProv)

	err = executeExactResume(cmd, reg, pm, forkMgr, "codex", "default", pDir, sess, true, nil)
	if err != nil {
		t.Fatalf("executeExactResume with fork failed: %v", err)
	}

	content, err = os.ReadFile(dumpFile)
	if err != nil {
		t.Fatalf("failed to read env dump for fork: %v", err)
	}
	expectedForkShort := session.ComputeShortID("forked-uuid-11112222")
	if strings.TrimSpace(string(content)) != "SESSION="+expectedForkShort {
		t.Errorf("expected SESSION=%s, got %q", expectedForkShort, string(content))
	}
	if !strings.Contains(buf.String(), expectedForkShort+" (forked from test-short-99)") {
		t.Errorf("expected forked output with fork info, got: %s", buf.String())
	}
}

type mockForkProvider struct {
	agent string
}

func (m *mockForkProvider) Agent() string { return m.agent }
func (m *mockForkProvider) ListSessions(ctx context.Context, profileDir string, isHost bool) ([]session.Session, error) {
	return nil, nil
}
func (m *mockForkProvider) GetSession(ctx context.Context, idOrPrefix string, profileDir string, isHost bool) (*session.Session, error) {
	return nil, nil
}
func (m *mockForkProvider) Hydrate(ctx context.Context, srcSession *session.Session, destProfileDir string, fork bool) (string, error) {
	if fork {
		return "forked-uuid-11112222", nil
	}
	return srcSession.ID, nil
}
func (m *mockForkProvider) ResolveCwd(ctx context.Context, s *session.Session) (string, error) {
	if s != nil {
		return s.Cwd, nil
	}
	return "", nil
}
func (m *mockForkProvider) ResolveSummary(ctx context.Context, s *session.Session) (session.SessionSummary, error) {
	if s != nil {
		return session.SessionSummary{Goal: s.Summary, Raw: s.Summary}, nil
	}
	return session.SessionSummary{}, nil
}

func TestResumeCmd_ClaudeResumeArgs(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("AIM_REAL_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	dumpFile := filepath.Join(tempDir, "args_dump.txt")
	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeClaude := filepath.Join(fakeBinDir, "claude")
	fakeScript := fmt.Sprintf("#!/bin/sh\necho \"$@\" > %q\nexit 0\n", dumpFile)
	_ = os.WriteFile(fakeClaude, []byte(fakeScript), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	reg := agents.NewRegistry()
	reg.Register(claude.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	pDir, _ := pm.EnsureProfile("default")

	var buf bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)

	sessionID := "c24699d0-820f-435f-b4e4-eaf8440311b4"
	sess := &session.Session{
		ID:           sessionID,
		ShortID:      sessionID[:8],
		Title:        "Claude Test Session",
		Agent:        "claude",
		Profile:      "default",
		IsHost:       false,
		LastActiveAt: time.Now(),
		Status:       session.StatusIdle,
	}

	err := executeExactResume(cmd, reg, pm, nil, "claude", "default", pDir, sess, false, []string{"--extra-flag"})
	if err != nil {
		t.Fatalf("executeExactResume failed: %v", err)
	}

	content, err := os.ReadFile(dumpFile)
	if err != nil {
		t.Fatalf("failed to read args dump: %v", err)
	}
	expected := fmt.Sprintf("--resume %s --extra-flag\n", sessionID)
	if string(content) != expected {
		t.Errorf("expected args %q, got %q", expected, string(content))
	}
	if !strings.Contains(buf.String(), fmt.Sprintf("Resuming claude session %s under profile \"default\"", sessionID[:8])) {
		t.Errorf("expected resuming output, got: %s", buf.String())
	}
}

func TestResumeCmd_DirectSessionIDWithoutProfile(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("AIM_REAL_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	dumpFile := filepath.Join(tempDir, "claude_args.txt")
	fakeScript := fmt.Sprintf("#!/bin/sh\necho \"$@\" > %s\nexit 0\n", dumpFile)
	fakeClaude := filepath.Join(fakeBinDir, "claude")
	_ = os.WriteFile(fakeClaude, []byte(fakeScript), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	reg := agents.NewRegistry()
	reg.Register(claude.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	pDir, _ := pm.EnsureProfile("work")

	sessionID := "c24699d0-820f-435f-b4e4-eaf8440311b4"
	// Create mock Claude session on disk in work profile
	claudeDir := filepath.Join(pDir, ".claude")
	_ = os.MkdirAll(claudeDir, 0755)
	projDir := filepath.Join(claudeDir, "projects", "testproj")
	_ = os.MkdirAll(projDir, 0755)
	sessFile := filepath.Join(projDir, sessionID+".jsonl")
	sessContent := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":\"%s\",\"message\":{\"content\":\"test prompt\"}}\n", sessionID)
	_ = os.WriteFile(sessFile, []byte(sessContent), 0644)

	var buf bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	// User runs: aim resume claude c24699d0 (omitting profile name)
	cmd.SetArgs([]string{"resume", "claude", "c24699d0"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("cmd.Execute failed: %v", err)
	}

	content, err := os.ReadFile(dumpFile)
	if err != nil {
		t.Fatalf("failed to read args dump: %v", err)
	}
	if !strings.Contains(string(content), "--resume "+sessionID) {
		t.Errorf("expected --resume %s in args dump, got %q", sessionID, string(content))
	}
}

func canonicalDir(t *testing.T, path string) string {
	t.Helper()
	eval, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path
	}
	return eval
}

func TestResumeCmd_DirectoryAware_And_SessionResumer(t *testing.T) {
	t.Run("SessionResumer_Implementations", func(t *testing.T) {
		// Claude
		if resumer, ok := any(claude.NewAdapter()).(agents.SessionResumer); !ok {
			t.Errorf("claude.Adapter does not implement agents.SessionResumer")
		} else {
			args := resumer.ResumeArgs("sess-claude-123", []string{"--flag", "val"})
			expected := []string{"--resume", "sess-claude-123", "--flag", "val"}
			if strings.Join(args, " ") != strings.Join(expected, " ") {
				t.Errorf("claude ResumeArgs mismatch: expected %v, got %v", expected, args)
			}
		}

		// Codex
		if resumer, ok := any(codex.NewAdapter()).(agents.SessionResumer); !ok {
			t.Errorf("codex.Adapter does not implement agents.SessionResumer")
		} else {
			args := resumer.ResumeArgs("sess-codex-123", []string{"--flag", "val"})
			expected := []string{"resume", "sess-codex-123", "--flag", "val"}
			if strings.Join(args, " ") != strings.Join(expected, " ") {
				t.Errorf("codex ResumeArgs mismatch: expected %v, got %v", expected, args)
			}
		}

		// Agy
		if resumer, ok := any(agy.NewAdapter()).(agents.SessionResumer); !ok {
			t.Errorf("agy.Adapter does not implement agents.SessionResumer")
		} else {
			args := resumer.ResumeArgs("sess-agy-123", []string{"--flag", "val"})
			expected := []string{"--conversation=sess-agy-123", "--flag", "val"}
			if strings.Join(args, " ") != strings.Join(expected, " ") {
				t.Errorf("agy ResumeArgs mismatch: expected %v, got %v", expected, args)
			}
		}
	})

	t.Run("DirectoryPropagation_ValidCwd", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv("AIM_HOME", tempDir)
		t.Setenv("AIM_REAL_HOME", tempDir)
		t.Setenv("HOME", tempDir)

		targetWorkDir := filepath.Join(tempDir, "custom-workspace")
		if err := os.MkdirAll(targetWorkDir, 0755); err != nil {
			t.Fatalf("failed to create target workspace: %v", err)
		}

		dumpFile := filepath.Join(tempDir, "cwd_dump.txt")
		fakeBinDir := filepath.Join(tempDir, "bin")
		_ = os.MkdirAll(fakeBinDir, 0755)
		fakeClaude := filepath.Join(fakeBinDir, "claude")
		fakeScript := fmt.Sprintf("#!/bin/sh\npwd > %q\nexit 0\n", dumpFile)
		_ = os.WriteFile(fakeClaude, []byte(fakeScript), 0755)
		t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

		reg := agents.NewRegistry()
		reg.Register(claude.NewAdapter())
		pm := profile.NewProfileManager(tempDir)
		pDir, _ := pm.EnsureProfile("default")

		var buf bytes.Buffer
		cmd := newRootCmd(reg, pm)
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)

		sess := &session.Session{
			ID:           "test-cwd-session-1",
			ShortID:      "test-cwd-1",
			Title:        "CWD Test Session",
			Agent:        "claude",
			Profile:      "default",
			Cwd:          targetWorkDir,
			LastActiveAt: time.Now(),
			Status:       session.StatusIdle,
		}

		err := executeExactResume(cmd, reg, pm, nil, "claude", "default", pDir, sess, false, nil)
		if err != nil {
			t.Fatalf("executeExactResume failed: %v", err)
		}

		content, err := os.ReadFile(dumpFile)
		if err != nil {
			t.Fatalf("failed to read cwd dump: %v", err)
		}
		gotCwd := strings.TrimSpace(string(content))
		if canonicalDir(t, gotCwd) != canonicalDir(t, targetWorkDir) {
			t.Errorf("expected working dir %q, got %q", canonicalDir(t, targetWorkDir), canonicalDir(t, gotCwd))
		}
	})

	t.Run("DirectoryPropagation_FallbackEmptyCwd", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv("AIM_HOME", tempDir)
		t.Setenv("AIM_REAL_HOME", tempDir)
		t.Setenv("HOME", tempDir)

		dumpFile := filepath.Join(tempDir, "cwd_dump_empty.txt")
		fakeBinDir := filepath.Join(tempDir, "bin")
		_ = os.MkdirAll(fakeBinDir, 0755)
		fakeCodex := filepath.Join(fakeBinDir, "codex")
		fakeScript := fmt.Sprintf("#!/bin/sh\npwd > %q\nexit 0\n", dumpFile)
		_ = os.WriteFile(fakeCodex, []byte(fakeScript), 0755)
		t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

		reg := agents.NewRegistry()
		reg.Register(codex.NewAdapter())
		pm := profile.NewProfileManager(tempDir)
		pDir, _ := pm.EnsureProfile("default")

		var buf bytes.Buffer
		cmd := newRootCmd(reg, pm)
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)

		sess := &session.Session{
			ID:           "test-empty-cwd-session",
			ShortID:      "test-empty-1",
			Title:        "Empty CWD Test Session",
			Agent:        "codex",
			Profile:      "default",
			Cwd:          "",
			LastActiveAt: time.Now(),
			Status:       session.StatusIdle,
		}

		expectedWd, err := os.Getwd()
		if err != nil {
			t.Fatalf("failed to get current working directory: %v", err)
		}

		err = executeExactResume(cmd, reg, pm, nil, "codex", "default", pDir, sess, false, nil)
		if err != nil {
			t.Fatalf("executeExactResume failed: %v", err)
		}

		content, err := os.ReadFile(dumpFile)
		if err != nil {
			t.Fatalf("failed to read cwd dump: %v", err)
		}
		gotCwd := strings.TrimSpace(string(content))
		if canonicalDir(t, gotCwd) != canonicalDir(t, expectedWd) {
			t.Errorf("expected fallback working dir %q, got %q", canonicalDir(t, expectedWd), canonicalDir(t, gotCwd))
		}
	})

	t.Run("DirectoryPropagation_FallbackNonExistentCwd", func(t *testing.T) {
		tempDir := t.TempDir()
		t.Setenv("AIM_HOME", tempDir)
		t.Setenv("AIM_REAL_HOME", tempDir)
		t.Setenv("HOME", tempDir)

		dumpFile := filepath.Join(tempDir, "cwd_dump_nonexistent.txt")
		fakeBinDir := filepath.Join(tempDir, "bin")
		_ = os.MkdirAll(fakeBinDir, 0755)
		fakeAgy := filepath.Join(fakeBinDir, "agy")
		fakeScript := fmt.Sprintf("#!/bin/sh\npwd > %q\nexit 0\n", dumpFile)
		_ = os.WriteFile(fakeAgy, []byte(fakeScript), 0755)
		t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

		reg := agents.NewRegistry()
		reg.Register(agy.NewAdapter())
		pm := profile.NewProfileManager(tempDir)
		pDir, _ := pm.EnsureProfile("default")

		var buf bytes.Buffer
		cmd := newRootCmd(reg, pm)
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)

		sess := &session.Session{
			ID:           "test-nonexistent-cwd-session",
			ShortID:      "test-nonexistent-1",
			Title:        "Nonexistent CWD Test Session",
			Agent:        "agy",
			Profile:      "default",
			Cwd:          filepath.Join(tempDir, "deleted", "workspace", "dir"),
			LastActiveAt: time.Now(),
			Status:       session.StatusIdle,
		}

		expectedWd, err := os.Getwd()
		if err != nil {
			t.Fatalf("failed to get current working directory: %v", err)
		}

		err = executeExactResume(cmd, reg, pm, nil, "agy", "default", pDir, sess, false, nil)
		if err != nil {
			t.Fatalf("executeExactResume failed: %v", err)
		}

		content, err := os.ReadFile(dumpFile)
		if err != nil {
			t.Fatalf("failed to read cwd dump: %v", err)
		}
		gotCwd := strings.TrimSpace(string(content))
		if canonicalDir(t, gotCwd) != canonicalDir(t, expectedWd) {
			t.Errorf("expected fallback working dir %q, got %q", canonicalDir(t, expectedWd), canonicalDir(t, gotCwd))
		}
	})

	t.Run("CatalystResume_DirectoryPropagation", func(t *testing.T) {
		gitBin, err := exec.LookPath("git")
		if err != nil {
			t.Skip("git not found in PATH")
		}
		tempDir := t.TempDir()
		t.Setenv("AIM_HOME", tempDir)
		t.Setenv("AIM_REAL_HOME", tempDir)
		t.Setenv("HOME", tempDir)

		_ = exec.Command(gitBin, "-C", tempDir, "init").Run()
		_ = exec.Command(gitBin, "-C", tempDir, "checkout", "-b", "feat/catalyst-cwd").Run()

		targetWorkDir := filepath.Join(tempDir, "catalyst-workspace")
		if err := os.MkdirAll(targetWorkDir, 0755); err != nil {
			t.Fatalf("failed to create target workspace: %v", err)
		}

		dumpFile := filepath.Join(tempDir, "catalyst_cwd_dump.txt")
		fakeBinDir := filepath.Join(tempDir, "bin")
		_ = os.MkdirAll(fakeBinDir, 0755)
		fakeClaude := filepath.Join(fakeBinDir, "claude")
		fakeScript := fmt.Sprintf("#!/bin/sh\npwd > %q\nexit 0\n", dumpFile)
		_ = os.WriteFile(fakeClaude, []byte(fakeScript), 0755)
		t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

		reg := agents.NewRegistry()
		reg.Register(claude.NewAdapter())
		pm := profile.NewProfileManager(tempDir)
		_, _ = pm.EnsureProfile("default")

		t.Chdir(tempDir)

		var buf bytes.Buffer
		cmd := newRootCmd(reg, pm)
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)

		sess := &session.Session{
			ID:           "test-catalyst-cwd-session",
			ShortID:      "test-cat-1",
			Title:        "Catalyst CWD Test Session",
			Agent:        "claude",
			Profile:      "default",
			Cwd:          targetWorkDir,
			LastActiveAt: time.Now(),
			Status:       session.StatusIdle,
		}

		err = executeCatalystResume(cmd, reg, pm, "claude", "default", sess, nil)
		if err != nil {
			t.Fatalf("executeCatalystResume failed: %v", err)
		}

		content, err := os.ReadFile(dumpFile)
		if err != nil {
			t.Fatalf("failed to read cwd dump: %v", err)
		}
		gotCwd := strings.TrimSpace(string(content))
		if canonicalDir(t, gotCwd) != canonicalDir(t, targetWorkDir) {
			t.Errorf("expected working dir %q, got %q", canonicalDir(t, targetWorkDir), canonicalDir(t, gotCwd))
		}
	})
}

func TestResumeCmd_MissingLeasedProfileErrorsClearly(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("AIM_REAL_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(claude.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	srcDir, _ := pm.EnsureProfile("work")
	sessID := "a1111111-2222-3333-4444-555555555555"
	projDir := filepath.Join(srcDir, ".claude", "projects", "testproj")
	_ = os.MkdirAll(projDir, 0o700)
	_ = os.WriteFile(filepath.Join(projDir, sessID+".jsonl"), []byte(`{"type":"user","message":{"role":"user","content":"hi"},"sessionId":"`+sessID+`"}`+"\n"), 0o600)

	cmd := newResumeCmd(reg, pm)
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"claude", "peer-a:missing", sessID})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("expected error for missing leased profile, got nil")
	}
	if !strings.Contains(err.Error(), "not installed locally") || !strings.Contains(err.Error(), "aim share request peer-a missing") {
		t.Fatalf("unexpected error message: %v", err)
	}
	if pm.ProfileExists("peer-a:missing") {
		t.Fatalf("expected missing leased profile NOT to be created on disk")
	}
}
