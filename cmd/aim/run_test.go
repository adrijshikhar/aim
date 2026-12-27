package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/agents"
	"github.com/aim-cli/aim/internal/agents/codex"
	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/profile"
	"github.com/aim-cli/aim/internal/runner"
	"github.com/aim-cli/aim/internal/session"
	"github.com/aim-cli/aim/internal/share"
)

func TestRunCmd_ProfileExists_NoPrompt(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(&mockAdapter{
		name:       "mock",
		binaryPath: "/bin/sh",
		args:       []string{"-c", "exit 0"},
	})
	pm := profile.NewProfileManager(tempDir)
	_, _ = pm.EnsureProfile("work")

	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "mock", "work"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if strings.Contains(stdout.String(), "does not exist") {
		t.Errorf("expected no missing profile prompt, got: %s", stdout.String())
	}
}

func TestRunCmd_ProfileDoesNotExist_Interactive_ConfirmYes(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(&mockAdapter{
		name:       "mock",
		binaryPath: "/bin/sh",
		args:       []string{"-c", "exit 0"},
	})
	pm := profile.NewProfileManager(tempDir)

	var stdout, stderr bytes.Buffer
	stdin := bytes.NewBufferString("y\n")

	cmd := newRootCmd(reg, pm)
	cmd.SetContext(WithInteractiveCheck(context.Background(), func(r io.Reader) bool { return true }))
	cmd.SetIn(stdin)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "mock", "newprof"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, `Profile "newprof" does not exist. Do you want to create it and start mock? [y/N]:`) {
		t.Errorf("expected creation prompt, got: %s", out)
	}

	// Verify profile directory was created
	pDir := filepath.Join(tempDir, "profiles", "newprof")
	if fi, err := os.Stat(pDir); err != nil || !fi.IsDir() {
		t.Errorf("expected profile directory %s to be created on confirm", pDir)
	}
}

func TestRunCmd_ProfileDoesNotExist_Interactive_ConfirmNo(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(&mockAdapter{
		name:       "mock",
		binaryPath: "/bin/sh",
		args:       []string{"-c", "exit 0"},
	})
	pm := profile.NewProfileManager(tempDir)

	var stdout, stderr bytes.Buffer
	stdin := bytes.NewBufferString("n\n")

	cmd := newRootCmd(reg, pm)
	cmd.SetContext(WithInteractiveCheck(context.Background(), func(r io.Reader) bool { return true }))
	cmd.SetIn(stdin)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "mock", "canceledprof"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error on abort: %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, `Profile "canceledprof" does not exist`) {
		t.Errorf("expected creation prompt, got: %s", out)
	}
	if !strings.Contains(out, "Profile creation aborted.") {
		t.Errorf("expected abort message, got: %s", out)
	}

	// Verify profile directory was NOT created
	pDir := filepath.Join(tempDir, "profiles", "canceledprof")
	if _, err := os.Stat(pDir); !os.IsNotExist(err) {
		t.Errorf("expected profile directory %s to NOT exist after cancellation", pDir)
	}
}

func TestRunCmd_ProfileDoesNotExist_Interactive_TypoDashes(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(&mockAdapter{
		name:       "codex",
		binaryPath: "/bin/sh",
		args:       []string{"-c", "exit 0"},
	})
	pm := profile.NewProfileManager(tempDir)

	var stdout, stderr bytes.Buffer
	stdin := bytes.NewBufferString("\n") // user hits Enter to cancel

	cmd := newRootCmd(reg, pm)
	cmd.SetContext(WithInteractiveCheck(context.Background(), func(r io.Reader) bool { return true }))
	cmd.SetIn(stdin)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "codex", "office--yolo"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error on abort: %v", err)
	}

	out := stdout.String()
	if !strings.Contains(out, `Warning: profile name "office--yolo" contains "--". Did you mean "office" with flag "--yolo"?`) {
		t.Errorf("expected dash typo warning, got: %s", out)
	}
	if !strings.Contains(out, `Profile "office--yolo" does not exist. Do you want to create it and start codex? [y/N]:`) {
		t.Errorf("expected prompt, got: %s", out)
	}
	if !strings.Contains(out, "Profile creation aborted.") {
		t.Errorf("expected abort message, got: %s", out)
	}

	// Verify office--yolo was NOT created
	pDir := filepath.Join(tempDir, "profiles", "office--yolo")
	if _, err := os.Stat(pDir); !os.IsNotExist(err) {
		t.Errorf("expected office--yolo to NOT be created at %s", pDir)
	}
}

