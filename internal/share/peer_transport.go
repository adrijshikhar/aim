package share

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// Reasons to refuse a peer. Trying another address or another protocol does not
// cure any of them; see IsPeerTrustError.
var (
	ErrPeerNotPinned   = errors.New("no pinned identity key for peer")
	ErrPeerKeyMismatch = errors.New("peer identity key does not match the pinned key")
	ErrPeerPlainOnly   = errors.New("peer does not support encrypted sharing")
	ErrPeerAmbiguous   = errors.New("several peers with different identity keys match")
)

// peerTrustError carries the message for the user and the reason for the code.
type peerTrustError struct {
	reason  error
	message string
}

func (e *peerTrustError) Error() string { return e.message }
func (e *peerTrustError) Unwrap() error { return e.reason }

// IsPeerTrustError reports whether err means that the peer was refused for its
// identity or version, not that it could not be reached. Callers must show such
// an error and must not retry under another name, which would hide it.
func IsPeerTrustError(err error) bool {
	_, ok := errors.AsType[*peerTrustError](err)
	return ok
}

// PeerSource supplies the known peers and their pinned keys. *ShareStore is one.
type PeerSource interface {
	GetPeers() []PeerInfo
}

// PeersIn reads the peers saved in aimDir, for callers that hold no ShareStore.
// It sees later changes, and it does not open the share database.
func PeersIn(aimDir string) PeerSource {
	return peerFile(filepath.Join(aimDir, "peers.json"))
}

type peerFile string

func (f peerFile) GetPeers() []PeerInfo { return readPeers(string(f)) }

type peerList []PeerInfo

func (l peerList) GetPeers() []PeerInfo { return l }

// PeersNow returns the peers of source as they are now. Looking a peer up and connecting to it must see the same list,
// and so must every poll for a lease: a changed entry would send the request ID, which is enough to collect the
// credentials, to another machine.
func PeersNow(source PeerSource) PeerSource { return peerList(source.GetPeers()) }

// pinnedPeer finds the peer that target names and that has a pinned key.
func pinnedPeer(source PeerSource, target string) (PeerInfo, error) {
	name := peerName(target)
	var known []PeerInfo
	if source != nil {
		known = source.GetPeers()
	}
	// A peer may be saved with its port, so the name as given is tried before the bare host.
	for _, id := range []string{name, extractAddrHost(name)} {
		var match PeerInfo
		for _, p := range matchingPeers(known, id) {
			if len(p.PublicKey) != ed25519.PublicKeySize {
				continue
			}
			if len(match.PublicKey) > 0 && !match.PublicKey.Equal(p.PublicKey) {
				return PeerInfo{}, &peerTrustError{ErrPeerAmbiguous, fmt.Sprintf(
					"%s matches several known peers with different identity keys, so aim cannot tell which one to trust; "+
						"see 'aim share peer list', remove the outdated one with 'aim share peer rm <ip-or-host>' and try again", name)}
			}
			match = p
		}
		if len(match.PublicKey) > 0 {
			return match, nil
		}
	}
	return PeerInfo{}, &peerTrustError{ErrPeerNotPinned, fmt.Sprintf(
		"no identity key is saved for %s, so aim cannot verify who answers and sent nothing; "+
			"run 'aim share peer add %s' first and compare the key fingerprint with your teammate", name, ShellWord(name))}
}

// isSaved reports whether target names a saved peer, with a key or without.
func isSaved(source PeerSource, target string) bool {
	if source == nil {
		return false
	}
	known, name := source.GetPeers(), peerName(target)
	return len(matchingPeers(known, name)) > 0 || len(matchingPeers(known, extractAddrHost(name))) > 0
}

// peerName is target as the user knows it: without the scheme and path of a URL.
func peerName(target string) string {
	if u, err := url.Parse(target); err == nil && u.Host != "" {
		return u.Host
	}
	return target
}

func keyMismatchError(name string, peer PeerInfo, presented ed25519.PublicKey) error {
	shown := KeyFingerprint(presented)
	if shown == "" {
		shown = "a key of another type"
	}
	return &peerTrustError{ErrPeerKeyMismatch, fmt.Sprintf(
		"SECURITY WARNING: possible interception. The machine answering as %s has the wrong identity key, so the request was not sent. "+
			"Expected %s but got %s. Ask your teammate for their fingerprint in person or by phone. "+
			"Only if they confirm that their key changed, run 'aim share peer rm %s' and then 'aim share peer add %s'",
		name, KeyFingerprint(peer.PublicKey), shown, ShellWord(peer.label()), ShellWord(name))}
}

