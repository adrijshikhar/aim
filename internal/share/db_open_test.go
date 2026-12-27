package share

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func quarantined(t *testing.T, dir string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(dir, "share.db.corrupt.*"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// The dashboard and a command open the database next to each other. One that is in use is not a damaged one: set
// aside, it would take the requests and the audit log with it, under the feet of the process that uses it.
func TestNewStore_ABusyDatabaseIsNotSetAside(t *testing.T) {
	dir := t.TempDir()
	other, err := sql.Open("sqlite", filepath.Join(dir, "share.db"))
	if err != nil {
		t.Fatal(err)
	}
	other.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = other.Close() })
	for _, statement := range []string{"CREATE TABLE mine (id TEXT)", "BEGIN EXCLUSIVE"} {
		if _, err := other.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	released := make(chan error, 1)
	time.AfterFunc(300*time.Millisecond, func() {
		_, err := other.ExecContext(t.Context(), "COMMIT")
		released <- err
	})
	store := NewStore(dir)
	t.Cleanup(func() { _ = store.Close() })
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if found := quarantined(t, dir); len(found) != 0 || store.DBError() != nil {
		t.Errorf("set aside %q, error %v", found, store.DBError())
	}
}

func TestNewStore_OpenedManyTimesAtOnce(t *testing.T) {
	for range 2 {
		dir := t.TempDir()
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				store := NewStore(dir)
				if err := store.DBError(); err != nil {
					t.Error(err)
				}
				_ = store.Close()
			})
		}
		wg.Wait()
		if found := quarantined(t, dir); len(found) != 0 {
			t.Fatalf("set aside %d times", len(found))
		}
	}
}