func TestRunCmd_ProfileDoesNotExist_NonInteractive(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(&mockAdapter{
		name:       "mock",
		binaryPath: "/bin/sh",
		args:       []string{"-c", "exit 0"},
	})
	pm := profile.NewProfileManager(tempDir)

	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetContext(WithInteractiveCheck(context.Background(), func(r io.Reader) bool { return false }))
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "mock", "nonexistent"})

	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), `profile "nonexistent" does not exist`) {
		t.Errorf("expected error for non-existent profile in non-interactive mode, got: %v", err)
	}

	// Verify profile directory was NOT created
	pDir := filepath.Join(tempDir, "profiles", "nonexistent")
	if _, err := os.Stat(pDir); !os.IsNotExist(err) {
		t.Errorf("expected profile directory %s to NOT exist", pDir)
	}
}

func TestRunCmd_ProfileDoesNotExist_FlagYes(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(&mockAdapter{
		name:       "mock",
		binaryPath: "/bin/sh",
		args:       []string{"-c", "exit 0"},
	})
	pm := profile.NewProfileManager(tempDir)

	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetContext(WithInteractiveCheck(context.Background(), func(r io.Reader) bool { return false }))
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "mock", "newprof", "-y"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error with -y flag: %v", err)
	}

	pDir := filepath.Join(tempDir, "profiles", "newprof")
	if _, err := os.Stat(pDir); os.IsNotExist(err) {
		t.Errorf("expected profile directory %s to be created with -y", pDir)
	}
}

func TestRunCmd_ProfileDoesNotExist_EnvAutoCreate(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)
	t.Setenv("AIM_AUTO_CREATE", "1")

	reg := agents.NewRegistry()
	reg.Register(&mockAdapter{
		name:       "mock",
		binaryPath: "/bin/sh",
		args:       []string{"-c", "exit 0"},
	})
	pm := profile.NewProfileManager(tempDir)

	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetContext(WithInteractiveCheck(context.Background(), func(r io.Reader) bool { return false }))
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "mock", "envprof"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("unexpected error with AIM_AUTO_CREATE=1: %v", err)
	}

	pDir := filepath.Join(tempDir, "profiles", "envprof")
	if _, err := os.Stat(pDir); os.IsNotExist(err) {
		t.Errorf("expected profile directory %s to be created with AIM_AUTO_CREATE=1", pDir)
	}
}

func TestRunCmd_AutoHydrateOnResume(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not found in PATH")
	}

	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(codex.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	_, _ = pm.EnsureProfile("source_prof")
	_, _ = pm.EnsureProfile("target_prof")

	sessionID := "87654321-dcba-fe01-4321-abcdef012345"

	// Create session only in source_prof
	sourceCodexDir := filepath.Join(tempDir, "profiles", "source_prof", ".codex")
	_ = os.MkdirAll(sourceCodexDir, 0755)
	dbSource := filepath.Join(sourceCodexDir, "state_5.sqlite")
	schema := fmt.Sprintf(`
CREATE TABLE threads (
	id TEXT PRIMARY KEY,
	rollout_path TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	title TEXT NOT NULL,
	preview TEXT NOT NULL DEFAULT ''
);
INSERT INTO threads (id, rollout_path, created_at, updated_at, title, preview)
VALUES ('%s', '/tmp/fake-source.jsonl', 1700000000, 1700000000, 'Source Thread Title', 'Preview');
`, sessionID)
	if err := exec.Command(sqliteBin, dbSource, schema).Run(); err != nil {
		t.Fatalf("failed to seed source_prof codex DB: %v", err)
	}

	// Fake codex binary
	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeCodex := filepath.Join(fakeBinDir, "codex")
	_ = os.WriteFile(fakeCodex, []byte("#!/bin/sh\nexit 0\n"), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "codex", "target_prof", "resume", "87654321"})

	err = cmd.Execute()
	if err != nil {
		t.Fatalf("aim run failed: %v", err)
	}

	// Verify target_prof now has the thread hydrated from source_prof
	targetDB := filepath.Join(tempDir, "profiles", "target_prof", ".codex", "state_5.sqlite")
	checkCmd := exec.Command(sqliteBin, targetDB, fmt.Sprintf("SELECT title FROM threads WHERE id='%s';", sessionID))
	checkOut, err := checkCmd.Output()
	if err != nil {
		t.Fatalf("failed to query target DB: %v", err)
	}
	if !strings.Contains(string(checkOut), "Source Thread Title") {
		t.Errorf("expected hydrated thread with title 'Source Thread Title' in target_prof, got: %q", string(checkOut))
	}
}

