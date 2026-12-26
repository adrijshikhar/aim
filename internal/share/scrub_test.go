package share

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Launching an agent links parts of a leased profile, such as .config, to the
// borrower's own home. Ending the lease must not reach through those links.
func TestScrubCredentials_LeavesTheBorrowersOwnFiles(t *testing.T) {
	home, lease := t.TempDir(), t.TempDir()
	own := []string{
		".config/gcloud/application_default_credentials.json",
		".config/codex/auth.json",
		".local/share/uv/credentials/credentials.toml",
		"own-codex-config.toml",
	}
	for _, rel := range own {
		writeTestFile(t, filepath.Join(home, rel), "own "+rel)
	}
	writeTestFile(t, filepath.Join(lease, ".codex/auth.json"), "lent")
	for link, target := range map[string]string{
		".config":            ".config",
		".local":             ".local",
		".codex/config.toml": "own-codex-config.toml",
	} {
		if err := os.Symlink(filepath.Join(home, target), filepath.Join(lease, link)); err != nil {
			t.Fatal(err)
		}
	}

	if err := NewLeaseManager(filepath.Dir(lease)).ScrubCredentials(lease); err != nil {
		t.Fatal(err)
	}

	for _, rel := range own {
		if got, err := os.ReadFile(filepath.Join(home, rel)); err != nil || string(got) != "own "+rel {
			t.Errorf("the borrower's %s was changed: %q, %v", rel, got, err)
		}
	}
	for _, rel := range []string{".codex/auth.json", ".codex/config.toml"} {
		if _, err := os.Lstat(filepath.Join(lease, rel)); !os.IsNotExist(err) {
			t.Errorf("%s is still in the lease: %v", rel, err)
		}
	}
}

func TestScrubCredentials_RemovesLentFilesFromRealDirectories(t *testing.T) {
	lease := t.TempDir()
	lent := []string{
		".claude/.credentials.json", ".codex/auth.json", ".config/codex/auth.json",
		".config/gcloud/application_default_credentials.json",
	}
	for _, rel := range lent {
		writeTestFile(t, filepath.Join(lease, rel), "lent")
	}
	if err := NewLeaseManager(filepath.Dir(lease)).ScrubCredentials(lease); err != nil {
		t.Fatal(err)
	}
	for _, rel := range lent {
		if _, err := os.Lstat(filepath.Join(lease, rel)); !os.IsNotExist(err) {
			t.Errorf("%s is still in the lease: %v", rel, err)
		}
	}
}

// The same links must not carry a personal login out of the lender's home, or
// overwrite the borrower's when a lease is renewed.
func TestLease_NeverReachesThePersonalCodexLogin(t *testing.T) {
	const rel = ".config/codex/auth.json"
	linkedHome := func(t *testing.T, profileDir string) string {
		t.Helper()
		home := t.TempDir()
		writeTestFile(t, filepath.Join(home, rel), "personal")
		if err := os.Symlink(filepath.Join(home, ".config"), filepath.Join(profileDir, ".config")); err != nil {
			t.Fatal(err)
		}
		return home
	}

	t.Run("lender", func(t *testing.T) {
		profilesDir := t.TempDir()
		dir := filepath.Join(profilesDir, "work")
		writeTestFile(t, filepath.Join(dir, ".codex/auth.json"), fakeCodexLogin)
		linkedHome(t, dir)
		for _, agent := range []string{"codex", "all"} {
			payload, err := PackageProfileCredentials(profilesDir, "work", agent)
			if err != nil {
				t.Fatal(err)
			}
			assertSameFiles(t, decodeFiles(t, payload.Files), map[string]string{".codex/auth.json": fakeCodexLogin})
		}
	})

	t.Run("renewal", func(t *testing.T) {
		mgr, profilesDir := setupTestLeaseManager(t)
		files := map[string]string{".codex/auth.json": fakeCodexLogin, rel: "from an older lender"}
		name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "codex", nil, files))
		if err != nil {
			t.Fatal(err)
		}
		home := linkedHome(t, filepath.Join(profilesDir, name))
		if _, err := installTestLease(mgr, "alice", "work", leaseWith("ls-2", "codex", nil, files)); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(home, rel)); err != nil || string(got) != "personal" {
			t.Fatalf("the borrower's own login is now %q, %v", got, err)
		}
	})
}

// A link in place of the profile must not direct the scrub at another profile, or at the user's home.
func TestScrubCredentials_RefusesALinkedProfile(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)
	personal := t.TempDir()
	login := filepath.Join(personal, ".codex/auth.json")
	writeTestFile(t, login, "personal")
	link := filepath.Join(profilesDir, "alice:work")
	if err := os.Symlink(personal, link); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ScrubCredentials(link); err == nil {
		t.Error("no error, although nothing was scrubbed")
	}
	if got, err := os.ReadFile(login); err != nil || string(got) != "personal" {
		t.Errorf("the personal login is now %q, %v", got, err)
	}
}

// The second name of a file can be the borrower's own login.
func TestScrubCredentials_LeavesAHardLinkedLogin(t *testing.T) {
	home, lease := t.TempDir(), t.TempDir()
	own := filepath.Join(home, "auth.json")
	writeTestFile(t, own, "own login")
	linked := filepath.Join(lease, ".codex", "auth.json")
	if err := os.MkdirAll(filepath.Dir(linked), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(own, linked); err != nil {
		t.Fatal(err)
	}
	if err := NewLeaseManager(filepath.Dir(lease)).ScrubCredentials(lease); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(own); err != nil || string(got) != "own login" {
		t.Errorf("the borrower's login is now %q, %v", got, err)
	}
	if _, err := os.Lstat(linked); !os.IsNotExist(err) {
		t.Errorf("the lease still has the file: %v", err)
	}
}
