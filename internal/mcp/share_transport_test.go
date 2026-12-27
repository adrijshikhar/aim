package mcp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/share"
)

// leasedNode writes a lease that profile "alice:work" borrowed from peer and pins key for it.
func leasedNode(t *testing.T, peer, address string, key ed25519.PublicKey) *ShareMCPServer {
	t.Helper()
	dir := t.TempDir()
	profDir := filepath.Join(dir, "profiles", "alice:work")
	if err := os.MkdirAll(profDir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta, err := json.Marshal(share.LeaseMeta{LeaseID: "ls_old", SourcePeer: peer, SourceProfile: "work", Agent: "claude", ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profDir, ".aim-lease.json"), meta, 0o600); err != nil {
		t.Fatal(err)
	}
	store := share.NewStore(dir)
	defer func() { _ = store.Close() }()
	if key != nil {
		if err := store.SavePeer(share.PeerInfo{ID: "alice", VPNIP: address, PublicKey: key}); err != nil {
			t.Fatal(err)
		}
	}
	return NewShareMCPServer(dir, filepath.Join(dir, "profiles"), "alice:work")
}

func startLender(t *testing.T, autoApprove bool) (*share.Server, string) {
	t.Helper()
	dir := t.TempDir()
	credDir := filepath.Join(dir, "profiles", "work", ".claude")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"fake-credential-for-tests"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := share.NewStore(dir)
	t.Cleanup(func() { _ = store.Close() })
	if err := store.SetGlobalMode("request"); err != nil {
		t.Fatal(err)
	}
	if autoApprove {
		if err := store.SetGlobalMode("auto"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EnableProfile("work", "claude", autoApprove, 4*time.Hour); err != nil {
		t.Fatal(err)
	}
	srv := share.NewServer(store, filepath.Join(dir, "profiles"), "alice", 0)
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv, ln.Addr().String()
}

func callRenew(t *testing.T, s *ShareMCPServer) string {
	t.Helper()
	out := new(bytes.Buffer)
	msg := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"aim_request_lease","arguments":{"hours":2}}}`
	if err := s.HandleMessage(t.Context(), []byte(msg), out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestShareMCPServer_RenewUsesPinnedKeys(t *testing.T) {
	if out := callRenew(t, leasedNode(t, "10.255.255.1", "", nil)); !strings.Contains(out, "aim share peer add 10.255.255.1") {
		t.Errorf("unpinned peer: %s", out)
	}

	_, addr := startLender(t, true)
	wrong, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if out := callRenew(t, leasedNode(t, "https://"+addr, addr, wrong)); !strings.Contains(out, "possible interception") {
		t.Errorf("wrong key: %s", out)
	}
}

func TestShareMCPServer_RenewOverTLSInstallsTheLease(t *testing.T) {
	lender, addr := startLender(t, true)
	s := leasedNode(t, "alice", "10.8.0.5", lender.PublicKey())
	client := share.NewClient(4319, share.PeersIn(s.getAimDir()))
	client.SetBaseURLOverride("https://" + addr)
	s.SetClient(client)
	if out := callRenew(t, s); !strings.Contains(out, "Successfully renewed lease") {
		t.Fatalf("renewal over pinned TLS: %s", out)
	}
	if _, err := os.Stat(filepath.Join(s.getProfilesDir(), "alice:work", ".claude", ".credentials.json")); err != nil {
		t.Errorf("credentials not installed: %v", err)
	}
}

func TestShareMCPServer_PollStopsOnWrongKey(t *testing.T) {
	lender, addr := startLender(t, false)
	s := leasedNode(t, "alice", "10.8.0.5", lender.PublicKey())
	client := share.NewClient(4319, share.PeersIn(s.getAimDir()))
	client.SetBaseURLOverride("https://" + addr)
	s.SetClient(client)

	// Another machine takes over the address while the borrower waits for approval.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Go(func() {
		for len(lender.GetPendingRequests()) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
		lender.SetKeypair(pub, priv)
	})
	began := time.Now()
	out := callRenew(t, s)
	if !strings.Contains(out, "possible interception") || time.Since(began) > 30*time.Second {
		t.Fatalf("after %v: %s", time.Since(began), out)
	}
}