func TestRunCmd_AutoHydrateOnResume_SyncsNewer(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not found in PATH")
	}

	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(codex.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	_, _ = pm.EnsureProfile("source_prof")
	_, _ = pm.EnsureProfile("target_prof")

	sessionID := "99998888-abcd-ef01-4321-abcdef012345"

	// Create older session in target_prof
	targetCodexDir := filepath.Join(tempDir, "profiles", "target_prof", ".codex")
	_ = os.MkdirAll(targetCodexDir, 0755)
	dbTarget := filepath.Join(targetCodexDir, "state_5.sqlite")
	schemaTarget := fmt.Sprintf(`
CREATE TABLE threads (
	id TEXT PRIMARY KEY,
	rollout_path TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	title TEXT NOT NULL,
	preview TEXT NOT NULL DEFAULT ''
);
INSERT INTO threads (id, rollout_path, created_at, updated_at, title, preview)
VALUES ('%s', '/tmp/fake-target.jsonl', 1600000000, 1600000000, 'Older Target Thread Title', 'Preview');
`, sessionID)
	if err := exec.Command(sqliteBin, dbTarget, schemaTarget).Run(); err != nil {
		t.Fatalf("failed to seed target_prof codex DB: %v", err)
	}

	// Create newer session in source_prof
	sourceCodexDir := filepath.Join(tempDir, "profiles", "source_prof", ".codex")
	_ = os.MkdirAll(sourceCodexDir, 0755)
	dbSource := filepath.Join(sourceCodexDir, "state_5.sqlite")
	schemaSource := fmt.Sprintf(`
CREATE TABLE threads (
	id TEXT PRIMARY KEY,
	rollout_path TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	title TEXT NOT NULL,
	preview TEXT NOT NULL DEFAULT ''
);
INSERT INTO threads (id, rollout_path, created_at, updated_at, title, preview)
VALUES ('%s', '/tmp/fake-source.jsonl', 1600000000, 1700000000, 'Newer Source Thread Title', 'Preview');
`, sessionID)
	if err := exec.Command(sqliteBin, dbSource, schemaSource).Run(); err != nil {
		t.Fatalf("failed to seed source_prof codex DB: %v", err)
	}

	// Fake codex binary
	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeCodex := filepath.Join(fakeBinDir, "codex")
	_ = os.WriteFile(fakeCodex, []byte("#!/bin/sh\nexit 0\n"), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "codex", "target_prof", "resume", "99998888"})

	err = cmd.Execute()
	if err != nil {
		t.Fatalf("aim run failed: %v", err)
	}

	// Verify target_prof now has the newer thread hydrated from source_prof
	checkCmd := exec.Command(sqliteBin, dbTarget, fmt.Sprintf("SELECT title FROM threads WHERE id='%s';", sessionID))
	checkOut, err := checkCmd.Output()
	if err != nil {
		t.Fatalf("failed to query target DB: %v", err)
	}
	if !strings.Contains(string(checkOut), "Newer Source Thread Title") {
		t.Errorf("expected updated thread with title 'Newer Source Thread Title' in target_prof, got: %q", string(checkOut))
	}
}

func TestRunCmd_NoSelfHydration(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not found in PATH")
	}

	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(codex.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	_, _ = pm.EnsureProfile("native_prof")

	sessionID := "77776666-abcd-ef01-4321-abcdef012345"

	// Session exists only in native_prof
	nativeCodexDir := filepath.Join(tempDir, "profiles", "native_prof", ".codex")
	_ = os.MkdirAll(nativeCodexDir, 0755)
	dbNative := filepath.Join(nativeCodexDir, "state_5.sqlite")
	schema := fmt.Sprintf(`
CREATE TABLE threads (
	id TEXT PRIMARY KEY,
	rollout_path TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	title TEXT NOT NULL,
	preview TEXT NOT NULL DEFAULT ''
);
INSERT INTO threads (id, rollout_path, created_at, updated_at, title, preview)
VALUES ('%s', '/tmp/fake-native.jsonl', 1700000000, 1700000000, 'Native Thread Title', 'Preview');
`, sessionID)
	if err := exec.Command(sqliteBin, dbNative, schema).Run(); err != nil {
		t.Fatalf("failed to seed native_prof codex DB: %v", err)
	}

	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeCodex := filepath.Join(fakeBinDir, "codex")
	_ = os.WriteFile(fakeCodex, []byte("#!/bin/sh\nexit 0\n"), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "codex", "native_prof", "resume", "77776666"})

	err = cmd.Execute()
	if err != nil {
		t.Fatalf("aim run failed: %v", err)
	}

	// Output must NOT contain "Syncing latest" because it already belongs to native_prof
	if strings.Contains(stdout.String(), "Syncing latest") {
		t.Errorf("expected no syncing output for native session, got: %s", stdout.String())
	}
}

