package share

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// remoteIP stands in for a teammate's VPN address; dials to it are redirected to a local listener.
const remoteIP = "10.8.19.251"

type fixedPeers []PeerInfo

func (p fixedPeers) GetPeers() []PeerInfo { return p }

func pinned(key ed25519.PublicKey) fixedPeers {
	return fixedPeers{{ID: "alice-node", HostName: "alice-mac.local", VPNIP: remoteIP, PublicKey: key}}
}

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

// clientTo returns a client whose every dial lands on addr, and the addresses it asked for.
func clientTo(peers PeerSource, addr string) (*Client, *[]string) {
	dialed := &[]string{}
	c := NewClient(4319, peers)
	c.dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		*dialed = append(*dialed, address)
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	return c, dialed
}

type peerCall struct {
	name string
	do   func(ctx context.Context, c *Client, target string) error
}

func peerCalls() []peerCall {
	return []peerCall{
		{"request", func(ctx context.Context, c *Client, target string) error {
			_, err := c.RequestLease(ctx, target, "work", "claude", 2)
			return err
		}},
		{"poll", func(ctx context.Context, c *Client, target string) error {
			_, err := c.PollLease(ctx, target, "req_1")
			return err
		}},
		{"cancel", func(ctx context.Context, c *Client, target string) error {
			return c.CancelLeaseRequest(ctx, target, "req_1")
		}},
		{"status", func(ctx context.Context, c *Client, target string) error {
			_, err := c.CheckLeaseStatus(ctx, target, "ls_1")
			return err
		}},
	}
}

func encodedSecret() string { return base64.StdEncoding.EncodeToString([]byte(fakeSecret)) }

func assertPayloadReceived(t *testing.T, resp *LeaseResponse, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if resp.Payload == nil || resp.Payload.Files[".claude/.credentials.json"] != encodedSecret() {
		t.Fatalf("the borrower did not receive the payload: %+v", resp)
	}
}

func assertUnreadable(t *testing.T, tap *wireTap, secrets ...string) {
	t.Helper()
	raw := tap.bytes()
	if len(raw) == 0 {
		t.Fatal("nothing was recorded")
	}
	for _, secret := range append(secrets, encodedSecret(), "fake-credential", "payload") {
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("%q is readable on the wire (%d bytes recorded)", secret, len(raw))
		}
	}
}

func TestClient_PayloadNeverOnTheWire(t *testing.T) {
	t.Run("control: the tap sees a plain payload", func(t *testing.T) {
		srv, _ := newLenderNode(t, true)
		tap := &wireTap{Listener: listenLoopback(t)}
		addr, _ := serveNode(t, srv, tap)
		resp, err := NewClient(4319, nil).RequestLease(t.Context(), addr, "work", "claude", 2)
		assertPayloadReceived(t, resp, err)
		if !bytes.Contains(tap.bytes(), []byte(encodedSecret())) {
			t.Fatal("the tap recorded no payload, so the other subtests prove nothing")
		}
	})

	t.Run("auto-approved request", func(t *testing.T) {
		srv, _ := newLenderNode(t, true)
		tap := &wireTap{Listener: listenLoopback(t)}
		addr, _ := serveNode(t, srv, tap)
		c, _ := clientTo(pinned(srv.PublicKey()), addr)
		resp, err := c.RequestLease(t.Context(), remoteIP, "work", "claude", 2)
		assertPayloadReceived(t, resp, err)
		assertUnreadable(t, tap)
	})

	t.Run("poll after approval", func(t *testing.T) {
		srv, _ := newLenderNode(t, false)
		tap := &wireTap{Listener: listenLoopback(t)}
		addr, _ := serveNode(t, srv, tap)
		c, _ := clientTo(pinned(srv.PublicKey()), addr)
		pending, err := c.RequestLease(t.Context(), remoteIP, "work", "claude", 2)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := srv.ApproveRequest(pending.RequestID); err != nil {
			t.Fatal(err)
		}
		resp, err := c.PollLease(t.Context(), remoteIP, pending.RequestID)
		assertPayloadReceived(t, resp, err)
		assertUnreadable(t, tap, pending.RequestID)
	})
}

