package share

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/merge"
)

// storeLockTimeout is how long one process waits for another that changes the peers or the identity key.
const storeLockTimeout = 5 * time.Second

// readPeers returns the saved peers, or none when the file is missing or damaged: nobody is trusted then.
func readPeers(path string) []PeerInfo {
	peers, err := loadPeers(path)
	if err != nil {
		logger.Warn("[share] %v", err)
		return []PeerInfo{}
	}
	return peers
}

// loadPeers is readPeers for a caller that writes the list back, and so must not take a damaged file for an empty one.
func loadPeers(path string) ([]PeerInfo, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: always peers.json in the aim directory
	if errors.Is(err, os.ErrNotExist) {
		return []PeerInfo{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the saved peers: %w", err)
	}
	peers := make([]PeerInfo, 0)
	if err := json.Unmarshal(data, &peers); err != nil {
		return nil, fmt.Errorf("the saved peers in %s are damaged (%w); repair the file, or delete it and add your peers again", path, err)
	}
	return peers, nil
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
	saved := peer
	err := s.updatePeers(func(peers []PeerInfo) ([]PeerInfo, error) {
		updated, entry, err := withPeer(peers, peer)
		saved = entry
		return updated, err
	})
	if err != nil {
		return PeerInfo{}, err
	}
	return saved, nil
}

// updatePeers replaces the saved peers by what change makes of them. The file lock keeps other processes, such as
// the dashboard next to a command, from writing back a list from before the change.
func (s *ShareStore) updatePeers(change func([]PeerInfo) ([]PeerInfo, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, err := merge.LockExclusive(s.peerFile+".lock", storeLockTimeout)
	if err != nil {
		return fmt.Errorf("lock the saved peers: %w", err)
	}
	defer func() { _ = lock.Unlock() }()

	peers, err := loadPeers(s.peerFile)
	if err != nil {
		return err
	}
	updated, err := change(peers)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(updated, "", "  ")
	if err != nil {
		return err
	}
	return merge.AtomicWrite(s.peerFile, data, 0o600)
}

// withPeer returns peers with peer added, or with the entry of the same machine updated, and that entry.
func withPeer(peers []PeerInfo, peer PeerInfo) ([]PeerInfo, PeerInfo, error) {
	index := -1
	for i, saved := range peers {
		if !sameMachine(saved, peer) {
			continue
		}
		if len(saved.PublicKey) == ed25519.PublicKeySize && len(peer.PublicKey) > 0 && !saved.PublicKey.Equal(peer.PublicKey) {
			return nil, PeerInfo{}, fmt.Errorf("security alert: %s answered with another identity key than the one saved for %s (possible interception). "+
				"Ask your teammate for their fingerprint in person or by phone. Only if they confirm that their key changed, run 'aim share peer rm %s' and add the peer again",
				peer.label(), saved.label(), ShellWord(saved.label()))
		}
		if len(saved.PublicKey) == ed25519.PublicKeySize && len(peer.PublicKey) == 0 {
			return nil, PeerInfo{}, fmt.Errorf("%s answered without an identity key, but one is saved for %s, so nothing was changed. "+
				"Either another machine answered, or your teammate runs an old version of aim and needs 'aim update'",
				peer.label(), saved.label())
		}
		if index < 0 {
			index = i
		}
	}

	updated := slices.Clone(peers)
	if index < 0 {
		return append(updated, peer), peer, nil
	}
	peer.Addresses = mergeAddresses(peers[index].Addresses, peer.Addresses)
	updated[index] = peer
	return updated, peer, nil
}

// refreshPeer records what a saved peer answered to a ping. The entry keeps its names and its key, and a peer that
// was removed meanwhile is not added again.
func (s *ShareStore) refreshPeer(saved, seen PeerInfo) (PeerInfo, error) {
	refreshed := saved
	err := s.updatePeers(func(peers []PeerInfo) ([]PeerInfo, error) {
		updated := slices.Clone(peers)
		for i, p := range updated {
			// Peers without a key can claim the same names, and only the address the user typed tells them apart.
			if p.ID != saved.ID || p.HostName != saved.HostName || !bytes.Equal(p.PublicKey, saved.PublicKey) ||
				len(saved.PublicKey) == 0 && !slices.Equal(p.Addresses, saved.Addresses) {
				continue
			}
			p.LastSeen = seen.LastSeen
			p.Profiles = seen.Profiles
			p.SharedProfiles = seen.SharedProfiles
			// What was seen has no port, so an address saved with one is kept while it leads to the same IP.
			if seen.VPNIP != "" && extractAddrHost(peerName(p.VPNIP)) != seen.VPNIP {
				p.VPNIP = seen.VPNIP
			}
			updated[i], refreshed = p, p
			break
		}
		return updated, nil
	})
	return refreshed, err
}

// DeletePeer removes the peers that target names. As in matchingPeers, a name the user typed when adding a peer
// decides alone; addresses, host names and IDs count only when nobody was added under it.
func (s *ShareStore) DeletePeer(target string) error {
	target = peerName(target)
	host := stripPortAndZone(target)
	return s.updatePeers(func(peers []PeerInfo) ([]PeerInfo, error) {
		named := func(p PeerInfo) bool { return p.addedAs(target) }
		if !slices.ContainsFunc(peers, named) {
			named = func(p PeerInfo) bool {
				return peerMatchesIdentifier(p, target) || peerMatchesIdentifier(p, host) ||
					host != "" && strings.EqualFold(stripPortAndZone(p.VPNIP), host)
			}
		}
		return slices.DeleteFunc(slices.Clone(peers), named), nil
	})
}

// GetPeers returns the saved peers.
func (s *ShareStore) GetPeers() []PeerInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return readPeers(s.peerFile)
}

// sameMachine reports whether peer is an update of saved: it shares a name, an address, or a name the user typed.
func sameMachine(saved, peer PeerInfo) bool {
	host := stripPortAndZone(peer.VPNIP)
	if len(saved.PublicKey) == 0 && len(peer.PublicKey)+len(peer.Addresses) > 0 {
		// Nobody has proved to be this entry, and the first key it gets inherits the names the user typed for it. What
		// a machine says about itself, or an address that moved to it, is no ground to join them: only the user naming
		// the entry again is.
		return slices.ContainsFunc(peer.Addresses, saved.addedAs) ||
			len(saved.Addresses) == 0 && slices.ContainsFunc(peer.Addresses, func(a string) bool { return peerMatchesIdentifier(saved, a) })
	}
	return peer.ID != "" && saved.ID == peer.ID ||
		peer.HostName != "" && strings.EqualFold(saved.HostName, peer.HostName) ||
		host != "" && strings.EqualFold(stripPortAndZone(saved.VPNIP), host) ||
		slices.ContainsFunc(peer.Addresses, saved.addedAs)
}

// mergeAddresses adds the addresses that are new. One that differs from a saved address in its port replaces it: the
// peer has just answered there.
func mergeAddresses(saved, added []string) []string {
	merged := slices.Clone(saved)
	for _, a := range added {
		same := func(m string) bool { return normalizePeerName(m) == normalizePeerName(a) }
		if index := slices.IndexFunc(merged, same); index < 0 {
			merged = append(merged, a)
		} else if hasPort(a) || hasPort(merged[index]) {
			merged[index] = a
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

// plainWord is what needs no quotes in a shell.
var plainWord = regexp.MustCompile(`^[A-Za-z0-9_.:%@-]+$`)

// ShellWord makes name safe to paste as one word of a command that aim suggests: peers choose their own names.
func ShellWord(name string) string {
	if plainWord.MatchString(name) {
		return name
	}
	return "'" + strings.ReplaceAll(name, "'", `'\''`) + "'"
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
