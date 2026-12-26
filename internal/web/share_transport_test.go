package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/share"
)

func requestLease(t *testing.T, srv *Server, peer string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	srv.handleRequestShareLease(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/share/request",
		strings.NewReader(`{"peer":"`+peer+`","profile":"work","agent":"claude","hours":2}`)))
	return w
}

func TestHandleRequestShareLease_UnpinnedPeerNamesTheCommand(t *testing.T) {
	srv, _ := newTestShareWebServer(t)
	w := requestLease(t, srv, "10.255.255.1")
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "aim share peer add 10.255.255.1") {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
}

func TestHandleShare_WrongPeerKeyReadsAsInterception(t *testing.T) {
	srv, store := newTestShareWebServer(t)

	lenderDir := t.TempDir()
	lenderStore := share.NewStore(lenderDir)
	t.Cleanup(func() { _ = lenderStore.Close() })
	lender := share.NewServer(lenderStore, lenderDir, "alice", 0)
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = lender.Serve(ln) }()
	t.Cleanup(func() { _ = lender.Close() })

	wrong, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// The hostname would be the fallback address. Trying it would replace the warning with a lookup error.
	if err := store.SavePeer(share.PeerInfo{ID: "alice", HostName: "alice.invalid", VPNIP: ln.Addr().String(), PublicKey: wrong}); err != nil {
		t.Fatal(err)
	}
	target := "https://" + ln.Addr().String()

	if w := requestLease(t, srv, target); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "possible interception") {
		t.Errorf("request: got %d: %s", w.Code, w.Body)
	}

	const reqID = "req_poll_mismatch"
	if err := store.SaveShareRequest(share.ShareRequestRecord{
		ID: reqID, Direction: "outgoing", PeerID: "alice", PeerIP: target,
		ProfileName: "work", Agent: "claude", Status: "pending", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	for name, handle := range map[string]http.HandlerFunc{"poll": srv.handlePollShareRequest, "cancel": srv.handleCancelShareRequest} {
		w := httptest.NewRecorder()
		handle(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", strings.NewReader(`{"request_id":"`+reqID+`"}`)))
		if !strings.Contains(w.Body.String(), "possible interception") {
			t.Errorf("%s: got %d: %s", name, w.Code, w.Body)
		}
	}
}

// A saved IP can belong to another aim node by now. The host name then still leads to the right one.
func TestHandleRequestShareLease_StaleAddressFallsBackToTheHostName(t *testing.T) {
	serve := func(nodeID string) (*share.Server, string) {
		dir := t.TempDir()
		store := share.NewStore(dir)
		t.Cleanup(func() { _ = store.Close() })
		if err := store.SetGlobalMode("request"); err != nil {
			t.Fatal(err)
		}
		if err := store.EnableProfile("work", "claude", false, time.Hour); err != nil {
			t.Fatal(err)
		}
		node := share.NewServer(store, dir, nodeID, 0)
		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = node.Serve(ln) }()
		t.Cleanup(func() { _ = node.Close() })
		return node, "https://" + ln.Addr().String()
	}
	lender, lenderURL := serve("bob")
	_, otherURL := serve("carol")

	srv, store := newTestShareWebServer(t)
	peer := share.PeerInfo{ID: "bob", HostName: lenderURL, VPNIP: otherURL, PublicKey: lender.PublicKey(), Addresses: []string{"127.0.0.1"}}
	if err := store.SavePeer(peer); err != nil {
		t.Fatal(err)
	}
	if w := requestLease(t, srv, "bob"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "pending") {
		t.Errorf("got %d: %s, want a pending request at the right lender", w.Code, w.Body)
	}

	peer.HostName = "bob.invalid"
	if err := store.SavePeer(peer); err != nil {
		t.Fatal(err)
	}
	if w := requestLease(t, srv, "bob"); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "possible interception") {
		t.Errorf("got %d: %s, want the warning about the wrong key", w.Code, w.Body)
	}
}

// The dashboard checks borrowed leases when the user refreshes it. Only the lender's own word may end one.
func TestHandleRefreshShareStatus_OnlyTheLenderEndsALease(t *testing.T) {
	impostor := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"lease_id":"ls-1","revoked":true,"active":false}`))
	}))
	t.Cleanup(impostor.Close)

	lenderDir := t.TempDir()
	lenderStore := share.NewStore(lenderDir)
	t.Cleanup(func() { _ = lenderStore.Close() })
	lender := share.NewServer(lenderStore, lenderDir, "alice", 0)
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = lender.Serve(ln) }()
	t.Cleanup(func() { _ = lender.Close() })

	for _, tt := range []struct {
		name, address string
		wantEnded     bool
	}{
		{"impostor says revoked", impostor.URL, false},
		{"lender does not know the lease", "https://" + ln.Addr().String(), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, store := newTestShareWebServer(t)
			peer := share.PeerInfo{ID: "alice", HostName: "alice.invalid", VPNIP: tt.address, PublicKey: lender.PublicKey(), Addresses: []string{"127.0.0.1"}}
			if err := store.SavePeer(peer); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(config.BaseDir(), "profiles", "alice:work")
			credentials := filepath.Join(dir, ".codex", "auth.json")
			if err := os.MkdirAll(filepath.Dir(credentials), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(credentials, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			meta, err := json.Marshal(share.LeaseMeta{LeaseID: "ls-1", SourcePeer: "alice", SourceProfile: "work", Agent: "codex", GrantedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".aim-lease.json"), meta, 0o600); err != nil {
				t.Fatal(err)
			}

			w := httptest.NewRecorder()
			srv.handleRefreshShareStatus(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/share/refresh", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("got %d: %s", w.Code, w.Body)
			}
			_, err = os.Stat(credentials)
			if ended := errors.Is(err, os.ErrNotExist); ended != tt.wantEnded {
				t.Errorf("credentials removed = %v, want %v (%v)", ended, tt.wantEnded, err)
			}
		})
	}
}

func TestHandleAddSharePeer_ReturnsTheFingerprint(t *testing.T) {
	srv, _ := newTestShareWebServer(t)
	lenderDir := t.TempDir()
	lenderStore := share.NewStore(lenderDir)
	t.Cleanup(func() { _ = lenderStore.Close() })
	lender := share.NewServer(lenderStore, lenderDir, "alice", 0)
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = lender.Serve(ln) }()
	t.Cleanup(func() { _ = lender.Close() })

	w := httptest.NewRecorder()
	srv.handleAddSharePeer(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/share/peers", strings.NewReader(`{"host":"`+ln.Addr().String()+`"}`)))
	var body struct {
		HostName    string `json:"hostname"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.HostName == "" || body.Fingerprint != share.KeyFingerprint(lender.PublicKey()) {
		t.Errorf("got %d: %s (%v)", w.Code, w.Body, err)
	}
}