func TestClient_WrongKeyIsRefusedWithoutFallback(t *testing.T) {
	srv, store := newLenderNode(t, true)
	addr, _ := serveNode(t, srv, listenLoopback(t))
	other, _ := newKey(t)

	for _, call := range peerCalls() {
		for _, target := range []string{remoteIP, "http://" + remoteIP + ":4319", "alice-mac.local"} {
			t.Run(call.name+" "+target, func(t *testing.T) {
				c, dialed := clientTo(pinned(other), addr)
				err := call.do(t.Context(), c, target)
				if !errors.Is(err, ErrPeerKeyMismatch) || !IsPeerTrustError(err) {
					t.Fatalf("error = %v, want ErrPeerKeyMismatch", err)
				}
				for _, want := range []string{"possible interception", KeyFingerprint(other), KeyFingerprint(srv.PublicKey()), "aim share peer rm " + remoteIP, "aim share peer add"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("message lacks %q: %v", want, err)
					}
				}
				if len(*dialed) != 1 {
					t.Errorf("dialed %v, want one attempt and no fallback", *dialed)
				}
			})
		}
	}
	if leases := store.GetGrantedLeases(); len(leases) != 0 {
		t.Fatalf("a refused peer still handled the request: %+v", leases)
	}
}

// startTLSPeer runs handler behind cert and counts the requests that reach it.
func startTLSPeer(t *testing.T, cert tls.Certificate, handler http.HandlerFunc) (string, *atomic.Int32) {
	t.Helper()
	hits := &atomic.Int32{}
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handler(w, r)
	}))
	ts.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	ts.Config.ErrorLog = log.New(io.Discard, "", 0)
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts.Listener.Addr().String(), hits
}

func certificateFor(t *testing.T, pub ed25519.PublicKey, signer ed25519.PrivateKey) tls.Certificate {
	t.Helper()
	// Naming the pinned key in the certificate needs no private key when another key signs it.
	signerPub, ok := signer.Public().(ed25519.PublicKey)
	if !ok {
		t.Fatal("unexpected signer key type")
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	parent := &x509.Certificate{SerialNumber: big.NewInt(2), PublicKey: signerPub}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: signer}
}

// The pinned public key is no secret. An attacker who copies it into a certificate must still fail,
// because the TLS handshake demands a signature by the matching private key.
func TestClient_CopiedPublicKeyIsNotEnough(t *testing.T) {
	alicePub, alicePriv := newKey(t)
	_, malloryPriv := newKey(t)
	accept := func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }

	addr, hits := startTLSPeer(t, certificateFor(t, alicePub, alicePriv), accept)
	c, _ := clientTo(pinned(alicePub), addr)
	if _, err := c.CheckLeaseStatus(t.Context(), remoteIP, "ls_1"); err != nil || hits.Load() != 1 {
		t.Fatalf("control: the real key holder was refused: %v", err)
	}

	addr, hits = startTLSPeer(t, certificateFor(t, alicePub, malloryPriv), accept)
	for _, call := range peerCalls() {
		t.Run(call.name, func(t *testing.T) {
			c, dialed := clientTo(pinned(alicePub), addr)
			if err := call.do(t.Context(), c, remoteIP); err == nil {
				t.Fatal("accepted a peer that cannot prove it holds the pinned key")
			}
			if len(*dialed) != 1 || hits.Load() != 0 {
				t.Errorf("dialed %v with %d requests handled, want one refused attempt", *dialed, hits.Load())
			}
		})
	}
}

func TestClient_NonEd25519CertificateIsAMismatch(t *testing.T) {
	ts := httptest.NewUnstartedServer(http.NotFoundHandler())
	ts.Config.ErrorLog = log.New(io.Discard, "", 0)
	ts.StartTLS() // httptest's own certificate carries an RSA key
	defer ts.Close()
	key, _ := newKey(t)
	c, _ := clientTo(pinned(key), ts.Listener.Addr().String())
	if _, err := c.RequestLease(t.Context(), remoteIP, "work", "claude", 2); !errors.Is(err, ErrPeerKeyMismatch) {
		t.Fatalf("error = %v, want ErrPeerKeyMismatch", err)
	}
}

