package share

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

type knownPeers []PeerInfo

func (p knownPeers) GetPeers() []PeerInfo { return p }

func TestPeerAddresses(t *testing.T) {
	bob, _ := newKey(t)
	eve, _ := newKey(t)
	peers := knownPeers{
		{ID: "eve", HostName: "bob", VPNIP: "10.0.0.66", PublicKey: eve, Addresses: []string{"10.0.0.66"}},
		{ID: "Bobs-Laptop", HostName: "Bobs-Laptop", VPNIP: "10.0.0.5", PublicKey: bob, Addresses: []string{"bob"}},
		{ID: "old", HostName: "old-mac", VPNIP: "10.0.0.9"},
	}
	tests := []struct {
		name string
		want []string
	}{
		{"bob", []string{"bob", "10.0.0.5", "Bobs-Laptop", "bob.local", "Bobs-Laptop.local"}},
		{"bobs-laptop.local", []string{"10.0.0.5", "Bobs-Laptop", "bob", "Bobs-Laptop.local", "bob.local"}},
		{"10.0.0.5:9999", []string{"10.0.0.5:9999", "10.0.0.5", "Bobs-Laptop", "bob", "Bobs-Laptop.local", "bob.local"}},
		{"10.0.0.66", []string{"10.0.0.66"}},
		{"old-mac", []string{"old-mac", "old-mac.local"}},
		{"stranger.example", []string{"stranger.example"}},
	}
	for _, tt := range tests {
		if got := peerAddresses(peers, tt.name); !slices.Equal(got, tt.want) {
			t.Errorf("%s: addresses = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// Without the names a user typed, two peers can go by one name. Picking either would skip the check for that.
func TestPeerAddresses_AmbiguousNameIsNotResolved(t *testing.T) {
	bob, _ := newKey(t)
	eve, _ := newKey(t)
	peers := knownPeers{
		{ID: "eve", HostName: "bob.local", VPNIP: "10.0.0.66", PublicKey: eve},
		{ID: "bob", HostName: "bobs-mac", VPNIP: "10.0.0.5", PublicKey: bob},
	}
	if got := peerAddresses(peers, "bob"); !slices.Equal(got, []string{"bob", "bob.local"}) {
		t.Errorf("addresses = %q, want none of either peer", got)
	}
}

func TestAskPeer(t *testing.T) {
	bob, _ := newKey(t)
	peers := knownPeers{{ID: "bob", HostName: "bobs-mac.example", VPNIP: "10.0.0.5", PublicKey: bob}}
	silent := &unreachableError{host: "x", cause: context.DeadlineExceeded}
	wrongKey := &peerTrustError{ErrPeerKeyMismatch, "possible interception"}
	refused := errors.New("peer returned 403 Forbidden")

	tests := []struct {
		name    string
		ask     string
		answers map[string]error
		want    string
		wantErr error
		asked   int
	}{
		{"first address answers", "bob", map[string]error{"10.0.0.5": nil}, "10.0.0.5", nil, 1},
		{"next address after silence", "bob", map[string]error{"10.0.0.5": silent, "bobs-mac.example": nil}, "bobs-mac.example", nil, 2},
		{"next address after a reused one", "bob", map[string]error{"10.0.0.5": wrongKey, "bobs-mac.example": nil}, "bobs-mac.example", nil, 2},
		{"a wrong key outranks silence", "bob", map[string]error{"10.0.0.5": silent, "bobs-mac.example": wrongKey}, "", ErrPeerKeyMismatch, 2},
		{"a wrong key is not hidden by silence", "bob", map[string]error{"10.0.0.5": wrongKey, "bobs-mac.example": silent}, "", ErrPeerKeyMismatch, 2},
		{"a wrong key at the address the user named ends it", "bobs-mac.example:4319", map[string]error{"bobs-mac.example:4319": wrongKey}, "", ErrPeerKeyMismatch, 1},
		{"next address after an outage", "bob", map[string]error{"10.0.0.5": errUnavailable, "bobs-mac.example": nil}, "bobs-mac.example", nil, 2},
		{"a refusal is an answer", "bob", map[string]error{"10.0.0.5": refused}, "", refused, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			asked := 0
			_, address, err := AskPeer(t.Context(), peers, tt.ask, time.Second, func(_ context.Context, address string) (bool, error) {
				asked++
				answer, ok := tt.answers[address]
				if !ok {
					t.Errorf("asked %s", address)
				}
				return true, answer
			})
			if address != tt.want || !errors.Is(err, tt.wantErr) || asked != tt.asked {
				t.Errorf("got %q, %v after %d calls, want %q, %v after %d", address, err, asked, tt.want, tt.wantErr, tt.asked)
			}
		})
	}
}

func TestLeaseMeta_LenderIsWhomTheUserNamed(t *testing.T) {
	bob, _ := newKey(t)
	eve, _ := newKey(t)
	peers := knownPeers{
		{ID: "Bobs-Laptop", HostName: "eve", PublicKey: eve, Addresses: []string{"10.0.0.66"}},
		{ID: "b", HostName: "b", PublicKey: bob, Addresses: []string{"bob"}},
	}
	if name, key := (&LeaseMeta{SourcePeer: "bob", LenderNodeID: "Bobs-Laptop"}).Lender(peers); name != "bob" || !key.Equal(bob) {
		t.Errorf("lender = %s with key %s, want bob's", name, KeyFingerprint(key))
	}
	if name, key := (&LeaseMeta{SourcePeer: "10.0.0.7", LenderNodeID: "b"}).Lender(peers); name != "b" || !key.Equal(bob) {
		t.Errorf("lender = %s with key %s, want the node the lease names", name, KeyFingerprint(key))
	}
	if name, key := (&LeaseMeta{SourcePeer: "carol"}).Lender(peers); name != "carol" || key != nil {
		t.Errorf("lender = %s with key %s, want no key", name, KeyFingerprint(key))
	}
}

// The answer could come from any machine that claims the name, so it must not pass as the saved one.
func TestAddPeer_AnswerWithoutAKeyChangesNothing(t *testing.T) {
	store := newPeerStore(t)
	alice, _ := newKey(t)
	addPeer(t, store, "alice.corp.example", PingResponse{NodeID: "alice", HostName: "alice", PublicKey: alice, Profiles: []string{"work"}})
	before := store.GetPeers()
	_, err := discoveryTo(t, store, &answeringPeer{claim: PingResponse{NodeID: "alice", HostName: "evil"}}).PingPeer(t.Context(), "10.0.0.66")
	if err == nil || !strings.Contains(err.Error(), "without an identity key") {
		t.Errorf("error = %v", err)
	}
	after := store.GetPeers()
	if len(after) != 1 || after[0].HostName != "alice" || after[0].VPNIP != before[0].VPNIP || !slices.Equal(after[0].Profiles, before[0].Profiles) {
		t.Errorf("saved %+v, want %+v", after, before)
	}
}

func TestAskPeer_WithoutAnAddressIsAnError(t *testing.T) {
	_, _, err := AskPeer(t.Context(), knownPeers{}, "", time.Second, func(context.Context, string) (bool, error) {
		t.Error("asked nobody in particular")
		return true, nil
	})
	if err == nil {
		t.Error("no error")
	}
}

// The names of a lender can lead to another saved peer after the lease was made.
func TestAskLender_FollowsTheKeyAndNotTheName(t *testing.T) {
	alice, _ := newKey(t)
	eve, _ := newKey(t)
	lease := &LeaseMeta{SourcePeer: "10.0.0.5", LenderNodeID: "alice", SourceProfile: "work", LenderKey: alice}
	ask := func(peers knownPeers) ([]string, error) {
		var asked []string
		_, _, err := AskLender(t.Context(), peers, lease, time.Second, func(_ context.Context, address string) (bool, error) {
			asked = append(asked, address)
			return true, nil
		})
		return asked, err
	}
	moved := knownPeers{
		{ID: "eve", HostName: "eve", VPNIP: "10.0.0.5", PublicKey: eve},
		{ID: "a", HostName: "a.example", VPNIP: "10.0.0.9", PublicKey: alice},
	}
	if asked, err := ask(moved); err != nil || !slices.Equal(asked, []string{"10.0.0.9"}) {
		t.Errorf("asked %q, %v, want the machine with the lender's key", asked, err)
	}
	if asked, err := ask(moved[:1]); !IsPeerTrustError(err) || len(asked) != 0 || !strings.Contains(err.Error(), "aim share request") {
		t.Errorf("asked %q, %v, want nobody and a hint", asked, err)
	}
}

func TestLocalLeaseName(t *testing.T) {
	for _, tt := range [][3]string{
		{"alices-mac.local", "work", "alices-mac:work"},
		{"10.8.0.5", "team/work", "10-8-0-5:team-work"},
		{"", "work", "work"},
	} {
		if got := LocalLeaseName(tt[0], tt[1]); got != tt[2] {
			t.Errorf("%s, %s: %s, want %s", tt[0], tt[1], got, tt[2])
		}
	}
}