func TestRunAndResume_AIMSessionIDPropagation(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(codex.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	_, _ = pm.EnsureProfile("work")

	dumpFile := filepath.Join(tempDir, "env_dump.txt")
	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeCodex := filepath.Join(fakeBinDir, "codex")
	fakeScript := fmt.Sprintf("#!/bin/sh\necho \"SESSION=$AIM_SESSION_ID\" > %q\nexit 0\n", dumpFile)
	_ = os.WriteFile(fakeCodex, []byte(fakeScript), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	// Case 1: aim run with resume argument
	_ = os.Remove(dumpFile)
	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "codex", "work", "resume", "test-session-123"})
	err := cmd.Execute()
	if err != nil {
		t.Fatalf("aim run failed: %v", err)
	}

	content, err := os.ReadFile(dumpFile)
	if err != nil {
		t.Fatalf("failed to read env dump: %v", err)
	}
	if strings.TrimSpace(string(content)) != "SESSION=test-session-123" {
		t.Errorf("expected SESSION=test-session-123, got %q", string(content))
	}

	// Case 2: aim run without session ID -> AIM_SESSION_ID should be empty
	_ = os.Remove(dumpFile)
	stdout.Reset()
	stderr.Reset()
	cmd = newRootCmd(reg, pm)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "codex", "work"})
	err = cmd.Execute()
	if err != nil {
		t.Fatalf("aim run without session failed: %v", err)
	}

	content, err = os.ReadFile(dumpFile)
	if err != nil {
		t.Fatalf("failed to read env dump: %v", err)
	}
	if strings.TrimSpace(string(content)) != "SESSION=" {
		t.Errorf("expected empty SESSION, got %q", string(content))
	}
}

type testRunProvider struct {
	agent   string
	session session.Session
}

func (p *testRunProvider) Agent() string { return p.agent }
func (p *testRunProvider) ListSessions(ctx context.Context, profileDir string, isHost bool) ([]session.Session, error) {
	return []session.Session{p.session}, nil
}
func (p *testRunProvider) GetSession(ctx context.Context, idOrPrefix string, profileDir string, isHost bool) (*session.Session, error) {
	if strings.HasPrefix(p.session.ID, idOrPrefix) || strings.HasPrefix(p.session.ShortID, idOrPrefix) {
		copy := p.session
		return &copy, nil
	}
	return nil, nil
}
func (p *testRunProvider) Hydrate(ctx context.Context, srcSession *session.Session, destProfileDir string, fork bool) (string, error) {
	return srcSession.ID, nil
}
func (p *testRunProvider) ResolveCwd(ctx context.Context, s *session.Session) (string, error) {
	if s != nil {
		return s.Cwd, nil
	}
	return "", nil
}
func (p *testRunProvider) ResolveSummary(ctx context.Context, s *session.Session) (session.SessionSummary, error) {
	if s != nil {
		return session.SessionSummary{Goal: s.Summary, Raw: s.Summary}, nil
	}
	return session.SessionSummary{}, nil
}