func TestClient_NoPinnedKeyMeansNoConnection(t *testing.T) {
	key, _ := newKey(t)
	sources := map[string]PeerSource{
		"no source":        nil,
		"no peers":         fixedPeers{},
		"peer without key": fixedPeers{{ID: "alice-node", VPNIP: remoteIP}},
		"truncated key":    fixedPeers{{ID: "alice-node", VPNIP: remoteIP, PublicKey: key[:16]}},
		"another peer":     fixedPeers{{ID: "carol", HostName: "carol", VPNIP: "10.8.0.9", PublicKey: key}},
	}
	for name, source := range sources {
		for _, call := range peerCalls() {
			for _, target := range []string{remoteIP, "http://" + remoteIP + ":4319", "https://" + remoteIP + ":4319"} {
				t.Run(name+" "+call.name+" "+target, func(t *testing.T) {
					c, dialed := clientTo(source, "127.0.0.1:1")
					err := call.do(t.Context(), c, target)
					if !errors.Is(err, ErrPeerNotPinned) || !IsPeerTrustError(err) {
						t.Fatalf("error = %v, want ErrPeerNotPinned", err)
					}
					if !strings.Contains(err.Error(), "aim share peer add "+remoteIP) {
						t.Errorf("message does not name the command to run: %v", err)
					}
					if len(*dialed) != 0 {
						t.Errorf("dialed %v before checking the key", *dialed)
					}
				})
			}
		}
	}
}

func TestClient_AmbiguousPinIsRefused(t *testing.T) {
	a, _ := newKey(t)
	b, _ := newKey(t)
	c, dialed := clientTo(fixedPeers{
		{ID: "old-laptop", VPNIP: remoteIP, PublicKey: a},
		{ID: "new-laptop", VPNIP: remoteIP, PublicKey: b},
	}, "127.0.0.1:1")
	_, err := c.RequestLease(t.Context(), remoteIP, "work", "claude", 2)
	if !errors.Is(err, ErrPeerAmbiguous) || !strings.Contains(err.Error(), "aim share peer rm") {
		t.Fatalf("error = %v, want ErrPeerAmbiguous", err)
	}
	if len(*dialed) != 0 {
		t.Errorf("dialed %v", *dialed)
	}
}

// startOldPeer runs what an older aim is on the network: a plain HTTP server.
func startOldPeer(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	hits := &atomic.Int32{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.HasPrefix(r.URL.Path, "/api/share/lease/status") {
			_, _ = io.WriteString(w, `{"lease_id":"ls_1","active":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"approved"}`)
	}))
	t.Cleanup(ts.Close)
	return ts.Listener.Addr().String(), hits
}

func TestClient_OldPlainPeer_NeverGetsACredentialRequest(t *testing.T) {
	key, _ := newKey(t)
	addr, hits := startOldPeer(t)
	for _, call := range peerCalls() {
		// The ClientHello is random, so one success would not show that detection is reliable.
		for range 100 {
			c, dialed := clientTo(pinned(key), addr)
			err := call.do(t.Context(), c, remoteIP)
			if !errors.Is(err, ErrPeerPlainOnly) || !IsPeerTrustError(err) {
				t.Fatalf("%s: error = %v, want ErrPeerPlainOnly", call.name, err)
			}
			if !strings.Contains(err.Error(), "aim update") || strings.Contains(err.Error(), "interception") {
				t.Fatalf("%s: message must be about an old version: %v", call.name, err)
			}
			if hits.Load() != 0 || len(*dialed) != 1 {
				t.Fatalf("%s: hits=%d dialed=%v, want no plain request", call.name, hits.Load(), *dialed)
			}
		}
	}
}

func TestClient_ExplicitHTTPSNeverFallsBack(t *testing.T) {
	key, _ := newKey(t)
	addr, hits := startOldPeer(t)
	c, _ := clientTo(pinned(key), addr)
	if _, err := c.CheckLeaseStatus(t.Context(), "https://"+remoteIP+":4319", "ls_1"); !errors.Is(err, ErrPeerPlainOnly) || hits.Load() != 0 {
		t.Fatalf("err=%v hits=%d, want ErrPeerPlainOnly and no plain request", err, hits.Load())
	}
}

// Only an HTTP answer to the TLS handshake proves an old version. A broken connection proves nothing.
func TestClient_BrokenConnectionIsNotAnOldPeer(t *testing.T) {
	key, _ := newKey(t)
	ln := listenLoopback(t)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Read(make([]byte, 1))
			_ = conn.Close()
		}
	}()
	for _, call := range peerCalls() {
		c, dialed := clientTo(pinned(key), ln.Addr().String())
		err := call.do(t.Context(), c, remoteIP)
		if err == nil || IsPeerTrustError(err) {
			t.Errorf("%s: error = %v, want a plain network error", call.name, err)
		}
		if len(*dialed) != 1 {
			t.Errorf("%s: dialed %v, want no fallback", call.name, *dialed)
		}
	}
}

