package catalyst_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/session"
	"github.com/aim-cli/aim/internal/session/catalyst"
)

func TestBridge_WriteAndReadHandoffBrief(t *testing.T) {
	tmpDir := t.TempDir()
	branch := "feat/awesome-feature"

	b := catalyst.NewBridge()
	s := session.NewSession("775e6ada-1595-4e7e-84fa-ce0ea71e3007", "Build Auth Module", "agy", "work", false, time.Now())
	s.Summary = "Initial tokens and middleware configured."

	briefPath, err := b.WriteHandoffBrief(tmpDir, branch, &s)
	if err != nil {
		t.Fatalf("WriteHandoffBrief failed: %v", err)
	}

	expectedKey := "feat-awesome-feature.json"
	expectedPath := filepath.Join(tmpDir, ".catalyst", "handoffs", expectedKey)
	if briefPath != expectedPath {
		t.Errorf("expected brief path %s, got %s", expectedPath, briefPath)
	}

	// Verify file exists and has valid JSON
	data, err := os.ReadFile(briefPath)
	if err != nil {
		t.Fatalf("failed to read brief: %v", err)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("invalid json: %v", err)
	}

	if raw["schema_version"] != float64(1) {
		t.Errorf("expected schema_version 1, got %v", raw["schema_version"])
	}
	if raw["goal"] != "Continue session: Build Auth Module" {
		t.Errorf("expected goal 'Continue session: Build Auth Module', got %v", raw["goal"])
	}

	// Verify ReadHandoffBrief
	readBrief, err := b.ReadHandoffBrief(tmpDir, branch)
	if err != nil {
		t.Fatalf("ReadHandoffBrief failed: %v", err)
	}
	if readBrief.Branch != branch {
		t.Errorf("expected branch %s, got %s", branch, readBrief.Branch)
	}
	if readBrief.Notes != s.Summary {
		t.Errorf("expected notes %q, got %q", s.Summary, readBrief.Notes)
	}
}

func TestBridge_EdgeCases_And_ResolveRepoAndBranch(t *testing.T) {
	t.Run("BranchToKey sanitization and truncation", func(t *testing.T) {
		longBranch := "feat/" + string(make([]byte, 120))
		if got := catalyst.BranchToKey(""); got != "default" {
			t.Errorf("empty branch = %q, want default", got)
		}
		if got := catalyst.BranchToKey(`feat\sub/branch`); got != "feat-sub-branch" {
			t.Errorf("backslash/slash branch = %q, want feat-sub-branch", got)
		}
		if got := catalyst.BranchToKey(longBranch); len(got) != 80 {
			t.Errorf("long branch key len = %d, want 80", len(got))
		}
	})

	t.Run("WriteHandoffBrief rejects nil session", func(t *testing.T) {
		b := catalyst.NewBridge()
		if _, err := b.WriteHandoffBrief(t.TempDir(), "main", nil); err == nil {
			t.Fatalf("expected error for nil session")
		}
	})

	t.Run("WriteHandoffBrief uses default goal when title is empty", func(t *testing.T) {
		b := catalyst.NewBridge()
		tmpDir := t.TempDir()
		s := session.NewSession("id-1", "", "codex", "work", false, time.Now())
		if _, err := b.WriteHandoffBrief(tmpDir, "main", &s); err != nil {
			t.Fatalf("WriteHandoffBrief failed: %v", err)
		}
		got, err := b.ReadHandoffBrief(tmpDir, "main")
		if err != nil {
			t.Fatalf("ReadHandoffBrief failed: %v", err)
		}
		if got.Goal != "Continue session: AIM Resumed Session" {
			t.Errorf("goal = %q, want default goal", got.Goal)
		}
	})

	t.Run("ReadHandoffBrief handles missing and corrupt files", func(t *testing.T) {
		b := catalyst.NewBridge()
		tmpDir := t.TempDir()
		if _, err := b.ReadHandoffBrief(tmpDir, "missing"); err == nil {
			t.Fatalf("expected error for missing brief")
		}
		dir := filepath.Join(tmpDir, ".catalyst", "handoffs")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "corrupt.json"), []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := b.ReadHandoffBrief(tmpDir, "corrupt"); err == nil {
			t.Fatalf("expected error for corrupt brief")
		}
	})

	t.Run("ResolveRepoAndBranch non-git dir falls back to default", func(t *testing.T) {
		nonGit := t.TempDir()
		root, branch, err := catalyst.ResolveRepoAndBranch(nonGit)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if root != nonGit || branch != "default" {
			t.Errorf("got (%q, %q), want (%q, default)", root, branch, nonGit)
		}
	})
}
