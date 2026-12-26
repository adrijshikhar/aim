package share

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"
)

// unreachableError reports that no peer answered, as opposed to a peer that answered with a refusal.
type unreachableError struct {
	host  string
	cause error
	// connected is set when the connection stood, so that the peer may have received the request.
	connected bool
}

func (e *unreachableError) Error() string {
	return fmt.Sprintf("could not reach %s: %v", e.host, e.cause)
}
func (e *unreachableError) Unwrap() error { return e.cause }

// errUnavailable marks an answer that says nothing about the question, such as 503 Service Unavailable.
var errUnavailable = errors.New("peer unavailable")

// AskPeer calls ask with one address after another of the peer that name stands for, until the peer answers. It also
// returns the address that worked. A saved address can belong to another machine by now, so a wrong key there leaves
// the next address to try, but it is what AskPeer reports when none of them works.
func AskPeer[T any](ctx context.Context, peers PeerSource, name string, timeout time.Duration, ask func(ctx context.Context, address string) (T, error)) (T, string, error) {
	var none T
	var failure error
	for _, address := range peerAddresses(peers, name) {
		askCtx, cancel := context.WithTimeout(ctx, timeout)
		answer, err := ask(askCtx, address)
		cancel()
		if err == nil {
			return answer, address, nil
		}
		_, unreachable := errors.AsType[*unreachableError](err)
		staleAddress := errors.Is(err, ErrPeerKeyMismatch) && address != name
		if !unreachable && !staleAddress && !errors.Is(err, errUnavailable) {
			return none, "", err
		}
		if failure == nil || staleAddress && !errors.Is(failure, ErrPeerKeyMismatch) {
			failure = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	if failure == nil {
		failure = fmt.Errorf("no address is known for peer %q", name)
	}
	return none, "", failure
}

// peerAddresses lists where the peer that name stands for can be reached, the most likely address first. An address
// that by the saved peers belongs to somebody else is left out: a peer can claim any host name.
func peerAddresses(peers PeerSource, name string) []string {
	var addresses []string
	add := func(address string) {
		if address != "" && !slices.ContainsFunc(addresses, func(a string) bool { return strings.EqualFold(peerName(a), peerName(address)) }) {
			addresses = append(addresses, address)
		}
	}

	peer, err := pinnedPeer(peers, name)
	// Without a saved key there is one address at most to ask, and the error about it should show the user's own words.
	otherPort := func(a string) bool { return hasPort(a) && normalizePeerName(a) == normalizePeerName(name) }
	if err != nil || strings.Contains(name, ":") || peer.addedAs(name) && !slices.ContainsFunc(peer.Addresses, otherPort) {
		add(name)
	}
	belongsToPeer := func(address string) bool {
		owner, ownerErr := pinnedPeer(peers, address)
		return ownerErr == nil && owner.PublicKey.Equal(peer.PublicKey)
	}
	if err == nil {
		// An address with a port comes first: the user typed it because the peer does not listen on the usual one.
		withPort := slices.DeleteFunc(slices.Clone(peer.Addresses), func(a string) bool { return !hasPort(a) })
		for _, address := range slices.Concat(withPort, []string{peer.VPNIP, peer.HostName}, peer.Addresses) {
			if belongsToPeer(address) {
				add(address)
			}
		}
	}
	for _, address := range slices.Clone(addresses) {
		if !strings.ContainsAny(address, ".:") {
			add(address + ".local") // zero-conf mDNS
		}
	}
	return addresses
}

func hasPort(address string) bool {
	_, _, err := net.SplitHostPort(address)
	return err == nil
}

// AskLender is AskPeer for the lender of a lease. It asks nobody when the key that the lease was accepted with is no
// longer saved: another machine can go by the lender's name or address by now.
func AskLender[T any](ctx context.Context, peers PeerSource, lease *LeaseMeta, timeout time.Duration, ask func(ctx context.Context, address string) (T, error)) (T, string, error) {
	var none T
	name, key := lease.Lender(peers)
	_, saved := KnownPeer(peers, name)
	if key == nil && saved == nil && len(lease.LenderKey) == ed25519.PublicKeySize {
		return none, "", &peerTrustError{ErrPeerNotPinned, fmt.Sprintf(
			"the teammate who lent this profile (%s) is no longer saved, so aim sent nothing; run 'aim share peer add %s' to add them again",
			name, ShellWord(name))}
	}
	if key == nil && saved != nil {
		return none, "", &peerTrustError{ErrPeerKeyMismatch, fmt.Sprintf(
			"%s is saved with another identity key than the one this profile was lent with, so aim sent nothing; "+
				"if your teammate confirms the new key, ask for a new lease with 'aim share request %s %s'",
			name, ShellWord(name), ShellWord(lease.SourceProfile))}
	}
	return AskPeer(ctx, peers, name, timeout, ask)
}

// Lender returns the name and the saved key of the peer that lent this lease. The key is nil when none is saved.
func (m *LeaseMeta) Lender(peers PeerSource) (string, ed25519.PublicKey) {
	if len(m.LenderKey) != ed25519.PublicKeySize {
		// Installed by an older version. The name the user borrowed under comes first: the key saved for it is the
		// one the lease was accepted with.
		return KnownPeer(peers, m.SourcePeer, m.LenderNodeID)
	}
	if name := PeerWithKey(peers, m.LenderKey, m.SourcePeer, m.LenderNodeID); name != "" {
		return name, m.LenderKey
	}
	return cmp.Or(m.SourcePeer, m.LenderNodeID), nil
}

// PeerWithKey returns a name that leads to the saved peer with key: the first of names that does, or one the peer is
// saved under. It is empty when there is none.
func PeerWithKey(peers PeerSource, key ed25519.PublicKey, names ...string) string {
	if peers == nil || len(key) != ed25519.PublicKeySize {
		return ""
	}
	for _, p := range peers.GetPeers() {
		if key.Equal(p.PublicKey) {
			names = slices.Concat(names, p.Addresses, []string{p.VPNIP, p.HostName})
		}
	}
	for _, name := range names {
		if _, found := KnownPeer(peers, name); key.Equal(found) {
			return name
		}
	}
	return ""
}

// KnownPeer returns the first of names that a key is saved for, and that key. Without one it returns the first name
// that is not empty, and no key.
func KnownPeer(peers PeerSource, names ...string) (string, ed25519.PublicKey) {
	name, peer, err := knownPeer(peers, names...)
	if err != nil {
		return cmp.Or(names...), nil
	}
	return name, peer.PublicKey
}

// knownPeer is KnownPeer that returns the whole entry, or why there is none for the first name.
func knownPeer(peers PeerSource, names ...string) (string, PeerInfo, error) {
	var failure error
	for _, name := range names {
		if name == "" {
			continue
		}
		peer, err := pinnedPeer(peers, name)
		if err == nil {
			return name, peer, nil
		}
		failure = cmp.Or(failure, err)
	}
	return "", PeerInfo{}, cmp.Or(failure, ErrPeerNotPinned)
}
