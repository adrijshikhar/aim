package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log"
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

	"github.com/aim-cli/aim/internal/agents"
	"github.com/aim-cli/aim/internal/profile"
	"github.com/aim-cli/aim/internal/share"
	"github.com/charmbracelet/lipgloss"
)

type countingListener struct {
	net.Listener
	accepted atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

// startLender serves a real share node that lends profile "work" on loopback.
func startLender(t *testing.T) (*share.Server, *countingListener) {
	t.Helper()
	dir := t.TempDir()
	store := share.NewStore(dir)
	t.Cleanup(func() { _ = store.Close() })
	srv := share.NewServer(store, filepath.Join(dir, "profiles"), "lender-node", 0)
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	counting := &countingListener{Listener: ln}
	go func() { _ = srv.Serve(counting) }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv, counting
}

// startTLSLender serves handler as the machine that holds key and returns its address.
func startTLSLender(t *testing.T, key ed25519.PrivateKey, handler http.HandlerFunc) string {
	t.Helper()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(handler)
	ts.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts.Listener.Addr().String()
}

func pinPeer(t *testing.T, store *share.ShareStore, address string, key ed25519.PublicKey) {
	t.Helper()
	if err := store.SavePeer(share.PeerInfo{ID: "alice", HostName: "alice", VPNIP: address, PublicKey: key}); err != nil {
		t.Fatal(err)
	}
}

func wrongKey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func runShare(ctx context.Context, pm *profile.ProfileManager, args ...string) (string, error) {
	cmd := newShareCmd(agents.NewRegistry(), pm)
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	return buf.String(), err
}

func assertOneShortLine(t *testing.T, output, want string) {
	t.Helper()
	for line := range strings.Lines(output) {
		if strings.Contains(line, want) {
			if width := lipgloss.Width(strings.TrimRight(line, "\n")); width > 80 {
				t.Errorf("line is %d columns wide, want it to fit 80: %q", width, line)
			}
			return
		}
	}
	t.Errorf("output lacks a line with %q:\n%s", want, output)
}

func TestSharePeerAdd_PrintsTheKeyItPinned(t *testing.T) {
	tempDir, pm, store := setupIsolatedNode(t, "borrower")
	t.Setenv("AIM_HOME", tempDir)
	srv, ln := startLender(t)

	out, err := runShare(t.Context(), pm, "peer", "add", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	peers := store.GetPeers()
	if len(peers) != 1 || !peers[0].PublicKey.Equal(srv.PublicKey()) {
		t.Fatalf("pinned peers = %+v", peers)
	}
	assertOneShortLine(t, out, share.KeyFingerprint(srv.PublicKey()))
	assertOneShortLine(t, out, "Compare it with what 'aim share status' shows")
	assertOneShortLine(t, out, "aim share peer rm "+ln.Addr().String())

	if _, err := runShare(t.Context(), pm, "peer", "rm", ln.Addr().String()); err != nil || len(store.GetPeers()) != 0 {
		t.Errorf("the advised command left %+v, %v", store.GetPeers(), err)
	}
}

func TestSharePeerAdd_WarnsWhenPeerSendsNoKey(t *testing.T) {
	tempDir, pm, _ := setupIsolatedNode(t, "borrower")
	t.Setenv("AIM_HOME", tempDir)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"node_id":"old-node","hostname":"old-node","vpn_ip":"10.8.0.4"}`))
	}))
	defer ts.Close()
	out, err := runShare(t.Context(), pm, "peer", "add", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "sent no identity key") || strings.Contains(out, "SHA256:") {
		t.Errorf("unexpected output: %s", out)
	}
}

func TestShareStatus_PrintsOwnFingerprint(t *testing.T) {
	tempDir, pm, _ := setupIsolatedNode(t, "lender")
	t.Setenv("AIM_HOME", tempDir)
	out, err := runShare(t.Context(), pm, "status")
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := share.EnsureNodeKeypair(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	assertOneShortLine(t, out, share.KeyFingerprint(key))
}

// The lease of a peer that was named by IP is checked at that IP, although its profile name has no dots.
func TestRun_LeaseCheckWarnsAboutAWrongKeyAndStarts(t *testing.T) {
	tempDir, pm, store := setupIsolatedNode(t, "borrower")
	t.Setenv("AIM_HOME", tempDir)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // G306: a test program
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	_, ln := startLender(t)
	pinPeer(t, store, "10.8.0.5", wrongKey(t))

	const name = "10-8-0-5:work"
	dir := filepath.Join(pm.ProfilesRoot(), name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta, err := json.Marshal(share.LeaseMeta{
		LeaseID: "ls-1", SourcePeer: "10.8.0.5", SourceProfile: "work", Agent: "codex",
		GrantedAt: time.Now(), LastVerifiedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".aim-lease.json"), meta, 0o600); err != nil {
		t.Fatal(err)
	}

	leaseMu.Lock()
	oldClient := newShareClient
	newShareClient = func(port int, peers share.PeerSource) *share.Client {
		c := share.NewClient(port, peers)
		c.SetBaseURLOverride("https://" + ln.Addr().String())
		return c
	}
	leaseMu.Unlock()
	t.Cleanup(func() {
		leaseMu.Lock()
		newShareClient = oldClient
		leaseMu.Unlock()
	})

	var code int
	_, stderr := captureOutput(t, func() {
		code = executeRunWithOptions(t.Context(), defaultRegistry(), pm, RunOptions{AgentName: "codex", ProfileName: name})
	})
	if code != 0 {
		t.Errorf("exit %d, stderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "Lease check with 10.8.0.5 failed") || !strings.Contains(stderr, "possible interception") {
		t.Errorf("stderr lacks the warning: %s", stderr)
	}
	if share.NewLeaseManager(pm.ProfilesRoot()).IsLeaseExpired(name) {
		t.Error("whoever intercepts the check could end the lease")
	}
}

func TestShareServe_PrintsOwnFingerprint(t *testing.T) {
	tempDir, pm, _ := setupIsolatedNode(t, "lender")
	t.Setenv("AIM_HOME", tempDir)
	key, _, err := share.EnsureNodeKeypair(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	out, err := runShare(ctx, pm, "serve", "--port", "0")
	if err != nil {
		t.Fatal(err)
	}
	assertOneShortLine(t, out, share.KeyFingerprint(key))
}

func TestShareRequest_UnknownPeerNamesTheCommand(t *testing.T) {
	tempDir, pm, _ := setupIsolatedNode(t, "borrower")
	t.Setenv("AIM_HOME", tempDir)
	for _, args := range [][]string{{"request", "10.255.255.1", "work"}, {"request", "bobs-mac", "work"}, {"renew", "bobs-mac:work"}} {
		_, err := runShare(t.Context(), pm, args...)
		if !errors.Is(err, share.ErrPeerNotPinned) {
			t.Fatalf("%v: error = %v, want ErrPeerNotPinned", args, err)
		}
		want := "'aim share peer add " + strings.TrimSuffix(args[1], ":work") + "'"
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%v: message lacks %s: %v", args, want, err)
		}
	}
}

func TestShareRequest_WrongKeyIsReportedOnceAsInterception(t *testing.T) {
	tempDir, pm, store := setupIsolatedNode(t, "borrower")
	t.Setenv("AIM_HOME", tempDir)
	_, ln := startLender(t)
	pinPeer(t, store, ln.Addr().String(), wrongKey(t))

	_, err := runShare(t.Context(), pm, "request", "https://"+ln.Addr().String(), "work")
	if !errors.Is(err, share.ErrPeerKeyMismatch) || !strings.Contains(err.Error(), "possible interception") {
		t.Fatalf("error = %v, want an interception warning", err)
	}
	if got := ln.accepted.Load(); got != 1 {
		t.Errorf("connected %d times, want one attempt without retries", got)
	}
}

func TestRun_WrongLenderKeyIsReportedAsInterception(t *testing.T) {
	tempDir, pm, store := setupIsolatedNode(t, "borrower")
	t.Setenv("AIM_HOME", tempDir)
	pinPeer(t, store, "10.8.0.5", wrongKey(t))

	// captureOutput swaps os.Stderr, so the impostor must not log there from another goroutine.
	impostor := httptest.NewUnstartedServer(http.NotFoundHandler())
	impostor.Config.ErrorLog = log.New(io.Discard, "", 0)
	impostor.StartTLS()
	t.Cleanup(impostor.Close)

	leaseMu.Lock()
	oldClient := newShareClient
	newShareClient = func(port int, peers share.PeerSource) *share.Client {
		c := share.NewClient(port, peers)
		c.SetBaseURLOverride("https://" + impostor.Listener.Addr().String())
		return c
	}
	leaseMu.Unlock()
	t.Cleanup(func() {
		leaseMu.Lock()
		newShareClient = oldClient
		leaseMu.Unlock()
	})

	var code int
	_, stderr := captureOutput(t, func() {
		code = executeRunWithOptions(t.Context(), defaultRegistry(), pm, RunOptions{AgentName: "codex", ProfileName: "alice:work"})
	})
	if code == 0 || !strings.Contains(stderr, "possible interception") {
		t.Fatalf("exit %d, stderr: %s", code, stderr)
	}
}

func TestIsFatalPollError_TrustErrors(t *testing.T) {
	_, err := share.NewClient(4319, nil).PollLease(t.Context(), "10.255.255.1", "req_1")
	if !isFatalPollError(err) {
		t.Errorf("polling would go on for two minutes after %v", err)
	}
}