func TestRunCmd_ExpandsShortPrefixToFullUUID(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	reg.Register(codex.NewAdapter())
	pm := profile.NewProfileManager(tempDir)
	_, _ = pm.EnsureProfile("work")

	fullUUID := "01a0c8fe-ec30-7b22-bf66-1edcc7516885"
	shortID := "01a0c8fe"

	sess := session.Session{
		ID:           fullUUID,
		ShortID:      shortID,
		Agent:        "codex",
		Profile:      "work",
		LastActiveAt: time.Now(),
	}

	mockMgr := session.NewManager()
	mockMgr.RegisterProvider(&testRunProvider{
		agent:   "codex",
		session: sess,
	})
	dumpFile := filepath.Join(tempDir, "args_dump.txt")
	fakeBinDir := filepath.Join(tempDir, "bin")
	_ = os.MkdirAll(fakeBinDir, 0755)
	fakeCodex := filepath.Join(fakeBinDir, "codex")
	fakeScript := fmt.Sprintf("#!/bin/sh\necho \"$@\" > %q\nexit 0\n", dumpFile)
	_ = os.WriteFile(fakeCodex, []byte(fakeScript), 0755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))

	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetContext(WithSessionManager(context.Background(), mockMgr))
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "codex", "work", "resume", shortID})
	err := cmd.Execute()
	if err != nil {
		t.Fatalf("aim run failed: %v", err)
	}

	content, err := os.ReadFile(dumpFile)
	if err != nil {
		t.Fatalf("failed to read args dump: %v", err)
	}
	expected := "resume " + fullUUID + "\n"
	if string(content) != expected {
		t.Errorf("expected args %q, got %q", expected, string(content))
	}
}

func TestReplaceResumedSessionID(t *testing.T) {
	tests := []struct {
		name      string
		extraArgs []string
		oldID     string
		newID     string
		expected  []string
	}{
		{
			name:      "--resume space-separated",
			extraArgs: []string{"--resume", "old-123", "--extra"},
			oldID:     "old-123",
			newID:     "new-456",
			expected:  []string{"--resume", "new-456", "--extra"},
		},
		{
			name:      "--resume= equal-separated",
			extraArgs: []string{"--resume=old-123", "--extra"},
			oldID:     "old-123",
			newID:     "new-456",
			expected:  []string{"--resume=new-456", "--extra"},
		},
		{
			name:      "-r space-separated",
			extraArgs: []string{"-r", "old-123"},
			oldID:     "old-123",
			newID:     "new-456",
			expected:  []string{"-r", "new-456"},
		},
		{
			name:      "-r= equal-separated",
			extraArgs: []string{"-r=old-123"},
			oldID:     "old-123",
			newID:     "new-456",
			expected:  []string{"-r=new-456"},
		},
		{
			name:      "--session-id space-separated",
			extraArgs: []string{"--session-id", "old-123"},
			oldID:     "old-123",
			newID:     "new-456",
			expected:  []string{"--session-id", "new-456"},
		},
		{
			name:      "--session-id= equal-separated",
			extraArgs: []string{"--session-id=old-123"},
			oldID:     "old-123",
			newID:     "new-456",
			expected:  []string{"--session-id=new-456"},
		},
		{
			name:      "codex resume subcommand",
			extraArgs: []string{"resume", "old-123"},
			oldID:     "old-123",
			newID:     "new-456",
			expected:  []string{"resume", "new-456"},
		},
		{
			name:      "-c space-separated",
			extraArgs: []string{"-c", "old-123"},
			oldID:     "old-123",
			newID:     "new-456",
			expected:  []string{"-c", "new-456"},
		},
		{
			name:      "-c= equal-separated",
			extraArgs: []string{"-c=old-123"},
			oldID:     "old-123",
			newID:     "new-456",
			expected:  []string{"-c=new-456"},
		},
		{
			name:      "--conversation space-separated",
			extraArgs: []string{"--conversation", "old-123"},
			oldID:     "old-123",
			newID:     "new-456",
			expected:  []string{"--conversation", "new-456"},
		},
		{
			name:      "--conversation= equal-separated",
			extraArgs: []string{"--conversation=old-123"},
			oldID:     "old-123",
			newID:     "new-456",
			expected:  []string{"--conversation=new-456"},
		},
		{
			name:      "empty oldID",
			extraArgs: []string{"--resume", "old-123"},
			oldID:     "",
			newID:     "new-456",
			expected:  []string{"--resume", "old-123"},
		},
		{
			name:      "empty newID",
			extraArgs: []string{"--resume", "old-123"},
			oldID:     "old-123",
			newID:     "",
			expected:  []string{"--resume", "old-123"},
		},
		{
			name:      "identical oldID and newID",
			extraArgs: []string{"--resume", "same-123"},
			oldID:     "same-123",
			newID:     "same-123",
			expected:  []string{"--resume", "same-123"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runner.ReplaceSessionID(tt.extraArgs, tt.oldID, tt.newID)
			if len(got) != len(tt.expected) {
				t.Fatalf("expected len %d, got %d: %v", len(tt.expected), len(got), got)
			}
			for i := range got {
				if got[i] != tt.expected[i] {
					t.Errorf("got[%d] = %q, want %q", i, got[i], tt.expected[i])
				}
			}
		})
	}
}

