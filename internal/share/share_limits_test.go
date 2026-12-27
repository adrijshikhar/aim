package share

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/profile"
)

func twoLogins(t *testing.T, profilesDir string) {
	t.Helper()
	writeProfileFiles(t, filepath.Join(profilesDir, "work"), map[string]string{
		".claude/.credentials.json": claudeSignIn, ".codex/auth.json": fakeCodexLogin,
	})
}

func lentTo(t *testing.T, store *ShareStore, profilesDir, agent string) []string {
	t.Helper()
	payload, err := PackageSharedProfile(store, profilesDir, "work", agent)
	if err != nil {
		return nil
	}
	return slices.Sorted(maps.Keys(payload.Files))
}

// 'aim share enable work --agent claude' names the one login the user is willing to lend.
func TestEnableProfileFor_LendsThatAgentAlone(t *testing.T) {
	mockKeychain(t, "")
	store, profilesDir := newPeerStore(t), t.TempDir()
	twoLogins(t, profilesDir)
	claude, codex := []string{".claude/.credentials.json"}, []string{".codex/auth.json"}
	check := func(step string, wantClaude, wantCodex []string) {
		t.Helper()
		if got := lentTo(t, store, profilesDir, "claude"); !slices.Equal(got, wantClaude) {
			t.Errorf("%s: claude gets %q, want %q", step, got, wantClaude)
		}
		if got := lentTo(t, store, profilesDir, "codex"); !slices.Equal(got, wantCodex) {
			t.Errorf("%s: codex gets %q, want %q", step, got, wantCodex)
		}
		if got := lentTo(t, store, profilesDir, "all"); !slices.Equal(got, slices.Concat(wantClaude, wantCodex)) {
			t.Errorf("%s: all gets %q", step, got)
		}
	}

	if err := store.EnableProfile("work", "claude", true, time.Hour); err != nil {
		t.Fatal(err)
	}
	check("shared as a whole", claude, codex)
	if err := store.EnableProfileFor("work", "codex", true, time.Hour); err != nil {
		t.Fatal(err)
	}
	check("shared for codex", nil, codex)

	// The dashboard changes other settings and sends along the agent it shows for the profile.
	if err := store.EnableProfile("work", "claude", false, 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	check("settings changed", nil, codex)
	if got := store.GetAllSharedProfiles()[0]; got.Agent != "codex" || got.AutoApprove || got.MaxLeaseTTL != 2*time.Hour {
		t.Errorf("saved %+v", got)
	}
	srv := NewServer(store, profilesDir, "lender-node", 0)
	offered := store.GetAllSharedProfiles()[0]
	srv.advertise(&offered)
	if offered.Agent != "codex" || !slices.Equal(offered.Agents, []string{"codex"}) {
		t.Errorf("peers are offered %q and %q", offered.Agent, offered.Agents)
	}

	if err := store.EnableProfileFor("work", "all", true, time.Hour); err != nil {
		t.Fatal(err)
	}
	check("shared for all", claude, codex)
	if err := store.DisableProfile("work"); err != nil {
		t.Fatal(err)
	}
	check("no longer shared", nil, nil)
}

func TestPackage_NameThatLeavesTheProfilesIsRefused(t *testing.T) {
	mockKeychain(t, "")
	home, profilesDir := t.TempDir(), t.TempDir()
	twoLogins(t, home)
	writeProfileFiles(t, profilesDir, map[string]string{"placeholder": "x"})
	if err := os.Symlink(home, filepath.Join(profilesDir, "link")); err != nil {
		t.Fatal(err)
	}
	if payload, err := PackageProfileCredentials(profilesDir, "link/work", "codex"); err == nil {
		t.Errorf("lent %q", slices.Collect(maps.Keys(payload.Files)))
	}
}

func TestPackage_KeychainLoginThatIsNotToBeLent(t *testing.T) {
	mockKeychain(t, claudeSignIn)
	home, profilesDir := t.TempDir(), t.TempDir()
	if err := os.Symlink(home, filepath.Join(profilesDir, "linked")); err != nil {
		t.Fatal(err)
	}
	writeProfileFiles(t, filepath.Join(profilesDir, "out"), map[string]string{".claude/settings.json": "{}"})
	if _, err := PackageProfileCredentials(profilesDir, "out", "claude"); err != nil {
		t.Fatalf("a signed-in profile: %v", err)
	}
	if err := profile.MarkAgentLoggedOut(filepath.Join(profilesDir, "out"), "claude"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"linked", "out", "deleted"} {
		if payload, err := PackageProfileCredentials(profilesDir, name, "claude"); err == nil {
			t.Errorf("%s: lent %q", name, slices.Collect(maps.Keys(payload.Files)))
		}
	}
}

func TestInstallLease_DropsLoginsOfOtherAgents(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)
	name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "claude", nil, map[string]string{
		".claude/.credentials.json": claudeSignIn, ".codex/auth.json": fakeCodexLogin,
	}))
	if err != nil {
		t.Fatal(err)
	}
	onDisk := filesOnDisk(t, filepath.Join(profilesDir, name))
	if _, planted := onDisk[".codex/auth.json"]; planted || onDisk[".claude/.credentials.json"] == "" {
		t.Errorf("installed %q, want the Claude login alone", slices.Collect(maps.Keys(onDisk)))
	}
}

