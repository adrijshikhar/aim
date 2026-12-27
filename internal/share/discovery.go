package share

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/aim-cli/aim/internal/logger"
)

type DiscoveryService struct {
	store      *ShareStore
	port       int
	transport  *http.Transport
	httpClient *http.Client
}

func NewDiscovery(store *ShareStore, port int) *DiscoveryService {
	// Without a proxy or redirects, the connection leads to the very machine that was named.
	transport := &http.Transport{DisableKeepAlives: true}
	return &DiscoveryService{
		store:     store,
		port:      port,
		transport: transport,
		httpClient: &http.Client{
			Timeout:       1500 * time.Millisecond,
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

type PingResponse struct {
	NodeID         string                `json:"node_id"`
	HostName       string                `json:"hostname"`
	VPNIP          string                `json:"vpn_ip"`
	Profiles       []string              `json:"profiles"`
	SharedProfiles []SharedProfileConfig `json:"shared_profiles,omitempty"`
	PublicKey      ed25519.PublicKey     `json:"public_key,omitempty"`
}

type pingResponseWire struct {
	NodeID         string                `json:"node_id"`
	HostName       string                `json:"hostname"`
	VPNIP          string                `json:"vpn_ip"`
	Profiles       []string              `json:"profiles"`
	SharedProfiles []SharedProfileConfig `json:"shared_profiles,omitempty"`
	PublicKey      string                `json:"public_key,omitempty"`
}

func (pr PingResponse) MarshalJSON() ([]byte, error) {
	var pubKeyHex string
	if len(pr.PublicKey) > 0 {
		pubKeyHex = hex.EncodeToString(pr.PublicKey)
	}
	return json.Marshal(pingResponseWire{
		NodeID:         pr.NodeID,
		HostName:       pr.HostName,
		VPNIP:          pr.VPNIP,
		Profiles:       pr.Profiles,
		SharedProfiles: pr.SharedProfiles,
		PublicKey:      pubKeyHex,
	})
}

func (pr *PingResponse) UnmarshalJSON(data []byte) error {
	type rawPing struct {
		NodeID         string                `json:"node_id"`
		HostName       string                `json:"hostname"`
		VPNIP          string                `json:"vpn_ip"`
		Profiles       []string              `json:"profiles"`
		SharedProfiles []SharedProfileConfig `json:"shared_profiles,omitempty"`
		RawPubKey      any                   `json:"public_key,omitempty"`
	}
	var raw rawPing
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	pr.NodeID = raw.NodeID
	pr.HostName = raw.HostName
	pr.VPNIP = raw.VPNIP
	pr.Profiles = raw.Profiles
	pr.SharedProfiles = raw.SharedProfiles
	pr.PublicKey = nil

	if raw.RawPubKey != nil {
		switch v := raw.RawPubKey.(type) {
		case string:
			if b, err := hex.DecodeString(v); err == nil && len(b) == ed25519.PublicKeySize {
				pr.PublicKey = ed25519.PublicKey(b)
			} else if b, err := base64.StdEncoding.DecodeString(v); err == nil && len(b) == ed25519.PublicKeySize {
				pr.PublicKey = ed25519.PublicKey(b)
			}
		case []any:
			if len(v) == ed25519.PublicKeySize {
				b := make([]byte, len(v))
				for i, num := range v {
					if n, ok := num.(float64); ok {
						b[i] = byte(n)
					}
				}
				pr.PublicKey = ed25519.PublicKey(b)
			}
		}
	}
	return nil
}

// PingPeerWithURL asks the machine at rawURL who it is and saves it as a peer under the name in rawURL.
func (d *DiscoveryService) PingPeerWithURL(ctx context.Context, rawURL string) (*PeerInfo, error) {
	peer, err := d.ping(ctx, d.httpClient, rawURL)
	if err != nil {
		return nil, err
	}
	// Whoever names a key that is saved already could change what is shown for that peer, so it has to prove the key.
	if d.store != nil && len(peer.PublicKey) > 0 && slices.ContainsFunc(d.store.GetPeers(), func(p PeerInfo) bool { return peer.PublicKey.Equal(p.PublicKey) }) {
		proved := peer.PublicKey
		if peer, err = d.pingSaved(ctx, *peer, rawURL); err != nil {
			return nil, err
		}
		if !proved.Equal(peer.PublicKey) {
			return nil, fmt.Errorf("the machine at %s names another identity key than the one it holds, so nothing was saved", rawURL)
		}
	}
	if d.store != nil {
		saved, err := d.store.savePeer(*peer)
		if err != nil {
			return nil, fmt.Errorf("persist peer: %w", err)
		}
		return &saved, nil
	}
	return peer, nil
}

// pingSaved asks the machine at address who it is. When a key is saved for peer, only its holder can answer: a public
// key is no secret, so an answer that merely names it proves nothing.
func (d *DiscoveryService) pingSaved(ctx context.Context, peer PeerInfo, address string) (*PeerInfo, error) {
	target := d.pingURL(address)
	if len(peer.PublicKey) == 0 {
		return d.ping(ctx, d.httpClient, target)
	}
	base, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	transport := d.transport.Clone()
	transport.TLSClientConfig = pinnedTLSConfig(address, peer)
	pinned := *d.httpClient
	pinned.Transport = transport
	return d.ping(ctx, &pinned, secured(base).String())
}

// ping asks the machine at rawURL who it is and saves nothing.
func (d *DiscoveryService) ping(ctx context.Context, client *http.Client, rawURL string) (*PeerInfo, error) {
	var remoteAddr string
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { remoteAddr = info.Conn.RemoteAddr().String() },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL+"/api/share/ping", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if errors.Is(err, http.ErrSchemeMismatch) {
		return nil, plainOnlyError(req.URL.Host)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %s", resp.Status)
	}

	var pr PingResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&pr); err != nil {
		return nil, err
	}
	if err := pr.validate(); err != nil {
		return nil, err
	}
	dialed := req.URL.Hostname()
	address := dialed
	if port := req.URL.Port(); port != "" && port != strconv.Itoa(d.port) {
		address = net.JoinHostPort(dialed, port)
	}
	return &PeerInfo{
		ID:             pr.NodeID,
		HostName:       pr.HostName,
		VPNIP:          observedPeerIP(dialed, remoteAddr),
		Port:           d.port,
		LastSeen:       time.Now(),
		Profiles:       pr.Profiles,
		SharedProfiles: pr.SharedProfiles,
		PublicKey:      pr.PublicKey,
		Addresses:      []string{address},
	}, nil
}

// validate refuses names that would garble the terminal: they are printed next to the key fingerprint, and a
// control sequence there could fake or hide it.
func (pr *PingResponse) validate() error {
	names := append([]string{pr.NodeID, pr.HostName}, pr.Profiles...)
	for _, p := range pr.SharedProfiles {
		names = append(names, p.Name, p.Agent)
		names = append(names, p.Agents...)
	}
	for _, name := range names {
		if strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
			return errors.New("the peer sent a name with unprintable characters")
		}
	}
	return nil
}

// PingPeer asks target who it is and saves it as a peer under that name.
func (d *DiscoveryService) PingPeer(ctx context.Context, target string) (*PeerInfo, error) {
	return d.PingPeerWithURL(ctx, d.pingURL(target))
}

func (d *DiscoveryService) pingURL(target string) string {
	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		return target
	}
	if host, port, err := net.SplitHostPort(target); err == nil {
		return "http://" + net.JoinHostPort(host, port)
	}
	return "http://" + net.JoinHostPort(target, strconv.Itoa(d.port))
}