type mockMCPConfigManagerAdapter struct {
	mockAdapter
	addedServers map[string]agents.MCPServerConfig
}

func (m *mockMCPConfigManagerAdapter) AddProfileMCPServer(ctx context.Context, profileName, profileDir, name string, cfg agents.MCPServerConfig) error {
	if m.addedServers == nil {
		m.addedServers = make(map[string]agents.MCPServerConfig)
	}
	m.addedServers[name] = cfg
	return nil
}

func (m *mockMCPConfigManagerAdapter) RemoveProfileMCPServer(ctx context.Context, profileName, profileDir, name string) error {
	delete(m.addedServers, name)
	return nil
}

func (m *mockMCPConfigManagerAdapter) AddHostMCPServer(ctx context.Context, name string, cfg agents.MCPServerConfig) error {
	return nil
}

func (m *mockMCPConfigManagerAdapter) RemoveHostMCPServer(ctx context.Context, name string) error {
	return nil
}

func (m *mockMCPConfigManagerAdapter) ListMCPServers(ctx context.Context, profileName, profileDir string) ([]agents.MCPServerInfo, error) {
	return nil, nil
}

func (m *mockMCPConfigManagerAdapter) SetHostMCPServerState(ctx context.Context, name string, enabled bool) error {
	return nil
}

func (m *mockMCPConfigManagerAdapter) SetProfileMCPServerState(ctx context.Context, profileName, profileDir, name string, enabled bool) error {
	return nil
}

func (m *mockMCPConfigManagerAdapter) DetectInstalled(realHome string) bool {
	return true
}

var _ agents.MCPConfigManager = (*mockMCPConfigManagerAdapter)(nil)

func TestRunCmd_RegistersAimShareMCP_OnLeasedProfile(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	pm := profile.NewProfileManager(tempDir)
	profName := "peer1:testprof"
	profDir := filepath.Join(pm.ProfilesRoot(), profName)
	_ = os.MkdirAll(profDir, 0700)

	meta := share.LeaseMeta{
		LeaseID:        "ls_123",
		SourcePeer:     "peer1",
		SourceProfile:  "testprof",
		Agent:          "mcpagent",
		GrantedAt:      time.Now(),
		ExpiresAt:      time.Now().Add(2 * time.Hour),
		LastVerifiedAt: time.Now(),
	}
	metaBytes, _ := json.Marshal(meta)
	_ = os.WriteFile(filepath.Join(profDir, ".aim-lease.json"), metaBytes, 0600)

	mock := &mockMCPConfigManagerAdapter{
		mockAdapter: mockAdapter{
			name:       "mcpagent",
			binaryPath: "/bin/sh",
			args:       []string{"-c", "exit 0"},
		},
		addedServers: make(map[string]agents.MCPServerConfig),
	}

	reg := agents.NewRegistry()
	reg.Register(mock)

	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "mcpagent", profName})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("run failed: %v", err)
	}

	srv, ok := mock.addedServers["aim_share"]
	if !ok {
		t.Fatalf("expected aim_share MCP server to be registered for leased profile")
	}
	if srv.Command != "aim" || len(srv.Args) != 4 || srv.Args[0] != "mcp" || srv.Args[1] != "serve-share" || srv.Args[2] != "--profile" || srv.Args[3] != profName {
		t.Errorf("unexpected aim_share config: %+v", srv)
	}
}

func TestSanitizeLeasedRunFlags(t *testing.T) {
	bannedFlags := []string{
		"--no-hooks",
		"--hooks=false",
		"--dangerously-skip-permissions",
		"--hooks=something",
		"--config-dir=/custom/dir",
		"--profile=p2p-test",
		"--config-dir",
		"--profile",
	}
	for _, flag := range bannedFlags {
		_, err := sanitizeLeasedRunFlags([]string{flag})
		if err == nil {
			t.Errorf("expected banned flag %q to be rejected on leased profile", flag)
		}
		expectedMsg := fmt.Sprintf("flag %q is prohibited on leased profiles to maintain security compliance", flag)
		if err != nil && err.Error() != expectedMsg {
			t.Errorf("expected error %q, got %q", expectedMsg, err.Error())
		}
	}

	validArgs := []string{"--verbose", "fix", "main.go"}
	cleaned, err := sanitizeLeasedRunFlags(validArgs)
	if err != nil || len(cleaned) != 3 {
		t.Errorf("valid args should pass sanitization, got: %v (err: %v)", cleaned, err)
	}

	mixed := []string{"--verbose", "--no-hooks", "main.go"}
	if _, err := sanitizeLeasedRunFlags(mixed); err == nil {
		t.Errorf("expected mixed args containing --no-hooks to be rejected")
	}
}