func TestClient_StatusUsesTLSWhenPeerSpeaksIt(t *testing.T) {
	srv, _ := newLenderNode(t, true)
	tap := &wireTap{Listener: listenLoopback(t)}
	addr, _ := serveNode(t, srv, tap)
	c, _ := clientTo(pinned(srv.PublicKey()), addr)
	if _, err := c.CheckLeaseStatus(t.Context(), remoteIP, "ls_visible"); err != nil {
		t.Fatal(err)
	}
	if err := c.CancelLeaseRequest(t.Context(), remoteIP, "req_visible"); err != nil {
		t.Fatal(err)
	}
	if raw := tap.bytes(); len(raw) == 0 || bytes.Contains(raw, []byte("_visible")) {
		t.Fatal("status or cancel went over plain HTTP although the peer speaks TLS")
	}
}

func TestClient_DialsTheAddressTheUserNamed(t *testing.T) {
	srv, _ := newLenderNode(t, true)
	addr, _ := serveNode(t, srv, listenLoopback(t))
	for target, want := range map[string]string{
		remoteIP:                          remoteIP + ":4319",
		remoteIP + ":8080":                remoteIP + ":8080",
		"http://" + remoteIP + ":8080/":   remoteIP + ":8080",
		"https://" + remoteIP + ":8080":   remoteIP + ":8080",
		"http://" + remoteIP:              remoteIP + ":80", // upgraded in place, not moved to 443
		"alice-mac":                       "alice-mac:4319",
		"ALICE-MAC.local":                 "ALICE-MAC.local:4319",
		"alice-node":                      "alice-node:4319",
		"http://alice-mac.local:4319":     "alice-mac.local:4319",
		"http://user@" + remoteIP + ":81": remoteIP + ":81",
	} {
		c, dialed := clientTo(pinned(srv.PublicKey()), addr)
		if _, err := c.RequestLease(t.Context(), target, "work", "claude", 2); err != nil {
			t.Errorf("%s: %v", target, err)
			continue
		}
		if len(*dialed) != 1 || (*dialed)[0] != want {
			t.Errorf("%s: dialed %v, want %s", target, *dialed, want)
		}
	}
}

func TestClient_RedirectsAreNotFollowed(t *testing.T) {
	pub, priv := newKey(t)
	for _, location := range []string{"http://" + remoteIP + ":4319/x", "https://10.9.9.9:4319/x", "/x"} {
		addr, hits := startTLSPeer(t, certificateFor(t, pub, priv), func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, location, http.StatusTemporaryRedirect)
		})
		for _, call := range peerCalls() {
			hits.Store(0)
			c, dialed := clientTo(pinned(pub), addr)
			if err := call.do(t.Context(), c, remoteIP); err == nil {
				t.Errorf("%s: redirect to %s accepted as an answer", call.name, location)
			}
			if len(*dialed) != 1 || hits.Load() != 1 {
				t.Errorf("%s: redirect to %s followed: dialed %v, %d requests", call.name, location, *dialed, hits.Load())
			}
		}
	}
}

func TestPeersIn_ReadsTheStoresPeers(t *testing.T) {
	dir := t.TempDir()
	if got := PeersIn(dir).GetPeers(); len(got) != 0 {
		t.Fatalf("peers before any was added: %+v", got)
	}
	key, _ := newKey(t)
	store := NewStore(dir)
	defer func() { _ = store.Close() }()
	if err := store.SavePeer(PeerInfo{ID: "alice-node", VPNIP: remoteIP, PublicKey: key}); err != nil {
		t.Fatal(err)
	}
	got := PeersIn(dir).GetPeers()
	if len(got) != 1 || !got[0].PublicKey.Equal(key) {
		t.Fatalf("PeersIn = %+v, want the saved peer", got)
	}
}

func TestKeyFingerprint(t *testing.T) {
	// SHA-256 of 32 zero bytes, base64 without padding, as ssh-keygen prints fingerprints.
	const want = "SHA256:Zmh6rfhivXdsj8GLjp+OIAiXFIVu4jOzkCpZHQ1fKSU"
	if got := KeyFingerprint(make(ed25519.PublicKey, ed25519.PublicKeySize)); got != want {
		t.Errorf("KeyFingerprint = %q, want %q", got, want)
	}
	if got := KeyFingerprint(nil); got != "" {
		t.Errorf("fingerprint of no key = %q, want none", got)
	}
}