// After the lender was removed nobody is left to vouch for an answer, not even on this machine.
func TestAskLender_AsksNobodyOnceTheLenderIsRemoved(t *testing.T) {
	alice, _ := newKey(t)
	lease := &LeaseMeta{SourcePeer: "localhost", LenderNodeID: "alice", SourceProfile: "work", LenderKey: alice}
	asked := 0
	_, _, err := AskLender(t.Context(), knownPeers{}, lease, time.Second, func(context.Context, string) (bool, error) {
		asked++
		return true, nil
	})
	if !IsPeerTrustError(err) || asked != 0 {
		t.Errorf("asked %d times, error %v", asked, err)
	}
}

func TestKnownPeer_AClaimedAddressWithAPortIsNoAddress(t *testing.T) {
	eve, _ := newKey(t)
	bob, _ := newKey(t)
	peers := knownPeers{
		{ID: "10.0.0.5:4400", HostName: "10.0.0.5:4400", VPNIP: "10.0.0.66", PublicKey: eve},
		{ID: "bob", HostName: "bob", VPNIP: "10.0.0.5", PublicKey: bob},
	}
	if _, key := KnownPeer(peers, "10.0.0.5:4400"); !key.Equal(bob) {
		t.Error("the address leads to the peer that claims it")
	}
}

func TestPeerAddresses_ThePortTheUserTypedComesFirst(t *testing.T) {
	store := newPeerStore(t)
	key, _ := newKey(t)
	claim := PingResponse{NodeID: "node-1", HostName: "alice-mac", PublicKey: key}
	addPeer(t, store, "alice.example:4400", claim)
	if got := peerAddresses(store, "alice.example"); len(got) == 0 || got[0] != "alice.example:4400" {
		t.Errorf("addresses = %q", got)
	}
	// The peer moved to another port, and the user added it again.
	peer := store.GetPeers()[0]
	peer.Addresses = []string{"alice.example:4500"}
	if err := store.SavePeer(peer); err != nil {
		t.Fatal(err)
	}
	if got := store.GetPeers()[0].Addresses; !slices.Equal(got, []string{"alice.example:4500"}) {
		t.Errorf("saved addresses = %q, want the new port", got)
	}
}

// The first answer names a saved key, and the machine proves it. Its second answer must not name another peer's key.
func TestPingPeer_AProvedKeyDoesNotVouchForAnother(t *testing.T) {
	store := newPeerStore(t)
	evePub, evePriv := newKey(t)
	bob, _ := newKey(t)
	for name, key := range map[string]ed25519.PublicKey{"eve": evePub, "bob": bob} {
		addPeer(t, store, name, PingResponse{NodeID: name, HostName: name, PublicKey: key})
	}
	peer := &answeringPeer{claim: PingResponse{NodeID: "eve", HostName: "eve", PublicKey: evePub}, key: evePriv}
	peer.then = &PingResponse{NodeID: "bob", HostName: "bob", PublicKey: bob, Profiles: []string{"planted"}}
	if _, err := discoveryTo(t, store, peer).PingPeer(t.Context(), "somewhere"); err == nil {
		t.Error("the second answer was accepted")
	}
	for _, p := range store.GetPeers() {
		if len(p.Profiles) != 0 {
			t.Errorf("%s now shows %q", p.HostName, p.Profiles)
		}
	}
}

