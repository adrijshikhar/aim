package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/aim-cli/aim/internal/profile"
	"github.com/aim-cli/aim/internal/share"
)

func TestShareEnable_AgentFlag(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AIM_HOME", dir)
	pm := profile.NewProfileManager(dir)
	enable := func(args ...string) (string, error) {
		cmd := newShareEnableCmd(pm)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"work"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}
	store := share.NewStore(dir)
	t.Cleanup(func() { _ = store.Close() })
	if err := store.SetGlobalMode("off"); err != nil {
		t.Fatal(err)
	}

	// A command that fails must not switch sharing on for the profiles that were shared before.
	if out, err := enable("--agent", "cluade"); err == nil || store.GetGlobalMode() != "off" {
		t.Errorf("global mode is %q after %v: %s", store.GetGlobalMode(), err, out)
	}
	for _, step := range []struct {
		args []string
		want string
	}{
		{nil, "agent=all, claude by default"},
		{[]string{"--agent", "codex"}, "agent=codex only"},
		{nil, "agent=codex only"},
		{[]string{"--agent", "all"}, "agent=all, auto_approve"},
	} {
		if out, err := enable(step.args...); err != nil || !strings.Contains(out, step.want) {
			t.Errorf("%q printed %q, %v, want %q", step.args, out, err, step.want)
		}
	}
	if got := store.GetGlobalMode(); got != "request" {
		t.Errorf("global mode = %q", got)
	}
}
