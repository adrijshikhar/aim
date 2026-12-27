package share

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/aim-cli/aim/internal/logger"
)

const (
	// firstByteTimeout is how long a new connection may stay silent before it is dropped.
	firstByteTimeout = 5 * time.Second

	// tlsHandshakeRecord is the first byte of every TLS connection. No HTTP request can start with it.
	tlsHandshakeRecord = 0x16

	nodeCertificateLifetime = 10 * 365 * 24 * time.Hour

	upgradeRequiredMessage = "this aim node sends credentials only over an encrypted connection, " +
		"which your version of aim does not use; run 'aim update' on this machine and try again"
)

// refusePlainRemote answers 426 and returns true if r asks for credentials over
// plain HTTP from another machine. Plain HTTP stays allowed on loopback, where
// nobody else can read it.
func refusePlainRemote(w http.ResponseWriter, r *http.Request) bool {
	if r.TLS != nil || isLocalhost(r) {
		return false
	}
	w.Header().Set("Connection", "Upgrade")
	w.Header().Set("Upgrade", "TLS/1.3")
	http.Error(w, upgradeRequiredMessage, http.StatusUpgradeRequired)
	return true
}

// tlsConfig serves a self-signed certificate made from the node's Ed25519 key.
// Peers check that key against the one they pinned, not the certificate's names or dates.
func (s *Server) tlsConfig() *tls.Config {
	cert := &nodeCertificate{currentKey: s.PrivateKey}
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: cert.get,
		// A resumed session would keep vouching for the previous key after SetKeypair.
		SessionTicketsDisabled: true,
	}
}

// nodeCertificate holds the certificate for the current key and rebuilds it when the key changes.
type nodeCertificate struct {
	currentKey func() ed25519.PrivateKey

	mu   sync.Mutex
	cert *tls.Certificate
	key  ed25519.PrivateKey
}

func (n *nodeCertificate) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	key := n.currentKey()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cert != nil && n.key.Equal(key) {
		return n.cert, nil
	}
	cert, err := selfSignedCertificate(key)
	if err != nil {
		return nil, fmt.Errorf("build node certificate: %w", err)
	}
	n.cert, n.key = cert, key
	return cert, nil
}

func selfSignedCertificate(key ed25519.PrivateKey) (*tls.Certificate, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("node has no valid identity key")
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "aim share node"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(nodeCertificateLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// errorLog keeps failed TLS handshakes out of the terminal: anyone who can
// connect can cause them. Everything else net/http reports goes where it did before.
func (s *Server) errorLog() *log.Logger {
	return log.New(handshakeFilter{}, "", 0)
}

type handshakeFilter struct{}

func (handshakeFilter) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte("http: TLS handshake error")) {
		logger.Debug("[share] %s", bytes.TrimSpace(p))
	} else {
		log.Print(string(p))
	}
	return len(p), nil
}

// dualListener lets one port take TLS and plain HTTP. It waits for the first
// byte of each connection in that connection's own goroutine, so a client that
// sends nothing holds up nobody, and hands the connection on once it knows the
// protocol. TLS connections come out as *tls.Conn, which is what makes net/http
// run the handshake and set Request.TLS.
type dualListener struct {
	net.Listener
	tlsConfig *tls.Config
	timeout   time.Duration

	accepted chan acceptResult
	done     chan struct{}
	workers  sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	closeErr error
	silent   map[net.Conn]struct{} // connections whose first byte has not arrived
}

type acceptResult struct {
	conn net.Conn
	err  error
}

func newDualListener(ln net.Listener, cfg *tls.Config, timeout time.Duration) *dualListener {
	l := &dualListener{
		Listener:  ln,
		tlsConfig: cfg,
		timeout:   timeout,
		accepted:  make(chan acceptResult),
		done:      make(chan struct{}),
		silent:    make(map[net.Conn]struct{}),
	}
	l.workers.Go(l.acceptLoop)
	return l
}

func (l *dualListener) Accept() (net.Conn, error) {
	select {
	case res := <-l.accepted:
		return res.conn, res.err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close stops accepting, drops the connections that are still silent, and
// returns once every goroutine of the listener has ended.
func (l *dualListener) Close() error {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		close(l.done)
		l.closeErr = l.Listener.Close()
		for conn := range l.silent {
			_ = conn.Close()
		}
	}
	err := l.closeErr
	l.mu.Unlock()
	l.workers.Wait()
	return err
}

func (l *dualListener) acceptLoop() {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			// The http.Server decides whether to retry or stop, and it waits between
			// retries. Handing over the error blocks this loop for as long.
			if !l.deliver(acceptResult{err: err}) {
				return
			}
			continue
		}
		if !l.trackSilent(conn) {
			_ = conn.Close()
			return
		}
		l.workers.Go(func() { l.identify(conn) })
	}
}

func (l *dualListener) deliver(res acceptResult) bool {
	select {
	case l.accepted <- res:
		return true
	case <-l.done:
		return false
	}
}

func (l *dualListener) trackSilent(conn net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.silent[conn] = struct{}{}
	return true
}

func (l *dualListener) identify(raw net.Conn) {
	conn, err := l.detectProtocol(raw)
	l.mu.Lock()
	delete(l.silent, raw)
	l.mu.Unlock()
	if err != nil || !l.deliver(acceptResult{conn: conn}) {
		_ = raw.Close()
	}
}

func (l *dualListener) detectProtocol(raw net.Conn) (net.Conn, error) {
	if err := raw.SetReadDeadline(time.Now().Add(l.timeout)); err != nil {
		return nil, err
	}
	first := make([]byte, 1)
	if _, err := io.ReadFull(raw, first); err != nil {
		return nil, err
	}
	if err := raw.SetReadDeadline(time.Time{}); err != nil {
		return nil, err
	}
	conn := &replayConn{Conn: raw, unread: first}
	if first[0] == tlsHandshakeRecord {
		return tls.Server(conn, l.tlsConfig), nil
	}
	return conn, nil
}

// replayConn gives back the bytes read while detecting the protocol before reading on.
type replayConn struct {
	net.Conn
	unread []byte
}

func (c *replayConn) Read(p []byte) (int, error) {
	if len(c.unread) > 0 {
		n := copy(p, c.unread)
		c.unread = c.unread[n:]
		return n, nil
	}
	return c.Conn.Read(p)
}

// CloseWrite keeps net/http's half-close working, which lets a client read an
// error answer to a request the server did not read to the end.
func (c *replayConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}