func TestRefreshPeer_TellsKeylessPeersApart(t *testing.T) {
	store := newPeerStore(t)
	claim := PingResponse{NodeID: "alice", HostName: "alice"}
	addPeer(t, store, "alice.corp.example", claim)
	addPeer(t, store, "10.0.0.66", claim)
	second := store.GetPeers()[1]
	seen := second
	seen.Profiles = []string{"mine"}
	if _, err := store.refreshPeer(second, seen); err != nil {
		t.Fatal(err)
	}
	if got := store.GetPeers(); len(got[0].Profiles) != 0 || !slices.Equal(got[1].Profiles, []string{"mine"}) {
		t.Errorf("profiles = %q and %q, want them at the second peer", got[0].Profiles, got[1].Profiles)
	}
}

// The item of the earlier lease would bring its account back once the new file is gone.
func TestInstallLease_RenewalPurgesTheEarlierKeychainLogin(t *testing.T) {
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")
	mgr, profilesDir := setupTestLeaseManager(t)
	login := map[string]string{".claude/.credentials.json": claudeSignIn}
	name, err := installTestLease(mgr, "alice", "work", leaseWith("ls-1", "claude", nil, login))
	if err != nil {
		t.Fatal(err)
	}
	var purged []string
	t.Cleanup(profile.SetKeychainPasswordDeleterForTest(func(service, _ string) error {
		purged = append(purged, service)
		return nil
	}))
	if _, err := installTestLease(mgr, "alice", "work", leaseWith("ls-2", "claude", nil, login)); err != nil {
		t.Fatal(err)
	}
	if want := profile.ClaudeScopedKeychainService(filepath.Join(profilesDir, name, ".claude")); !slices.Contains(purged, want) {
		t.Errorf("purged %q, want %q", purged, want)
	}
}

// Whoever replaces a saved peer while a request waits for approval must not receive the request ID.
func TestPeersNow_AChangeWhileARequestWaitsIsNotSeen(t *testing.T) {
	store := newPeerStore(t)
	alice, _ := newKey(t)
	eve, _ := newKey(t)
	addPeer(t, store, "10.0.0.1", PingResponse{NodeID: "alice", HostName: "alice", PublicKey: alice})
	client := NewClient(4319, PeersNow(store))
	if err := store.DeletePeer("10.0.0.1"); err != nil {
		t.Fatal(err)
	}
	addPeer(t, store, "10.0.0.1", PingResponse{NodeID: "alice", HostName: "alice", PublicKey: eve})
	if peer, err := pinnedPeer(client.peers, "10.0.0.1"); err != nil || !peer.PublicKey.Equal(alice) {
		t.Errorf("the client now trusts %s, %v", KeyFingerprint(peer.PublicKey), err)
	}
}

func TestEnableProfileFor_RefusesAnUnknownAgent(t *testing.T) {
	store := newPeerStore(t)
	if err := store.EnableProfileFor("work", "cursor", true, time.Hour); err == nil || len(store.GetAllSharedProfiles()) != 0 {
		t.Errorf("shared for an agent that no lease can hold: %v", err)
	}
}

