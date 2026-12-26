package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/daemon"
	"github.com/aim-cli/aim/internal/session"
)

func TestToDaemonDTO(t *testing.T) {
	tests := []struct {
		name            string
		info            *daemon.ServiceInfo
		wantIntervalSec int
		wantLabel       string
	}{
		{name: "nil info returns zero DTO", info: nil, wantIntervalSec: 0},
		{name: "installed with zero interval defaults to 900", info: &daemon.ServiceInfo{Installed: true, Label: "com.aim.daemon"}, wantIntervalSec: 900, wantLabel: "com.aim.daemon"},
		{name: "explicit interval preserved", info: &daemon.ServiceInfo{Active: true, Interval: 5 * time.Minute}, wantIntervalSec: 300},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toDaemonDTO(tt.info)
			if got.IntervalSec != tt.wantIntervalSec {
				t.Errorf("IntervalSec = %d, want %d", got.IntervalSec, tt.wantIntervalSec)
			}
			if got.Label != tt.wantLabel {
				t.Errorf("Label = %q, want %q", got.Label, tt.wantLabel)
			}
		})
	}
}

func TestDaemonService_GetLogs(t *testing.T) {
	baseDir := t.TempDir()
	logPath := filepath.Join(baseDir, "daemon.log")
	if err := os.WriteFile(logPath, []byte("line1\nline2\nline3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := NewDaemonService(nil, nil, baseDir)
	dto, err := svc.GetLogs(t.Context(), 2, 0)
	if err != nil {
		t.Fatalf("GetLogs failed: %v", err)
	}
	if dto.TotalLines != 3 || len(dto.Lines) != 2 {
		t.Fatalf("unexpected logs DTO: %+v", dto)
	}
}

func TestParseAgyStepLine_And_OpenAgyTranscriptFile(t *testing.T) {
	tests := []struct {
		name     string
		line     string
		wantOK   bool
		wantRole string
		wantTool string
	}{
		{name: "user input", line: `{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"hello","created_at":"2026-12-26T10:00:00Z"}`, wantOK: true, wantRole: roleUser},
		{name: "planner response with tool call", line: `{"source":"MODEL","type":"PLANNER_RESPONSE","content":"checking","tool_calls":[{"name":"read_file","args":{"Path":"/tmp/a"}}]}`, wantOK: true, wantRole: roleAssistant, wantTool: "read_file"},
		{name: "malformed json", line: `{bad`, wantOK: false},
		{name: "unknown step type", line: `{"source":"OTHER","type":"HEARTBEAT"}`, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseAgyStepLine([]byte(tt.line), 1)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if got.Role != tt.wantRole {
				t.Errorf("role = %q, want %q", got.Role, tt.wantRole)
			}
			if tt.wantTool != "" && (len(got.ToolCalls) != 1 || got.ToolCalls[0].ToolName != tt.wantTool) {
				t.Errorf("tool calls = %+v, want %q", got.ToolCalls, tt.wantTool)
			}
		})
	}

	t.Run("openAgyTranscriptFile rejects path escape", func(t *testing.T) {
		root := t.TempDir()
		outside := filepath.Join(t.TempDir(), "transcript.jsonl")
		if err := os.WriteFile(outside, []byte(`{}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sess := &session.Session{
			Profile:     "work",
			StoragePath: outside,
		}
		if _, err := openAgyTranscriptFile(sess, root); err == nil {
			t.Fatalf("expected error for transcript path escaping allowed profile root")
		}
	})

	t.Run("parseAgyTranscript reads valid file inside profile", func(t *testing.T) {
		root := t.TempDir()
		logDir := filepath.Join(root, "work", ".gemini", "brain", "abc", ".system_generated", "logs")
		if err := os.MkdirAll(logDir, 0o700); err != nil {
			t.Fatal(err)
		}
		tPath := filepath.Join(logDir, "transcript.jsonl")
		content := `{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"hi"}` + "\n" +
			`{"source":"MODEL","type":"PLANNER_RESPONSE","content":"hello!"}` + "\n"
		if err := os.WriteFile(tPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		sess := &session.Session{
			Profile:     "work",
			StoragePath: tPath,
		}
		turns, err := parseAgyTranscript(sess, root)
		if err != nil {
			t.Fatalf("parseAgyTranscript failed: %v", err)
		}
		if len(turns) != 2 || turns[0].Role != roleUser || turns[1].Role != roleAssistant {
			t.Fatalf("unexpected turns: %+v", turns)
		}
	})
}
