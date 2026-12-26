package codex

import (
	"strings"
	"testing"
)

func TestIsValidProfileName_LeasedAndInvalid(t *testing.T) {
	valid := []string{
		"work",
		"my_profile-1",
		"peer-a:work",
		"Adrijs-MacBook-Pro:work",
		strings.Repeat("a", 60) + ":" + strings.Repeat("b", 60),
	}
	for _, name := range valid {
		if !isValidProfileName(name) {
			t.Errorf("isValidProfileName(%q) = false, want true", name)
		}
	}

	invalid := []string{
		"",
		".",
		"..",
		":work",
		"peer-a:",
		"a:b:c",
		"../bad",
		"a/b",
		`a\b`,
		"bad space",
		strings.Repeat("a", 129),
	}
	for _, name := range invalid {
		if isValidProfileName(name) {
			t.Errorf("isValidProfileName(%q) = true, want false", name)
		}
	}
}