// The dashboard and a command change the settings from two processes.
func TestShareSettings_ChangesFromTwoStoresKeepTheLimit(t *testing.T) {
	dir := t.TempDir()
	stores := []*ShareStore{NewStore(dir), NewStore(dir)}
	for _, s := range stores {
		t.Cleanup(func() { _ = s.Close() })
	}
	if err := stores[0].EnableProfileFor("work", "codex", false, time.Hour); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i, s := range stores {
		wg.Go(func() {
			for n := range 20 {
				if err := s.EnableProfile(fmt.Sprintf("p-%d-%d", i, n), "claude", false, time.Hour); err != nil {
					t.Error(err)
				}
				if err := s.RegisterProfile("work", "claude", false, n%2 == 0, time.Hour); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	saved := stores[0].GetAllSharedProfiles()
	if len(saved) != 41 || saved[0].Agent != "codex" || !slices.Equal(saved[0].Agents, []string{"codex"}) {
		t.Errorf("%d profiles are left, the first as %+v", len(saved), saved[0])
	}
}

func TestShareSettings_DamagedFileIsNotReplaced(t *testing.T) {
	store := newPeerStore(t)
	damaged := []byte(`[{"name":"work","agents":["codex"]`)
	if err := os.WriteFile(store.shareFile, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.EnableProfile("work", "claude", true, time.Hour); err == nil {
		t.Error("the change went through")
	}
	if left, err := os.ReadFile(store.shareFile); err != nil || string(left) != string(damaged) {
		t.Errorf("the file is now %s, %v", left, err)
	}
}

func TestShareRequest_KeepsTheLenderKeyAlsoInADatabaseOfAnOlderVersion(t *testing.T) {
	store := newPeerStore(t)
	if _, err := store.db.db.ExecContext(t.Context(), "ALTER TABLE share_requests DROP COLUMN lender_key"); err != nil {
		t.Fatal(err)
	}
	if err := store.db.initSchema(); err != nil {
		t.Fatal(err)
	}
	key, _ := newKey(t)
	for id, want := range map[string]ed25519.PublicKey{"with": key, "without": nil} {
		if err := store.SaveShareRequest(ShareRequestRecord{ID: id, Direction: "outgoing", PeerID: "alice", LenderKey: want}); err != nil {
			t.Fatal(err)
		}
		if rec, err := store.GetShareRequest(id); err != nil || rec == nil || !rec.LenderKey.Equal(want) {
			t.Errorf("%s: got %+v, %v", id, rec, err)
		}
	}
}

func TestInstallLease_RefusesANameThatReadsLikeAnOption(t *testing.T) {
	mgr, _ := setupTestLeaseManager(t)
	_, err := installTestLease(mgr, "-x", "work", leaseWith("ls-1", "claude", nil, map[string]string{".claude/.credentials.json": claudeSignIn}))
	if err == nil || !strings.Contains(err.Error(), "option") {
		t.Errorf("error = %v", err)
	}
}

// The user can stop sharing between the approval and the poll that collects the lease.
func TestHandlePoll_LendsNothingOnceSharingStopped(t *testing.T) {
	mockKeychain(t, "")
	srv, store := newLenderNode(t, false)
	resp := requestFrom(t, srv, `{"requester_id":"borrower","profile_name":"work","agent":"claude","requested_hours":2}`)
	if _, err := srv.ApproveRequest(resp.RequestID); err != nil {
		t.Fatal(err)
	}
	if err := store.DisableProfile("work"); err != nil {
		t.Fatal(err)
	}
	for name, node := range map[string]*Server{"running": srv, "restarted": NewServer(store, srv.profilesDir, "lender-node", 0)} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/share/poll?request_id="+resp.RequestID, nil)
		req.RemoteAddr, req.Host = "127.0.0.1:50000", "localhost:4319"
		w := httptest.NewRecorder()
		node.handlePoll(w, req)
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `profile "work" is not shared`) {
			t.Errorf("%s: got %d: %s, want an error", name, w.Code, w.Body)
		}
	}
}

func requestFrom(t *testing.T, srv *Server, body string) *LeaseResponse {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/share/request", strings.NewReader(body))
	req.RemoteAddr, req.Host = "127.0.0.1:50000", "localhost:4319"
	w := httptest.NewRecorder()
	srv.handleRequest(w, req)
	resp := new(LeaseResponse)
	if err := json.Unmarshal(w.Body.Bytes(), resp); err != nil {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
	return resp
}
