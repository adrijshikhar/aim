package main

import (
	"os"
	"testing"
)

// TestMain provides an isolated scratch AIM_HOME, AIM_REAL_HOME, and HOME for
// the cmd/aim package so no test profile bridges, config writes, or dotfile
// symlinks can touch the user's real home directory. A test that overrides any
// of these env vars itself still wins.
func TestMain(m *testing.M) {
	tempHome, err := os.MkdirTemp("", "aim-test-cmd-home-*")
	if err != nil {
		panic(err)
	}
	realHome, err := os.MkdirTemp("", "aim-test-cmd-real-home-*")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("AIM_HOME", tempHome)
	_ = os.Setenv("AIM_REAL_HOME", realHome)
	_ = os.Setenv("HOME", tempHome)

	code := m.Run()

	_ = os.RemoveAll(tempHome)
	_ = os.RemoveAll(realHome)
	os.Exit(code)
}
