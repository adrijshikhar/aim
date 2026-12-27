package share

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeSecret = `{"claudeAiOauth":{"accessToken":"fake-credential-for-tests"}}` //nolint:gosec // G101: not a credential

// newLenderNode builds a share server that lends profile "work" holding fakeSecret.
func newLenderNode(t *testing.T, autoApprove bool) (*Server, *ShareStore) {
	t.Helper()
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	t.Cleanup(func() { _ = store.Close() })
	profilesDir := filepath.Join(aimDir, "profiles")
	credDir := filepath.Join(profilesDir, "work", ".claude")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, ".credentials.json"), []byte(fakeSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	mode := "request"
	if autoApprove {
		mode = "auto"
	}
	if err := store.SetGlobalMode(mode); err != nil {
		t.Fatal(err)
	}
	if err := store.EnableProfile("work", "claude", autoApprove, 4*time.Hour); err != nil {
		t.Fatal(err)
	}
	return NewServer(store, profilesDir, "lender-node", 0), store
}

func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// serveNode runs srv on ln and returns its address and the channel Serve reports to.
func serveNode(t *testing.T, srv *Server, ln net.Listener) (string, <-chan error) {
	t.Helper()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String(), served
}

func dialRaw(t *testing.T, addr string) net.Conn {
	t.Helper()
	var d net.Dialer
	conn, err := d.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// untrustingTLS accepts any certificate, for tests that look at the server side only.
func untrustingTLS() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true} //nolint:gosec // G402: the test inspects the certificate itself
}

func getOver(t *testing.T, client *http.Client, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func testHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: untrustingTLS()}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 3 * time.Second}
}

// wireTap records every byte a listener's connections carry, in both directions.
type wireTap struct {
	net.Listener
	mu  sync.Mutex
	raw bytes.Buffer
}

func (w *wireTap) Accept() (net.Conn, error) {
	conn, err := w.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &tappedConn{Conn: conn, tap: w}, nil
}

func (w *wireTap) record(p []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.raw.Write(p)
}

func (w *wireTap) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Clone(w.raw.Bytes())
}

type tappedConn struct {
	net.Conn
	tap *wireTap
}

func (c *tappedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.tap.record(p[:n])
	return n, err
}

func (c *tappedConn) Write(p []byte) (int, error) {
	c.tap.record(p)
	return c.Conn.Write(p)
}

// remoteListener makes every connection look as if it came from addr.
type remoteListener struct {
	net.Listener
	addr net.Addr
}

func (l remoteListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return remoteConn{Conn: conn, addr: l.addr}, nil
}

type remoteConn struct {
	net.Conn
	addr net.Addr
}

func (c remoteConn) RemoteAddr() net.Addr { return c.addr }

func TestServe_BothProtocolsOnOnePort(t *testing.T) {
	srv, _ := newLenderNode(t, true)
	type seen struct {
		TLS    bool
		Remote string
	}
	srv.mux.HandleFunc("/test/seen", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(seen{TLS: r.TLS != nil, Remote: r.RemoteAddr})
	})
	addr, _ := serveNode(t, srv, listenLoopback(t))

	for _, tc := range []struct {
		scheme  string
		wantTLS bool
	}{{"http", false}, {"https", true}, {"http", false}} {
		var local string
		client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
			TLSClientConfig:   untrustingTLS(),
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				var d net.Dialer
				conn, err := d.DialContext(ctx, network, address)
				if err == nil {
					local = conn.LocalAddr().String()
				}
				return conn, err
			},
		}}
		status, body := getOver(t, client, tc.scheme+"://"+addr+"/test/seen")
		if status != http.StatusOK {
			t.Fatalf("%s: status %d: %s", tc.scheme, status, body)
		}
		var got seen
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		if got.TLS != tc.wantTLS {
			t.Errorf("%s: r.TLS set = %v, want %v", tc.scheme, got.TLS, tc.wantTLS)
		}
		if got.Remote != local {
			t.Errorf("%s: r.RemoteAddr = %q, want the client's own address %q", tc.scheme, got.Remote, local)
		}
	}
}