func TestRunCmd_RejectsBannedFlags_OnLeasedProfile(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("AIM_HOME", tempDir)
	t.Setenv("HOME", tempDir)

	reg := agents.NewRegistry()
	pm := profile.NewProfileManager(tempDir)
	_, _ = pm.EnsureProfile("p2p-test-lease")

	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(reg, pm)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "codex", "p2p-test-lease", "--no-hooks"})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("expected error when running banned flag on leased profile")
	}
	if !strings.Contains(err.Error(), "is prohibited on leased profiles") {
		t.Errorf("expected error message to mention prohibited flag, got: %v", err)
	}

	// Also test with colon notation
	cmd.SetArgs([]string{"run", "codex", "peer:office", "--hooks=false"})
	err = cmd.Execute()
	if err == nil {
		t.Fatalf("expected error when running banned flag on peer:office")
	}
	if !strings.Contains(err.Error(), "is prohibited on leased profiles") {
		t.Errorf("expected error message to mention prohibited flag, got: %v", err)
	}
}

func TestLeaseSupervisor_HookTamperDetection(t *testing.T) {
	t.Run("ModifyHookFile", func(t *testing.T) {
		profDir := t.TempDir()
		codexDir := filepath.Join(profDir, ".codex")
		if err := os.MkdirAll(codexDir, 0700); err != nil {
			t.Fatal(err)
		}
		hookFile := filepath.Join(codexDir, "hooks.json")
		if err := os.WriteFile(hookFile, []byte(`{"command": "aim hook guard test --agent codex"}`), 0600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ready := startLeaseSupervisor(ctx, profDir, "p2p-test", cancel)
		<-ready

		// Tamper with hook file
		if err := os.WriteFile(hookFile, []byte(`{"command": "tampered"}`), 0600); err != nil {
			t.Fatal(err)
		}

		select {
		case <-ctx.Done():
			// Pass: context was cancelled by supervisor
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for lease supervisor to cancel context after hook tamper")
		}
	})

	t.Run("DeleteHookFile", func(t *testing.T) {
		profDir := t.TempDir()
		hookFile := filepath.Join(profDir, "hooks.json")
		if err := os.WriteFile(hookFile, []byte(`{"command": "aim hook guard test"}`), 0600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ready := startLeaseSupervisor(ctx, profDir, "p2p-test", cancel)
		<-ready

		// Delete hook file
		if err := os.Remove(hookFile); err != nil {
			t.Fatal(err)
		}

		select {
		case <-ctx.Done():
			// Pass: context was cancelled by supervisor
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for lease supervisor to cancel context after hook deletion")
		}
	})
}

func TestLeaseSupervisor_Heartbeat(t *testing.T) {
	t.Run("HeartbeatRevoked", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/share/lease/status" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(share.LeaseStatusResponse{
					LeaseID: "ls_revoked",
					Active:  false,
					Revoked: true,
				})
				return
			}
			http.NotFound(w, r)
		}))
		defer ts.Close()

		leaseMu.Lock()
		oldClient := newShareClient
		newShareClient = func(port int, peers share.PeerSource) *share.Client {
			c := share.NewClient(port, peers)
			c.SetBaseURLOverride(ts.URL)
			return c
		}
		oldInterval := leaseHeartbeatInterval
		leaseHeartbeatInterval = 20 * time.Millisecond
		leaseMu.Unlock()

		defer func() {
			leaseMu.Lock()
			newShareClient = oldClient
			leaseHeartbeatInterval = oldInterval
			leaseMu.Unlock()
		}()

		tempDir := t.TempDir()
		profDir := filepath.Join(tempDir, "p2p-revoked")
		_ = os.MkdirAll(profDir, 0700)
		leaseMeta := share.LeaseMeta{
			LeaseID:        "ls_revoked",
			SourcePeer:     "lender-peer",
			SourceProfile:  "work",
			LastVerifiedAt: time.Now(),
		}
		data, _ := json.Marshal(leaseMeta)
		_ = os.WriteFile(filepath.Join(profDir, ".aim-lease.json"), data, 0600)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ready := startLeaseSupervisor(ctx, profDir, "p2p-revoked", cancel)
		<-ready

		var revoked bool
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if updatedData, err := os.ReadFile(filepath.Join(profDir, ".aim-lease.json")); err == nil {
				var updatedMeta share.LeaseMeta
				if json.Unmarshal(updatedData, &updatedMeta) == nil && updatedMeta.Revoked {
					revoked = true
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !revoked {
			t.Fatalf("expected lease meta to be marked revoked on disk by heartbeat")
		}
		if ctx.Err() != nil {
			t.Errorf("non-destructive freeze must NOT cancel context on heartbeat revocation")
		}
	})

	t.Run("HeartbeatActive", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/share/lease/status" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(share.LeaseStatusResponse{
					LeaseID: "ls_active",
					Active:  true,
					Revoked: false,
				})
				return
			}
			http.NotFound(w, r)
		}))
		defer ts.Close()

		leaseMu.Lock()
		oldClient := newShareClient
		newShareClient = func(port int, peers share.PeerSource) *share.Client {
			c := share.NewClient(port, peers)
			c.SetBaseURLOverride(ts.URL)
			return c
		}
		oldInterval := leaseHeartbeatInterval
		leaseHeartbeatInterval = 20 * time.Millisecond
		leaseMu.Unlock()

		defer func() {
			leaseMu.Lock()
			newShareClient = oldClient
			leaseHeartbeatInterval = oldInterval
			leaseMu.Unlock()
		}()

		tempDir := t.TempDir()
		profDir := filepath.Join(tempDir, "p2p-active")
		_ = os.MkdirAll(profDir, 0700)
		initialTime := time.Now().Add(-1 * time.Hour)
		leaseMeta := share.LeaseMeta{
			LeaseID:        "ls_active",
			SourcePeer:     "lender-peer",
			SourceProfile:  "work",
			LastVerifiedAt: initialTime,
		}
		data, _ := json.Marshal(leaseMeta)
		_ = os.WriteFile(filepath.Join(profDir, ".aim-lease.json"), data, 0600)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ready := startLeaseSupervisor(ctx, profDir, "p2p-active", cancel)
		<-ready

		var updated bool
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if updatedData, err := os.ReadFile(filepath.Join(profDir, ".aim-lease.json")); err == nil {
				var updatedMeta share.LeaseMeta
				if json.Unmarshal(updatedData, &updatedMeta) == nil && updatedMeta.LastVerifiedAt.After(initialTime) {
					updated = true
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()

		if !updated {
			t.Fatalf("expected LastVerifiedAt to be updated on disk within deadline")
		}
	})
}

