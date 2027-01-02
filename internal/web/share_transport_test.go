package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/share"
)

func closedLoopbackAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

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
	// In this order: a cancelled request is not polled any more.
	for _, call := range []struct {
		name   string
		handle http.HandlerFunc
	}{{"poll", srv.handlePollShareRequest}, {"cancel", srv.handleCancelShareRequest}} {
		w := httptest.NewRecorder()
		call.handle(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", strings.NewReader(`{"request_id":"`+reqID+`"}`)))
		if !strings.Contains(w.Body.String(), "possible interception") {
			t.Errorf("%s: got %d: %s", call.name, w.Code, w.Body)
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
	peer := share.PeerInfo{ID: "bob", HostName: lenderURL, VPNIP: otherURL, PublicKey: lender.PublicKey(), Addresses: []string{closedLoopbackAddr(t)}}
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
			peer := share.PeerInfo{ID: "alice", HostName: "alice.invalid", VPNIP: tt.address, PublicKey: lender.PublicKey(), Addresses: []string{closedLoopbackAddr(t)}}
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

// serveNode runs an aim node on loopback and returns it, its store and its address.
func serveNode(t *testing.T, nodeID string) (*share.Server, *share.ShareStore, string) {
	t.Helper()
	dir := t.TempDir()
	store := share.NewStore(dir)
	t.Cleanup(func() { _ = store.Close() })
	node := share.NewServer(store, filepath.Join(dir, "profiles"), nodeID, 0)
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = node.Serve(ln) }()
	t.Cleanup(func() { _ = node.Close() })
	return node, store, ln.Addr().String()
}

func newPeerKey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// Two peers can go by the same name. The request goes to the one the user selected.
func TestHandleRequestShareLease_GoesToTheSelectedPeer(t *testing.T) {
	selected, selectedStore, address := serveNode(t, "bob")
	if err := selectedStore.SetGlobalMode("request"); err != nil {
		t.Fatal(err)
	}
	if err := selectedStore.EnableProfile("work", "claude", false, time.Hour); err != nil {
		t.Fatal(err)
	}
	srv, store := newTestShareWebServer(t)
	for _, p := range []share.PeerInfo{
		{ID: "eve", HostName: "eve.invalid", VPNIP: "eve.invalid", PublicKey: newPeerKey(t), Addresses: []string{"bobs-mac"}},
		{ID: "bob", HostName: "bobs-mac", VPNIP: address, PublicKey: selected.PublicKey()},
	} {
		if err := store.SavePeer(p); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	srv.handleRequestShareLease(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/share/request",
		strings.NewReader(`{"peer":"bobs-mac","public_key":"`+hex.EncodeToString(selected.PublicKey())+`","profile":"work","agent":"claude","hours":2}`)))
	if w.Code != http.StatusOK || len(selected.GetPendingRequests()) != 1 {
		t.Errorf("got %d: %s, with %d requests at the selected peer", w.Code, w.Body, len(selected.GetPendingRequests()))
	}

	// The peer was replaced after the user selected it.
	w = httptest.NewRecorder()
	srv.handleRequestShareLease(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/share/request",
		strings.NewReader(`{"peer":"bobs-mac","public_key":"`+hex.EncodeToString(newPeerKey(t))+`","profile":"work","agent":"claude","hours":2}`)))
	if w.Code != http.StatusConflict {
		t.Errorf("got %d: %s, want a conflict", w.Code, w.Body)
	}
}

// The address that took the request can belong to another machine when the user asks how it went.
func TestHandlePollShareRequest_AsksThePeerAndNotItsOldAddress(t *testing.T) {
	_, impostorStore, oldAddress := serveNode(t, "eve")
	lender, lenderStore, address := serveNode(t, "alice")
	srv, store := newTestShareWebServer(t)
	if err := store.SavePeer(share.PeerInfo{ID: "alice", HostName: "alice", VPNIP: address, PublicKey: lender.PublicKey()}); err != nil {
		t.Fatal(err)
	}
	rec := share.ShareRequestRecord{ID: "req-1", PeerID: "alice", PeerIP: oldAddress, ProfileName: "work", Agent: "codex", RequestedHours: 2, Status: "pending", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	outgoing, atLender, atImpostor := rec, rec, rec
	outgoing.Direction, atLender.Direction, atImpostor.Direction = "outgoing", "incoming", "incoming"
	atImpostor.Status, atImpostor.ErrorMessage = "denied", "eve says no"
	for s, r := range map[*share.ShareStore]share.ShareRequestRecord{store: outgoing, lenderStore: atLender, impostorStore: atImpostor} {
		if err := s.SaveShareRequest(r); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	srv.handlePollShareRequest(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/share/request/poll", strings.NewReader(`{"request_id":"req-1"}`)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"pending"`) {
		t.Errorf("got %d: %s, want alice's answer", w.Code, w.Body)
	}
}

// Whoever is saved under the lender's name by now must not learn the request ID: it is enough to collect the login.
func TestPendingRequest_StaysWithTheLenderItWentTo(t *testing.T) {
	impostor, impostorStore, address := serveNode(t, "alice")
	srv, store := newTestShareWebServer(t)
	if err := store.SavePeer(share.PeerInfo{ID: "alice", HostName: "alice", VPNIP: address, PublicKey: impostor.PublicKey()}); err != nil {
		t.Fatal(err)
	}
	rec := share.ShareRequestRecord{ID: "req-1", Direction: "outgoing", PeerID: "alice", ProfileName: "work", Agent: "codex", Status: "pending", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), LenderKey: newPeerKey(t)}
	incoming := rec
	incoming.Direction = "incoming"
	if err := errors.Join(store.SaveShareRequest(rec), impostorStore.SaveShareRequest(incoming)); err != nil {
		t.Fatal(err)
	}
	const body = `{"request_id":"req-1"}`
	w := httptest.NewRecorder()
	srv.handlePollShareRequest(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/share/request/poll", strings.NewReader(body)))
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "another identity key") {
		t.Errorf("poll: got %d: %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	srv.handleCancelShareRequest(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/share/request/cancel", strings.NewReader(body)))
	if got, err := impostorStore.GetShareRequest("req-1"); err != nil || got.Status != "pending" || !strings.Contains(w.Body.String(), "another identity key") {
		t.Errorf("cancel reached the other machine: %+v, %v, %s", got, err, w.Body)
	}
}

// A granted lease ends when its borrower says so. A machine that took over the address knows nothing of the lease.
func TestRefreshGrantedLeases_AsksOnlyTheBorrower(t *testing.T) {
	node, _, address := serveNode(t, "node")
	reachable := func(id string) share.PeerInfo {
		return share.PeerInfo{ID: id, HostName: id, VPNIP: address, PublicKey: node.PublicKey()}
	}
	elsewhere := func(id string) share.PeerInfo {
		return share.PeerInfo{ID: id, HostName: id, VPNIP: id + ".invalid", PublicKey: newPeerKey(t)}
	}
	for _, tt := range []struct {
		name, borrowerIP string
		peers            []share.PeerInfo
		age              time.Duration
		autoApproved     bool
		wantEnded        bool
	}{
		{"the borrower gave it back", address, []share.PeerInfo{reachable("bob"), elsewhere("eve")}, time.Hour, false, true},
		{"another saved peer has the address", address, []share.PeerInfo{elsewhere("bob"), reachable("eve")}, time.Hour, false, false},
		{"an unknown machine called itself like a saved peer", "10.255.255.1", []share.PeerInfo{reachable("bob")}, time.Hour, false, false},
		{"the borrower has not collected it yet", address, []share.PeerInfo{reachable("bob")}, 5 * time.Minute, false, false},
		{"the borrower got it with the answer", address, []share.PeerInfo{reachable("bob")}, 5 * time.Minute, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, store := newTestShareWebServer(t)
			for _, p := range tt.peers {
				if err := store.SavePeer(p); err != nil {
					t.Fatal(err)
				}
			}
			granted := []share.GrantedLease{{LeaseID: "ls-1", BorrowerID: "bob", BorrowerIP: tt.borrowerIP, GrantedAt: time.Now().Add(-tt.age), AutoApproved: tt.autoApproved, ExpiresAt: time.Now().Add(time.Hour)}}
			refreshGrantedLeases(t.Context(), store, granted, time.Now())
			if granted[0].Revoked != tt.wantEnded {
				t.Errorf("ended = %v, want %v", granted[0].Revoked, tt.wantEnded)
			}
		})
	}
}

// Many unreachable peers must not keep the dashboard waiting past the server's write timeout.
func TestCheckLeases_StopsWithTheContextAndLimitsItself(t *testing.T) {
	var running, most, done atomic.Int32
	checkLeases(t.Context(), 40, func(int) {
		now := running.Add(1)
		for {
			old := most.Load()
			if now <= old || most.CompareAndSwap(old, now) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		running.Add(-1)
		done.Add(1)
	})
	if done.Load() != 40 || most.Load() > maxLeaseChecks {
		t.Errorf("%d checks done, %d at once, want 40 and at most %d", done.Load(), most.Load(), maxLeaseChecks)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done.Store(0)
	start := time.Now()
	checkLeases(ctx, 1000, func(int) { <-ctx.Done(); done.Add(1) })
	if took := time.Since(start); took > 5*time.Second || done.Load() > maxLeaseChecks {
		t.Errorf("%d checks took %v after the deadline", done.Load(), took)
	}
}

// The lease can be renewed while the dashboard asks about the old one, whose end must not take the new login.
func TestCollectActiveLeases_ARenewedLeaseStays(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	_, store := newTestShareWebServer(t)
	dir := filepath.Join(config.BaseDir(), "profiles", "alice:work")
	write := func(leaseID string) {
		data, err := json.Marshal(share.LeaseMeta{LeaseID: leaseID, SourcePeer: "alice", ExpiresAt: time.Now().Add(time.Hour)})
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, ".aim-lease.json"), data, 0o600)
		}
		if err != nil {
			t.Error(err)
		}
	}
	login := filepath.Join(dir, ".codex", "auth.json")
	if err := os.MkdirAll(filepath.Dir(login), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(login, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	write("ls-old")

	lender := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		write("ls-new")
		_, _ = w.Write([]byte(`{"revoked":true}`))
	}))
	lender.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}}
	lender.StartTLS()
	t.Cleanup(lender.Close)
	if err := store.SavePeer(share.PeerInfo{ID: "alice", HostName: "alice", VPNIP: lender.Listener.Addr().String(), PublicKey: pub}); err != nil {
		t.Fatal(err)
	}

	leases := collectActiveLeases(t.Context(), store, true, time.Now())
	if len(leases) != 1 || leases[0].meta.LeaseID != "ls-new" || leases[0].IsRevoked {
		t.Errorf("leases = %+v, want the renewed one", leases)
	}
	if _, err := os.Stat(login); err != nil {
		t.Errorf("the login of the renewed lease is gone: %v", err)
	}
}
