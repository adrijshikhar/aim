package agents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupLeasedProfileHooks(t *testing.T) {
	tests := []struct {
		name         string
		agent        string
		profileName  string
		wantRelPath  string
		wantContains []string
		wantSymlinks []string
		wantErr      bool
	}{
		{
			name:        "codex provisions isolated hooks and removes host symlinks",
			agent:       "codex",
			profileName: "peer-a:work",
			wantRelPath: filepath.Join(".codex", "hooks.json"),
			wantContains: []string{
				"UserPromptSubmit",
				"PreToolUse",
				"SubagentStart",
				`aim hook guard \"peer-a:work\" --agent codex`,
			},
			wantSymlinks: []string{
				filepath.Join(".codex", "plugins"),
				filepath.Join(".codex", "hooks"),
				filepath.Join(".codex", "hooks.json"),
			},
		},
		{
			name:        "claude provisions isolated settings and removes host symlink",
			agent:       "claude",
			profileName: "peer-b:dev",
			wantRelPath: filepath.Join(".claude", "settings.json"),
			wantContains: []string{
				"UserPromptSubmit",
				"PreToolUse",
				`aim hook guard \"peer-b:dev\" --agent claude`,
			},
			wantSymlinks: []string{
				filepath.Join(".claude", "settings.json"),
			},
		},
		{
			name:        "agy provisions isolated hooks and removes host symlinks",
			agent:       "agy",
			profileName: "peer-c:main",
			wantRelPath: filepath.Join(".gemini", "config", "hooks.json"),
			wantContains: []string{
				"aim-guard",
				"PreInvocation",
				"PreToolUse",
				`aim hook guard \"peer-c:main\" --agent agy`,
			},
			wantSymlinks: []string{
				filepath.Join(".gemini", "config", "plugins"),
				filepath.Join(".gemini", "config", "hooks"),
				filepath.Join(".gemini", "config", "hooks.json"),
			},
		},
		{
			name:        "unsupported agent is a no-op",
			agent:       "unknown-agent",
			profileName: "peer-a:work",
		},
		{
			name:        "rejects shell injection in profile name",
			agent:       "codex",
			profileName: `work";rm -rf /`,
			wantErr:     true,
		},
		{
			name:        "rejects path separator in profile name",
			agent:       "claude",
			profileName: "peer/work",
			wantErr:     true,
		},
		{
			name:        "rejects empty profile name",
			agent:       "agy",
			profileName: "",
			wantErr:     true,
		},
		{
			name:        "rejects dot-dot traversal in profile name",
			agent:       "codex",
			profileName: "..",
			wantErr:     true,
		},
		{
			name:        "rejects leading colon in profile name",
			agent:       "codex",
			profileName: ":work",
			wantErr:     true,
		},
		{
			name:        "rejects trailing colon in profile name",
			agent:       "codex",
			profileName: "peer:",
			wantErr:     true,
		},
		{
			name:        "rejects multiple colons in profile name",
			agent:       "codex",
			profileName: "a:b:c",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profDir := t.TempDir()
			hostDummy := filepath.Join(t.TempDir(), "host-target")
			if err := os.WriteFile(hostDummy, []byte("host-hook"), 0o600); err != nil {
				t.Fatal(err)
			}

			for _, rel := range tt.wantSymlinks {
				p := filepath.Join(profDir, rel)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(hostDummy, p); err != nil {
					t.Fatal(err)
				}
			}

			err := SetupLeasedProfileHooks(tt.agent, tt.profileName, profDir)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for profile %q, got nil", tt.profileName)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tt.wantRelPath == "" {
				return
			}

			hookFile := filepath.Join(profDir, tt.wantRelPath)
			fi, err := os.Lstat(hookFile)
			if err != nil {
				t.Fatalf("stat hook file: %v", err)
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				t.Fatalf("expected %s to be a regular file, not a symlink", hookFile)
			}
			if fi.Mode().Perm() != 0o600 {
				t.Errorf("expected permissions 0600 on %s, got %o", hookFile, fi.Mode().Perm())
			}

			data, err := os.ReadFile(hookFile)
			if err != nil {
				t.Fatal(err)
			}
			content := string(data)
			for _, sub := range tt.wantContains {
				if !strings.Contains(content, sub) {
					t.Errorf("expected hook file to contain %q, got:\n%s", sub, content)
				}
			}

			// Host symlink entries must have been removed (except the newly written regular hook file).
			for _, rel := range tt.wantSymlinks {
				if rel == tt.wantRelPath {
					continue
				}
				if _, err := os.Lstat(filepath.Join(profDir, rel)); !os.IsNotExist(err) {
					t.Errorf("expected symlink %s to be removed, stat err=%v", rel, err)
				}
			}

			// Calling a second time must be idempotent.
			if err := SetupLeasedProfileHooks(tt.agent, tt.profileName, profDir); err != nil {
				t.Fatalf("second SetupLeasedProfileHooks failed: %v", err)
			}
		})
	}
}
