package agy

import (
	"os"
	"testing"
)

// TestMain provides an isolated scratch AIM_HOME, AIM_REAL_HOME, and HOME for
// the internal/agents/agy package so no test config writes, shared state, or
// profile bridges can touch the user's real home directory.
func TestMain(m *testing.M) {
	tempHome, err := os.MkdirTemp("", "aim-test-agy-home-*")
	if err != nil {
		panic(err)
	}
	realHome, err := os.MkdirTemp("", "aim-test-agy-real-home-*")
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