func TestServe_RefusesTLSBelow13(t *testing.T) {
	srv, _ := newLenderNode(t, true)
	addr, _ := serveNode(t, srv, listenLoopback(t))
	cfg := untrustingTLS()
	cfg.MaxVersion = tls.VersionTLS12 //nolint:gosec // G402: the server must refuse it
	if err := tls.Client(dialRaw(t, addr), cfg).HandshakeContext(t.Context()); err == nil {
		t.Fatal("TLS 1.2 handshake succeeded, want TLS 1.3 as the minimum")
	}
}

func presentedKey(t *testing.T, addr string, cfg *tls.Config) ed25519.PublicKey {
	t.Helper()
	conn := tls.Client(dialRaw(t, addr), cfg)
	if err := conn.HandshakeContext(t.Context()); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	// Reading an answer also delivers any session ticket the server sent.
	if _, err := io.WriteString(conn, "GET /api/share/ping HTTP/1.0\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(conn); err != nil {
		t.Fatal(err)
	}
	key, ok := conn.ConnectionState().PeerCertificates[0].PublicKey.(ed25519.PublicKey)
	if !ok {
		t.Fatalf("certificate key is %T, want ed25519", conn.ConnectionState().PeerCertificates[0].PublicKey)
	}
	return key
}

func TestServe_CertificateFollowsSetKeypair(t *testing.T) {
	srv, _ := newLenderNode(t, true)
	addr, _ := serveNode(t, srv, listenLoopback(t))
	cfg := untrustingTLS()
	cfg.ServerName = "lender-node"
	cfg.ClientSessionCache = tls.NewLRUClientSessionCache(4) // a resumed session must not outlive the key

	if got := presentedKey(t, addr, cfg); !got.Equal(srv.PublicKey()) {
		t.Fatal("certificate key differs from the node key")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetKeypair(pub, priv)
	if got := presentedKey(t, addr, cfg); !got.Equal(pub) {
		t.Fatal("certificate still carries the old key after SetKeypair")
	}
}

func TestServe_SilentConnectionsBlockNobody(t *testing.T) {
	srv, _ := newLenderNode(t, true)
	addr, _ := serveNode(t, srv, listenLoopback(t))
	for range 25 {
		dialRaw(t, addr)
	}
	halfHandshake := dialRaw(t, addr)
	if _, err := halfHandshake.Write([]byte{tlsHandshakeRecord}); err != nil {
		t.Fatal(err)
	}

	client := testHTTPClient(t)
	client.Timeout = 2 * time.Second // well under the time a silent connection is allowed
	for _, scheme := range []string{"http", "https"} {
		if status, body := getOver(t, client, scheme+"://"+addr+"/api/share/ping"); status != http.StatusOK {
			t.Errorf("%s ping behind silent connections: %d %s", scheme, status, body)
		}
	}
}

func TestDualListener_DropsSilentConnections(t *testing.T) {
	srv, _ := newLenderNode(t, true)
	ln := newDualListener(listenLoopback(t), srv.tlsConfig(), 50*time.Millisecond)
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 50 * time.Millisecond, ErrorLog: srv.errorLog()}
	go func() { _ = hs.Serve(ln) }()
	t.Cleanup(func() { _ = hs.Close() })

	for name, first := range map[string][]byte{
		"sends nothing":              nil,
		"stops after the first byte": {tlsHandshakeRecord},
		"stops in the request line":  []byte("GE"),
	} {
		t.Run(name, func(t *testing.T) {
			conn := dialRaw(t, ln.Addr().String())
			if _, err := conn.Write(first); err != nil {
				t.Fatal(err)
			}
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			_, err := io.Copy(io.Discard, conn)
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				t.Fatal("the server kept the connection open")
			}
		})
	}
}

func waitForNoShareGoroutines(t *testing.T) {
	t.Helper()
	var stacks string
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		buf := make([]byte, 1<<20)
		stacks = string(buf[:runtime.Stack(buf, true)])
		if !strings.Contains(stacks, "share.(*dualListener)") && !strings.Contains(stacks, "net/http.(*conn).serve") {
			return
		}
	}
	t.Fatalf("goroutines left behind:\n%s", stacks)
}

