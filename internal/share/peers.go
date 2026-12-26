package share

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/aim-cli/aim/internal/merge"
)

// readPeers returns the saved peers, or none when the file is missing or damaged.
func readPeers(path string) []PeerInfo {
	data, err := os.ReadFile(path) //nolint:gosec // G304: always peers.json in the aim directory
	if err != nil {
		return []PeerInfo{}
	}
	peers := make([]PeerInfo, 0)
	_ = json.Unmarshal(data, &peers)
	return peers
}

// normalizePeerName makes two spellings of one address equal: case, port, zone, final dot and .local.
func normalizePeerName(name string) string {
	host := strings.TrimSuffix(strings.ToLower(stripPortAndZone(name)), ".")
	return strings.TrimSuffix(host, ".local")
}

// addedAs reports whether the user added this peer under name.
func (p PeerInfo) addedAs(name string) bool {
	want := normalizePeerName(name)
	return want != "" && slices.ContainsFunc(p.Addresses, func(a string) bool { return normalizePeerName(a) == want })
}

// matchingPeers returns the peers that name stands for. A name the user typed when adding a peer decides alone;
// the names that peers give themselves count only when nobody was added under it.
func matchingPeers(peers []PeerInfo, name string) []PeerInfo {
	var added, claimed []PeerInfo
	for _, p := range peers {
		if p.addedAs(name) {
			added = append(added, p)
		} else if peerMatchesIdentifier(p, name) {
			claimed = append(claimed, p)
		}
	}
	if len(added) > 0 {
		return added
	}
	return claimed
}

// SavePeer adds a peer, or updates the entry of the same machine.
func (s *ShareStore) SavePeer(peer PeerInfo) error {
	_, err := s.savePeer(peer)
	return err
}

// savePeer is SavePeer that also returns the entry as saved.
func (s *ShareStore) savePeer(peer PeerInfo) (PeerInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	peers := s.loadPeersLocked()
	index := -1
	for i, saved := range peers {
		if !sameMachine(saved, peer) {
			continue
		}
		if len(saved.PublicKey) == ed25519.PublicKeySize && len(peer.PublicKey) > 0 && !saved.PublicKey.Equal(peer.PublicKey) {
			return PeerInfo{}, fmt.Errorf("security alert: %s answered with another identity key than the one saved for %s (possible interception). "+
				"Ask your teammate for their fingerprint in person or by phone. Only if they confirm that their key changed, run 'aim share peer rm %s' and add the peer again",
				peer.label(), saved.label(), saved.label())
		}
		if len(saved.PublicKey) == ed25519.PublicKeySize && len(peer.PublicKey) == 0 {
			return PeerInfo{}, fmt.Errorf("%s answered without an identity key, but one is saved for %s, so nothing was changed. "+
				"Either another machine answered, or your teammate runs an old version of aim and needs 'aim update'",
				peer.label(), saved.label())
		}
		if index < 0 {
			index = i
		}
	}

	if index < 0 {
		peers = append(peers, peer)
	} else {
		peer.Addresses = mergeAddresses(peers[index].Addresses, peer.Addresses)
		peers[index] = peer
	}
	return peer, s.writePeersLocked(peers)
}

// refreshPeer records what a saved peer answered to a ping. Pings are not authenticated, so the entry keeps its
// names and its key, and a peer that was removed meanwhile is not added again.
func (s *ShareStore) refreshPeer(saved, seen PeerInfo) (PeerInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	peers := s.loadPeersLocked()
	for i, p := range peers {
		if p.ID != saved.ID || p.HostName != saved.HostName || !bytes.Equal(p.PublicKey, saved.PublicKey) {
			continue
		}
		p.LastSeen = seen.LastSeen
		p.Profiles = seen.Profiles
		p.SharedProfiles = seen.SharedProfiles
		if seen.VPNIP != "" {
			p.VPNIP = seen.VPNIP
		}
		peers[i] = p
		return p, s.writePeersLocked(peers)
	}
	return saved, nil
}

// DeletePeer removes the peers that target names: by address, host name, ID or a name the user typed.
func (s *ShareStore) DeletePeer(target string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	targetHost := stripPortAndZone(target)
	var next []PeerInfo
	for _, p := range s.loadPeersLocked() {
		if p.VPNIP == target || p.HostName == target || p.ID == target || p.addedAs(target) ||
			(targetHost != "" && strings.EqualFold(stripPortAndZone(p.VPNIP), targetHost)) {
			continue
		}
		next = append(next, p)
	}
	return s.writePeersLocked(next)
}

// GetPeers returns the saved peers.
func (s *ShareStore) GetPeers() []PeerInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadPeersLocked()
}

func (s *ShareStore) loadPeersLocked() []PeerInfo {
	return readPeers(s.peerFile)
}

func (s *ShareStore) writePeersLocked(peers []PeerInfo) error {
	_ = os.MkdirAll(s.aimDir, 0o700)
	data, err := json.MarshalIndent(peers, "", "  ")
	if err != nil {
		return err
	}
	return merge.AtomicWrite(s.peerFile, data, 0o600)
}

// sameMachine reports whether peer is an update of saved: it shares a name, an address, or a name the user typed.
func sameMachine(saved, peer PeerInfo) bool {
	host := stripPortAndZone(peer.VPNIP)
	return peer.ID != "" && saved.ID == peer.ID ||
		peer.HostName != "" && strings.EqualFold(saved.HostName, peer.HostName) ||
		host != "" && strings.EqualFold(stripPortAndZone(saved.VPNIP), host) ||
		slices.ContainsFunc(peer.Addresses, saved.addedAs)
}

func mergeAddresses(saved, added []string) []string {
	merged := slices.Clone(saved)
	for _, a := range added {
		if !(PeerInfo{Addresses: merged}).addedAs(a) {
			merged = append(merged, a)
		}
	}
	return merged
}

// label is the name to show the user: one they typed, if there is one.
func (p PeerInfo) label() string {
	for _, name := range append(slices.Clone(p.Addresses), p.VPNIP, p.HostName, p.ID) {
		if name != "" {
			return name
		}
	}
	return "this peer"
}

// observedPeerIP is the address a peer was reached at. What the peer says about its own address is not used:
// it could name another machine.
func observedPeerIP(dialedHost, remoteAddr string) string {
	if addr, err := netip.ParseAddr(stripPortAndZone(dialedHost)); err == nil && !addr.IsUnspecified() {
		return addr.Unmap().String()
	}
	addr, err := netip.ParseAddr(stripPortAndZone(remoteAddr))
	if err != nil || addr.Unmap().IsLoopback() {
		return ""
	}
	return addr.Unmap().String()
}