// A peer that calls itself localhost, or was saved with a loopback address, is still the holder of its key.
func TestClient_SavedLoopbackPeerNeedsItsKey(t *testing.T) {
	key, _ := newKey(t)
	addr, hits := startOldPeer(t)
	for _, target := range []string{addr, "http://" + addr} {
		for _, call := range peerCalls() {
			err := call.do(t.Context(), NewClient(4319, fixedPeers{{ID: "alice", HostName: "alice", VPNIP: addr, PublicKey: key}}), target)
			if !errors.Is(err, ErrPeerPlainOnly) || hits.Load() != 0 {
				t.Fatalf("%s to %s: error = %v, %d plain requests", call.name, target, err, hits.Load())
			}
		}
	}
}

// The lender may have granted the lease before the connection broke. Asking at the next address would get a second one.
func TestClient_LostAnswerIsNotAskedForAgain(t *testing.T) {
	pub, priv := newKey(t)
	addr, hits := startTLSPeer(t, certificateFor(t, pub, priv), func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})
	peers := pinned(pub)
	c, _ := clientTo(peers, addr)
	_, _, err := AskPeer(t.Context(), peers, "alice-node", time.Second, func(ctx context.Context, address string) (*LeaseResponse, error) {
		return c.RequestLease(ctx, address, "work", "claude", 2)
	})
	if err == nil || !strings.Contains(err.Error(), "may have been received") || hits.Load() != 1 {
		t.Errorf("error = %v after %d requests, want one request and a hint", err, hits.Load())
	}

	hits.Store(0)
	_, _, err = AskPeer(t.Context(), peers, "alice-node", time.Second, func(ctx context.Context, address string) (*LeaseStatusResponse, error) {
		return c.CheckLeaseStatus(ctx, address, "ls_1")
	})
	if err == nil || hits.Load() < 2 {
		t.Errorf("error = %v after %d checks: a status check has no effect and may be repeated", err, hits.Load())
	}
}

func TestClient_ReleaseLease(t *testing.T) {
	pub, priv := newKey(t)
	for status, want := range map[int]error{http.StatusOK: nil, http.StatusServiceUnavailable: errUnavailable} {
		addr, _ := startTLSPeer(t, certificateFor(t, pub, priv), func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		c, _ := clientTo(pinned(pub), addr)
		if err := c.ReleaseLease(t.Context(), remoteIP, "ls_1", "bob"); !errors.Is(err, want) {
			t.Errorf("%d: error = %v, want %v", status, err, want)
		}
	}
	addr, _ := startTLSPeer(t, certificateFor(t, pub, priv), func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	c, _ := clientTo(pinned(pub), addr)
	if err := c.ReleaseLease(t.Context(), remoteIP, "ls_1", "bob"); err == nil || errors.Is(err, errUnavailable) {
		t.Errorf("a refusal: error = %v", err)
	}
}

// Plain HTTP is for this machine alone, and a saved peer is never this machine by its name only.
func TestClient_PlainHTTPStaysOnThisMachine(t *testing.T) {
	var asked atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"active":true}`))
	}))
	t.Cleanup(ts.Close)
	addr := ts.Listener.Addr().String()

	keyless := fixedPeers{{ID: "alice", HostName: "alice", VPNIP: "127.0.0.1"}}
	if _, err := NewClient(4319, keyless).CheckLeaseStatus(t.Context(), addr, "ls_1"); !errors.Is(err, ErrPeerNotPinned) {
		t.Errorf("a saved peer without a key: error = %v", err)
	}
	c, _ := clientTo(nil, addr)
	inner := c.dialContext
	c.dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := inner(ctx, network, address)
		return awayConn{conn}, err
	}
	if _, err := c.CheckLeaseStatus(t.Context(), "localhost", "ls_1"); err == nil || !strings.Contains(err.Error(), "does not lead to this machine") {
		t.Errorf("localhost that leads elsewhere: error = %v", err)
	}
	if got := asked.Load(); got != 0 {
		t.Errorf("%d requests left in the clear", got)
	}
	if _, err := NewClient(4319, nil).CheckLeaseStatus(t.Context(), addr, "ls_1"); err != nil || asked.Load() != 1 {
		t.Errorf("this machine: %v after %d requests", err, asked.Load())
	}
}

// awayConn is a connection that ends on another machine.
type awayConn struct{ net.Conn }

func (awayConn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.ParseIP(remoteIP), Port: 4319} }
