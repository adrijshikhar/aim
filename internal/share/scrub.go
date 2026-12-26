package share

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
)

// scrubbedFiles are all credential files that any version of aim lent.
var scrubbedFiles = []string{
	".claude/.credentials.json",
	".claude/auth.json",
	".claude.json",
	".claude/.claude.json",
	".codex/auth.json",
	".codex/config.toml",
	".config/codex/auth.json",
	".gemini/antigravity-cli/antigravity-oauth-token",
	".gemini/antigravity-cli/config.json",
	".config/gcloud/application_default_credentials.json",
	".gemini/gemini-oauth-token",
	".gemini/oauth.json",
	".local/share/uv/credentials/credentials.toml",
	".local/share/uv/credentials/credentials.toml.lock",
}

// errReplaced reports that a path stopped being what it was a moment before.
var errReplaced = errors.New("it was replaced meanwhile")

// ScrubCredentials zeroes and removes the credentials in a leased profile directory.
func (m *LeaseManager) ScrubCredentials(targetDir string) error {
	return scrubFiles(targetDir, scrubbedFiles)
}

func scrubFiles(targetDir string, files []string) error {
	root, err := openRealRoot(targetDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("credentials not scrubbed: %w", err)
	}
	defer func() { _ = root.Close() }()

	var errs []error
	for _, rel := range files {
		if err := scrubLentFile(root, rel); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// openRealRoot opens a directory that is no link.
func openRealRoot(path string) (*os.Root, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, fmt.Errorf("%s is not a real directory", path)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	// OpenRoot follows a link that took the directory's place after the check above.
	if opened, err := root.Stat("."); err != nil || !os.SameFile(before, opened) {
		_ = root.Close()
		return nil, fmt.Errorf("%s: %w", path, cmp.Or(err, errReplaced))
	}
	return root, nil
}

// scrubLentFile zeroes and removes one file of a leased profile. Launching an agent links parts of the profile,
// such as .config, to the borrower's own home: nothing behind such a link is touched, and of a linked file only
// the link goes. Every step works on an open directory or file that was checked, so no link can slip in between.
func scrubLentFile(root *os.Root, rel string) error {
	parent, name := path.Split(rel)
	dir, err := openRealDir(root, strings.FieldsFunc(parent, func(r rune) bool { return r == '/' }))
	if err != nil {
		return fmt.Errorf("open directory of %s: %w", rel, err)
	}
	if dir == nil {
		return nil
	}
	defer func() { _ = dir.Close() }()

	before, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", rel, err)
	}
	if before.IsDir() {
		return nil
	}
	var errs []error
	if before.Mode().IsRegular() {
		if err := zeroFile(dir, name, before); err != nil {
			errs = append(errs, fmt.Errorf("zero %s: %w", rel, err))
		}
	}
	if err := dir.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, fmt.Errorf("remove %s: %w", rel, err))
	}
	return errors.Join(errs...)
}

// openRealDir opens the directory that parts lead to from root, or returns nil when one of them is missing or is
// no real directory. The caller closes the result.
func openRealDir(root *os.Root, parts []string) (*os.Root, error) {
	dir, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		next, err := openRealChild(dir, part)
		_ = dir.Close()
		if next == nil || err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

func openRealChild(dir *os.Root, name string) (*os.Root, error) {
	before, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, nil
	}
	child, err := dir.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if opened, err := child.Stat("."); err != nil || !os.SameFile(before, opened) {
		_ = child.Close()
		return nil, cmp.Or(err, errReplaced)
	}
	return child, nil
}

// maxZeroed bounds the overwriting: a sparse file can claim more than the disk holds. No login is that large.
const maxZeroed = 64 << 20

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// zeroFile overwrites the file that before describes, and no other that has taken its name since. A file with a second
// name elsewhere is left as it is: that name can be the borrower's own login.
func zeroFile(dir *os.Root, name string, before fs.FileInfo) error {
	// Without O_NONBLOCK the call would wait for a reader if a named pipe has taken the name.
	f, err := dir.OpenFile(name, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	opened, err := f.Stat()
	if err == nil && !os.SameFile(before, opened) {
		err = errReplaced
	}
	if err == nil && !hasOtherNames(opened) {
		_, err = io.CopyN(f, zeros{}, min(opened.Size(), maxZeroed))
	}
	return errors.Join(err, f.Close())
}

func hasOtherNames(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink > 1
}