func TestServe_StoppingEndsEverything(t *testing.T) {
	for name, stop := range map[string]func(context.Context, *Server) error{
		"Shutdown": func(ctx context.Context, s *Server) error { return s.Shutdown(ctx) },
		"Close":    func(_ context.Context, s *Server) error { return s.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := newLenderNode(t, true)
			addr, served := serveNode(t, srv, listenLoopback(t))

			silent := []net.Conn{dialRaw(t, addr), dialRaw(t, addr), dialRaw(t, addr)}
			client := testHTTPClient(t) // leaves one idle keep-alive connection of each kind
			getOver(t, client, "http://"+addr+"/api/share/ping")
			getOver(t, client, "https://"+addr+"/api/share/ping")

			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			began := time.Now()
			if err := stop(ctx, srv); err != nil {
				t.Fatalf("stop: %v", err)
			}
			if took := time.Since(began); took > firstByteTimeout/2 {
				t.Errorf("stopping took %v: it waited for silent connections instead of closing them", took)
			}
			select {
			case err := <-served:
				if !errors.Is(err, http.ErrServerClosed) {
					t.Errorf("Serve returned %v, want http.ErrServerClosed", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Serve did not return")
			}
			for _, conn := range silent {
				_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
				if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
					t.Errorf("silent connection still open after stop (err=%v)", err)
				}
			}
			waitForNoShareGoroutines(t)
		})
	}
}

func TestServe_AfterCloseDoesNotStart(t *testing.T) {
	srv, _ := newLenderNode(t, true)
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	ln := listenLoopback(t)
	_, served := serveNode(t, srv, ln)
	select {
	case err := <-served:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve returned %v, want http.ErrServerClosed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve started on a closed server")
	}
	if err := ln.Close(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("the listener was still open: %v", err)
	}
}

// storeFootprint is everything a lease request could leave behind.
func storeFootprint(t *testing.T, srv *Server, store *ShareStore) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"granted": store.GetGrantedLeases(),
		"pending": srv.GetPendingRequests(),
		"audit":   store.GetAuditLogs(100),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func nonLoopbackAddresses() []string {
	return []string{"10.8.0.2:5000", "192.168.1.9:5000", "100.64.0.7:5000", "[fd7a:115c:a1e0::1]:5000", "[fe80::1%en0]:5000", "203.0.113.4:5000"}
}

// assertUpgradeRequired sends a plain HTTP request that claims to come from remote.
func assertUpgradeRequired(t *testing.T, srv *Server, remote, method, path, body string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.RemoteAddr = remote
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusUpgradeRequired {
		t.Fatalf("status = %d, want 426: %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "aim update") {
		t.Errorf("message does not say how to update aim: %q", w.Body)
	}
	if w.Header().Get("Upgrade") == "" {
		t.Error("a 426 answer must name the protocol in an Upgrade header")
	}
	if strings.Contains(w.Body.String(), "payload") || strings.Contains(w.Body.String(), encodedSecret()) {
		t.Error("the refusal carries a payload")
	}
}

func TestServer_PlainRemoteLeaseRequestNeedsUpgrade(t *testing.T) {
	const body = `{"requester_id":"bob","profile_name":"work","agent":"claude","requested_hours":2}`
	for _, remote := range nonLoopbackAddresses() {
		for _, autoApprove := range []bool{true, false} {
			t.Run(remote, func(t *testing.T) {
				srv, store := newLenderNode(t, autoApprove)
				before := storeFootprint(t, srv, store)
				assertUpgradeRequired(t, srv, remote, http.MethodPost, "/api/share/request", body)
				if after := storeFootprint(t, srv, store); after != before {
					t.Errorf("the refused request left something behind:\nbefore %s\nafter  %s", before, after)
				}
			})
		}
	}
}

func TestServer_PlainRemotePollNeedsUpgrade(t *testing.T) {
	for _, remote := range nonLoopbackAddresses() {
		t.Run(remote, func(t *testing.T) {
			srv, store := newLenderNode(t, false)
			approved := submitLocalRequest(t, srv)
			if _, err := srv.ApproveRequest(approved); err != nil {
				t.Fatal(err)
			}
			const lapsed = "req_lapsed" // an accepted poll would mark it expired
			if err := store.SaveShareRequest(ShareRequestRecord{ID: lapsed, Direction: "incoming", ProfileName: "work", Status: "pending", ExpiresAt: time.Now().Add(-time.Minute)}); err != nil {
				t.Fatal(err)
			}
			before := storeFootprint(t, srv, store)
			for _, id := range []string{approved, lapsed} {
				assertUpgradeRequired(t, srv, remote, http.MethodGet, "/api/share/poll?request_id="+id, "")
			}
			if after := storeFootprint(t, srv, store); after != before {
				t.Errorf("the refused poll left something behind:\nbefore %s\nafter  %s", before, after)
			}
			if rec, err := store.GetShareRequest(lapsed); err != nil || rec.Status != "pending" {
				t.Errorf("the refused poll changed the request: %+v (err %v)", rec, err)
			}
		})
	}
}

// submitLocalRequest files a manual-approval request over plain loopback HTTP and returns its ID.
func submitLocalRequest(t *testing.T, srv *Server) string {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/share/request",
		strings.NewReader(`{"requester_id":"bob","profile_name":"work","agent":"claude","requested_hours":2}`))
	req.RemoteAddr = "127.0.0.1:5000"
	req.Host = "localhost:4319"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var resp LeaseResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.RequestID == "" {
		t.Fatalf("local plain request: %d %s (err %v)", w.Code, w.Body, err)
	}
	return resp.RequestID
}