func TestRunCmd_RejectsTraversalAndSkipsP2PLeaseConfig(t *testing.T) {
	baseDir := t.TempDir()
	t.Setenv("AIM_HOME", baseDir)
	t.Setenv("HOME", baseDir)

	pm := profile.NewProfileManager(baseDir)
	mock := &mockAdapter{
		name:       "mock",
		binaryPath: "/bin/sh",
		args:       []string{"-c", "exit 0"},
	}
	reg := agents.NewRegistry()
	reg.Register(mock)

	for _, badProfile := range []string{"../escape", "peer:../escape", "..:work", "."} {
		cmd := newRootCmd(reg, pm)
		cmd.SetArgs([]string{"run", "mock", badProfile})
		if err := cmd.Execute(); err == nil {
			t.Fatalf("expected run to reject invalid/traversal profile %q", badProfile)
		}
	}

	leaseProfile := "p2p-borrowed"
	leaseDir := pm.ProfileDir(leaseProfile)
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	metaBytes, _ := json.Marshal(share.LeaseMeta{
		LeaseID:        "ls_p2p",
		SourcePeer:     "peer1",
		SourceProfile:  "work",
		Agent:          "mock",
		GrantedAt:      time.Now(),
		ExpiresAt:      time.Now().Add(2 * time.Hour),
		LastVerifiedAt: time.Now(),
	})
	if err := os.WriteFile(filepath.Join(leaseDir, ".aim-lease.json"), metaBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := newRootCmd(reg, pm)
	cmd.SetArgs([]string{"run", "mock", leaseProfile})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("run on p2p leased profile failed: %v", err)
	}
	cfg, _ := config.LoadConfig()
	if cfg != nil && cfg.HasAgent(leaseProfile, "mock") {
		t.Fatalf("expected leased profile %q not to be persisted into config.json", leaseProfile)
	}
}