func plainOnlyError(name string) error {
	return &peerTrustError{ErrPeerPlainOnly, fmt.Sprintf(
		"%s runs an older version of aim that cannot encrypt shared credentials, so the request was not sent; "+
			"ask your teammate to run 'aim update' and restart 'aim share serve' or 'aim web', then try again", name)}
}

// pinnedTLSConfig accepts exactly one server: the one that holds peer's pinned key.
func pinnedTLSConfig(name string, peer PeerInfo) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		// Nodes sign their own certificates, so there is no authority to verify against, and peers are
		// named by addresses that change. InsecureSkipVerify turns off only those two checks. The
		// handshake still makes the server prove that it holds the private key of its certificate, and
		// VerifyConnection demands that this is the pinned key. Without VerifyConnection this
		// configuration would trust anybody.
		InsecureSkipVerify: true, //nolint:gosec // G402: VerifyConnection below checks the pinned key
		VerifyConnection: func(state tls.ConnectionState) error {
			var presented ed25519.PublicKey
			if len(state.PeerCertificates) > 0 {
				presented, _ = state.PeerCertificates[0].PublicKey.(ed25519.PublicKey)
			}
			if len(peer.PublicKey) != ed25519.PublicKeySize || !peer.PublicKey.Equal(presented) {
				return keyMismatchError(name, peer, presented)
			}
			return nil
		},
	}
}

// sendPinned sends a request to a peer. A peer with a saved key gets it over TLS pinned to that key, or not at all:
// answers can hold credentials, a request ID is enough to collect them, and a forged lease status would end a lease.
// Plain HTTP is left for this machine's own loopback, and only while no saved peer goes by that address.
func (c *Client) sendPinned(ctx context.Context, target, method, path string, body []byte) (*http.Response, error) {
	base, err := url.Parse(c.resolveBaseURL(target))
	if err != nil {
		return nil, fmt.Errorf("invalid peer address: %w", err)
	}
	peer, err := pinnedPeer(c.peers, target)
	if errors.Is(err, ErrPeerNotPinned) && base.Scheme == "http" && isLoopbackHost(base.Hostname()) && !isSaved(c.peers, target) {
		return c.send(ctx, base, nil, method, path, body)
	}
	if err != nil {
		return nil, err
	}
	return c.send(ctx, secured(base), pinnedTLSConfig(peerName(target), peer), method, path, body)
}

// send makes one request to base: over TLS as tlsConfig says, or without one to this machine alone.
func (c *Client) send(ctx context.Context, base *url.URL, tlsConfig *tls.Config, method, path string, body []byte) (*http.Response, error) {
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }, // after the TLS handshake
	})
	dial := c.dialContext
	if tlsConfig == nil {
		dial = loopbackOnly(dial)
	}
	req, err := http.NewRequestWithContext(ctx, method, base.String()+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{
		Timeout: clientTimeout,
		// Peers never redirect. Following one could lead to plain HTTP or to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		// No Proxy: a teammate is reached directly, and the lender needs to see the borrower's own address.
		// No keep-alive: a Client serves one command or web request, and an idle connection would outlive it.
		Transport: &http.Transport{
			DialContext:       dial,
			TLSClientConfig:   tlsConfig,
			DisableKeepAlives: true,
		},
	}
	resp, err := client.Do(req)
	if err == nil {
		return resp, nil
	}
	// The trust error is the message for the user; net/http would wrap it in the URL it tried.
	if trustErr, ok := errors.AsType[*peerTrustError](err); ok {
		return nil, trustErr
	}
	// An HTTP answer to a TLS handshake is the one sure sign of a version without TLS.
	if errors.Is(err, http.ErrSchemeMismatch) {
		return nil, plainOnlyError(base.Host)
	}
	// The URL that net/http puts in front of the cause can hold a request ID.
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = urlErr.Err
	}
	return nil, &unreachableError{host: base.Host, cause: err, connected: connected.Load()}
}

// secured returns base with https, on the same port.
func secured(base *url.URL) *url.URL {
	u := *base
	if u.Scheme == "http" && u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "80")
	}
	u.Scheme = "https"
	return &u
}

type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// loopbackOnly refuses connections that leave this machine: the name localhost can be made to lead elsewhere.
func loopbackOnly(dial dialFunc) dialFunc {
	if dial == nil {
		dial = new(net.Dialer).DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if remote, _, err := net.SplitHostPort(conn.RemoteAddr().String()); err != nil || !isLoopbackHost(remote) {
			_ = conn.Close()
			return nil, fmt.Errorf("%s does not lead to this machine", addr)
		}
		return conn, nil
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