func TestServer_PlainRemoteKeepsOtherEndpoints(t *testing.T) {
	srv, _ := newLenderNode(t, true)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/share/ping", ""},
		{http.MethodGet, "/api/share/profiles", ""},
		{http.MethodGet, "/api/share/lease/status?lease_id=ls_1", ""},
		{http.MethodPost, "/api/share/cancel", `{"request_id":"req_1"}`},
	} {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "10.8.0.2:5000"
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("%s %s from an older peer: %d %s", tc.method, tc.path, w.Code, w.Body)
		}
	}
}

// The rule must hold on a real connection too, where net/http fills in TLS and RemoteAddr.
func TestServe_RemotePeerNeedsTLSOnTheWire(t *testing.T) {
	srv, store := newLenderNode(t, true)
	ln := remoteListener{Listener: listenLoopback(t), addr: &net.TCPAddr{IP: net.IPv4(10, 8, 0, 2), Port: 5000}}
	addr, _ := serveNode(t, srv, ln)
	client := testHTTPClient(t)
	post := func(scheme string) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, scheme+"://"+addr+"/api/share/request",
			strings.NewReader(`{"requester_id":"bob","profile_name":"work","agent":"claude","requested_hours":2}`))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	if status, body := post("http"); status != http.StatusUpgradeRequired {
		t.Fatalf("plain request: %d %s, want 426", status, body)
	}
	if leases := store.GetGrantedLeases(); len(leases) != 0 {
		t.Fatalf("plain request granted a lease: %+v", leases)
	}
	if status, body := post("https"); status != http.StatusOK || !strings.Contains(body, "payload") {
		t.Fatalf("TLS request: %d %s, want an approved lease", status, body)
	}
	if leases := store.GetGrantedLeases(); len(leases) != 1 || leases[0].BorrowerIP != "10.8.0.2" {
		t.Fatalf("lease must record the real peer address: %+v", leases)
	}
}

// A borrower on an older aim must be able to read why it was refused.
func TestServe_UpgradeAnswerIsReadableByOldClient(t *testing.T) {
	srv, _ := newLenderNode(t, true)
	ln := remoteListener{Listener: listenLoopback(t), addr: &net.TCPAddr{IP: net.IPv4(10, 8, 0, 2), Port: 5000}}
	addr, _ := serveNode(t, srv, ln)
	conn := dialRaw(t, addr)
	if _, err := io.WriteString(conn, "POST /api/share/request HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUpgradeRequired || !strings.Contains(string(body), "aim update") {
		t.Fatalf("got %s: %s", resp.Status, body)
	}
}
