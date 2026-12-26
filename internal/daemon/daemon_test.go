package daemon

import (
	"context"
	"encoding/xml"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/agents"
	"github.com/aim-cli/aim/internal/profile"
	"github.com/aim-cli/aim/internal/usage"
)

func TestGeneratePlist(t *testing.T) {
	cfg := PlistConfig{
		Label:       DefaultServiceLabel,
		BinaryPath:  "/usr/local/bin/aim",
		Args:        []string{"daemon", "run"},
		IntervalSec: 900,
		LogPath:     "/Users/test/.aim/daemon.log",
		EnvVars: map[string]string{
			"PATH": "/opt/homebrew/bin:/usr/bin:/bin",
		},
	}

	data, err := GeneratePlist(cfg)
	if err != nil {
		t.Fatalf("GeneratePlist failed: %v", err)
	}

	content := string(data)
	if !strings.Contains(content, "<string>com.aim-cli.daemon</string>") {
		t.Errorf("expected plist to contain service label, got:\n%s", content)
	}
	if !strings.Contains(content, "<string>/usr/local/bin/aim</string>") {
		t.Errorf("expected plist to contain binary path, got:\n%s", content)
	}
	if !strings.Contains(content, "<string>daemon</string>") || !strings.Contains(content, "<string>run</string>") {
		t.Errorf("expected plist to contain daemon run args, got:\n%s", content)
	}
	if !strings.Contains(content, "<key>StartInterval</key>") || !strings.Contains(content, "<integer>900</integer>") {
		t.Errorf("expected plist to specify StartInterval 900, got:\n%s", content)
	}
	if !strings.Contains(content, "<key>RunAtLoad</key>\n\t<true/>") && !strings.Contains(content, "<key>RunAtLoad</key><true/>") && !strings.Contains(content, "<key>RunAtLoad</key>") {
		t.Errorf("expected plist to specify RunAtLoad, got:\n%s", content)
	}
	if !strings.Contains(content, "<string>/Users/test/.aim/daemon.log</string>") {
		t.Errorf("expected plist to specify log path, got:\n%s", content)
	}

	// Verify XML well-formedness
	var parsed struct {
		XMLName xml.Name `xml:"plist"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		t.Errorf("generated plist is not valid XML: %v", err)
	}
}

func TestGenerateSystemd(t *testing.T) {
	cfg := SystemdConfig{
		ServiceName: "aim-daemon",
		BinaryPath:  "/usr/local/bin/aim",
		Args:        []string{"daemon", "run"},
		Interval:    15 * time.Minute,
	}

	serviceData, err := GenerateSystemdService(cfg)
	if err != nil {
		t.Fatalf("GenerateSystemdService failed: %v", err)
	}
	serviceStr := string(serviceData)
	if !strings.Contains(serviceStr, "ExecStart=/usr/local/bin/aim daemon run") {
		t.Errorf("expected ExecStart with daemon run, got:\n%s", serviceStr)
	}

	timerData, err := GenerateSystemdTimer(cfg)
	if err != nil {
		t.Fatalf("GenerateSystemdTimer failed: %v", err)
	}
	timerStr := string(timerData)
	if !strings.Contains(timerStr, "OnUnitActiveSec=15m") {
		t.Errorf("expected timer to have OnUnitActiveSec=15m, got:\n%s", timerStr)
	}
	if !strings.Contains(timerStr, "Unit=aim-daemon.service") {
		t.Errorf("expected timer to specify Unit=aim-daemon.service, got:\n%s", timerStr)
	}
}

func TestStatus_NotInstalled(t *testing.T) {
	tmpDir := t.TempDir()
	info, err := Status(tmpDir, tmpDir)
	if err != nil {
		t.Fatalf("Status returned unexpected error: %v", err)
	}
	if info.Installed {
		t.Errorf("expected Installed to be false for empty directory")
	}
	if info.Active {
		t.Errorf("expected Active to be false for empty directory")
	}
}

func TestStatus_LegacyPlist(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("skipping macOS-specific launchd legacy test")
	}
	tmpHome := t.TempDir()
	legacyDir := filepath.Join(tmpHome, "Library", "LaunchAgents")
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	legacyPlist := filepath.Join(legacyDir, LegacyServiceLabel+".plist")
	if err := os.WriteFile(legacyPlist, []byte("<plist></plist>"), 0644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	info, err := Status(t.TempDir(), tmpHome)
	if err != nil {
		t.Fatalf("Status returned unexpected error: %v", err)
	}
	if !info.Installed {
		t.Errorf("expected Installed to be true for legacy plist")
	}
	if info.Label != LegacyServiceLabel {
		t.Errorf("expected Label to be %s, got %s", LegacyServiceLabel, info.Label)
	}
	if info.ConfigPath != legacyPlist {
		t.Errorf("expected ConfigPath to be %s, got %s", legacyPlist, info.ConfigPath)
	}
}

func TestLogExecution(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "daemon.log")

	if err := AppendDaemonLog(logPath, "INFO", "quota refresh completed for 2 profiles"); err != nil {
		t.Fatalf("AppendDaemonLog failed: %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("failed to read daemon log: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "quota refresh completed for 2 profiles") {
		t.Errorf("expected log to contain message, got: %s", content)
	}
	// Verify timestamp exists and level exists
	if !strings.Contains(content, "[INFO]") {
		t.Errorf("expected [INFO] level tag in log, got: %s", content)
	}
	if !strings.Contains(content, "[") || !strings.Contains(content, "]") {
		t.Errorf("expected timestamp bracket in log, got: %s", content)
	}
}

func TestLogRotation(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "daemon.log")

	// Create a large file exceeding 5MB
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("failed to create dummy log: %v", err)
	}
	if err := f.Truncate(5*1024*1024 + 100); err != nil {
		f.Close()
		t.Fatalf("failed to truncate dummy log: %v", err)
	}
	f.Close()

	// Append a new entry, which should trigger rotation
	if err := AppendDaemonLog(logPath, "INFO", "post rotation line"); err != nil {
		t.Fatalf("AppendDaemonLog failed: %v", err)
	}

	// Verify daemon.log.1 exists and is > 5MB
	rotatedInfo, err := os.Stat(logPath + ".1")
	if err != nil {
		t.Fatalf("expected rotated log file daemon.log.1 to exist: %v", err)
	}
	if rotatedInfo.Size() < 5*1024*1024 {
		t.Errorf("expected rotated log to be > 5MB, got %d bytes", rotatedInfo.Size())
	}

	// Verify active daemon.log exists and contains the new entry
	activeData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("failed to read active log: %v", err)
	}
	if !strings.Contains(string(activeData), "post rotation line") {
		t.Errorf("expected new line in active log, got %s", string(activeData))
	}
}

func TestReadLastRunFromLog(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "daemon.log")

	// Empty / nonexistent log
	lastRun, msg := ReadLastDaemonRun(logPath)
	if !lastRun.IsZero() {
		t.Errorf("expected zero time for nonexistent log")
	}
	if msg != "" {
		t.Errorf("expected empty message for nonexistent log")
	}

	// Add entries
	if err := AppendDaemonLog(logPath, "INFO", "first run"); err != nil {
		t.Fatalf("AppendDaemonLog failed: %v", err)
	}
	if err := AppendDaemonLog(logPath, "INFO", "second run completed successfully"); err != nil {
		t.Fatalf("AppendDaemonLog failed: %v", err)
	}

	lastRun, msg = ReadLastDaemonRun(logPath)
	if lastRun.IsZero() {
		t.Errorf("expected non-zero time for populated log")
	}
	if !strings.Contains(msg, "second run completed successfully") {
		t.Errorf("expected last line message, got: %q", msg)
	}
}

type mockUsageAdapter struct {
	agents.BaseAdapter
}

func (m *mockUsageAdapter) HasCredentials(profileDir string) bool { return true }
func (m *mockUsageAdapter) PrepareEnv(ctx context.Context, profileName, profileDir string) (agents.LaunchEnv, error) {
	return agents.LaunchEnv{}, nil
}
func (m *mockUsageAdapter) GetUsage(ctx context.Context, profile, profileDir string) (*usage.Report, error) {
	return &usage.Report{
		Agent:     m.Name(),
		Profile:   profile,
		FetchedAt: time.Now(),
		Status:    usage.StatusOK,
		Windows: []usage.LimitWindow{
			{Name: "5-hour limit", RemainingPct: 75},
		},
	}, nil
}

func TestRunOnce_NilSafety(t *testing.T) {
	if err := RunOnce(context.Background(), nil, nil, t.TempDir()); err == nil {
		t.Errorf("expected error for nil registry and pm")
	}
}

func TestRunOnce_Success(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("AIM_HOME", tmpDir)
	reg := agents.NewRegistry()
	ad := &mockUsageAdapter{
		BaseAdapter: agents.NewBaseAdapter("mock", "Mock Agent", "mock", nil),
	}
	reg.Register(ad)

	pm := profile.NewProfileManager(tmpDir)
	if _, err := pm.EnsureProfile("work"); err != nil {
		t.Fatalf("EnsureProfile failed: %v", err)
	}

	err := RunOnce(context.Background(), reg, pm, tmpDir)
	if err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}

	// Verify log was appended
	logPath := filepath.Join(tmpDir, "daemon.log")
	lastRun, msg := ReadLastDaemonRun(logPath)
	if lastRun.IsZero() {
		t.Errorf("expected last run timestamp in daemon.log")
	}
	if !strings.Contains(msg, "quota refresh completed") {
		t.Errorf("expected log message to contain 'quota refresh completed', got: %s", msg)
	}

	// Verify cache store contains report
	cache := usage.NewCacheStore(tmpDir, usage.DefaultTTL)
	rep, ok := cache.Get("mock", "work")
	if !ok {
		t.Fatalf("expected cached report for mock:work, but not found")
	}
	if rep.Status != usage.StatusOK || len(rep.Windows) == 0 {
		t.Errorf("cached report does not match expected: %+v", rep)
	}
}

func TestReadDaemonLogs(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "daemon.log")

	// Missing file returns empty without error
	lines, total, err := ReadDaemonLogs(logPath, 10, 0)
	if err != nil {
		t.Fatalf("unexpected error for missing file: %v", err)
	}
	if len(lines) != 0 || total != 0 {
		t.Errorf("expected 0 lines for missing file, got %d, total %d", len(lines), total)
	}

	// Append 5 lines: line1, line22, line333, line4444, line55555
	for i := 1; i <= 5; i++ {
		_ = AppendDaemonLog(logPath, "INFO", strings.Repeat("x", i))
	}

	// Latest 2 lines (offset 0)
	lines, total, err = ReadDaemonLogs(logPath, 2, 0)
	if err != nil {
		t.Fatalf("ReadDaemonLogs failed: %v", err)
	}
	if total != 5 {
		t.Errorf("expected total 5, got %d", total)
	}
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines returned, got %d", len(lines))
	}
	if !strings.Contains(lines[1], "xxxxx") {
		t.Errorf("expected last line to contain xxxxx, got: %s", lines[1])
	}

	// Older 2 lines (offset 2)
	lines, total, err = ReadDaemonLogs(logPath, 2, 2)
	if err != nil {
		t.Fatalf("ReadDaemonLogs failed with offset: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines returned with offset 2, got %d", len(lines))
	}
	if !strings.Contains(lines[0], "xx") || !strings.Contains(lines[1], "xxx") {
		t.Errorf("unexpected offset lines: %+v", lines)
	}
}

func TestReadDaemonLogs_OffsetBeyondTotal(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "daemon.log")
	if err := AppendDaemonLog(logPath, "INFO", "only-one"); err != nil {
		t.Fatal(err)
	}
	lines, total, err := ReadDaemonLogs(logPath, 10, 5)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if total != 1 || len(lines) != 0 {
		t.Errorf("got lines=%v total=%d, want empty with total=1", lines, total)
	}
}

func TestStatus_UninstalledBaseDir(t *testing.T) {
	baseDir := t.TempDir()
	info, err := Status(baseDir)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if info == nil || info.Label == "" {
		t.Fatalf("expected non-nil ServiceInfo with label, got %+v", info)
	}
}