// RefreshPeers pings the saved peers and returns them with what they share now. It adds no peer and no key.
func (d *DiscoveryService) RefreshPeers(ctx context.Context) ([]PeerInfo, error) {
	known := d.store.GetPeers()
	if len(known) == 0 {
		return nil, nil
	}

	var wg sync.WaitGroup
	updated := make([]PeerInfo, len(known))
	for i, p := range known {
		wg.Go(func() { updated[i] = d.refresh(ctx, p) })
	}
	wg.Wait()
	return updated, nil
}

// refresh returns peer as it is now, or unchanged when no address leads to the same machine.
func (d *DiscoveryService) refresh(ctx context.Context, peer PeerInfo) PeerInfo {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var targets []string
	for _, address := range append([]string{peer.VPNIP}, peer.Addresses...) {
		if hasPort(address) && !slices.Contains(targets, address) {
			targets = append(targets, address)
		}
	}
	for _, name := range append([]string{peer.HostName, peer.VPNIP}, peer.Addresses...) {
		if host := stripPortAndZone(name); host != "" && !slices.Contains(targets, host) {
			targets = append(targets, host)
		}
	}
	if host := stripPortAndZone(peer.HostName); host != "" && !strings.Contains(host, ".") {
		targets = append(targets, host+".local")
	}

	for _, target := range targets {
		seen, err := d.pingSaved(ctx, peer, target)
		if err != nil {
			continue
		}
		if len(peer.PublicKey) > 0 && !peer.PublicKey.Equal(seen.PublicKey) || len(peer.PublicKey) == 0 && peer.ID != seen.ID {
			logger.Debug("[share] refresh of peer %q ignored: another machine answers at %s", peer.label(), target)
			continue
		}
		saved, err := d.store.refreshPeer(peer, *seen)
		if err != nil {
			logger.Debug("[share] refresh of peer %q not saved: %v", peer.label(), err)
		}
		return saved
	}
	return peer
}
