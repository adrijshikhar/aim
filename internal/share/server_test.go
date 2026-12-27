package share

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestServerAutoApproveRequest(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	_ = store.SetGlobalMode("auto")
	_ = store.EnableProfile("work", "claude", true, 4*time.Hour)

	// Seed dummy credentials in profile
	profilesDir := filepath.Join(aimDir, "profiles")
	workDir := filepath.Join(profilesDir, "work", ".claude")
	_ = os.MkdirAll(workDir, 0700)
	_ = os.WriteFile(filepath.Join(workDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"secret-token"}}`), 0600)

	server := NewServer(store, profilesDir, "alice-node", 4319)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	client := NewClient(4319, nil)
	client.baseURLOverride = ts.URL

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	resp, err := client.RequestLease(ctx, "127.0.0.1", "work", "claude", 2)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if resp.Status != "approved" {
		t.Fatalf("expected status approved, got %s", resp.Status)
	}
	if resp.Payload == nil || resp.Payload.Files == nil {
		t.Fatalf("expected payload files, got nil")
	}
	b64 := resp.Payload.Files[".claude/.credentials.json"]
	decoded, _ := base64.StdEncoding.DecodeString(b64)
	if string(decoded) != `{"claudeAiOauth":{"accessToken":"secret-token"}}` {
		t.Errorf("expected secret-token, got %s", string(decoded))
	}
}

func TestServerManualPendingRequestAndApproval(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	_ = store.SetGlobalMode("request")
	_ = store.EnableProfile("work", "claude", false, 4*time.Hour) // autoApprove = false

	profilesDir := filepath.Join(aimDir, "profiles")
	workDir := filepath.Join(profilesDir, "work", ".claude")
	_ = os.MkdirAll(workDir, 0700)
	_ = os.WriteFile(filepath.Join(workDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"secret-token"}}`), 0600)

	server := NewServer(store, profilesDir, "alice-node", 4319)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	client := NewClient(4319, nil)
	client.baseURLOverride = ts.URL

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	resp, err := client.RequestLease(ctx, "127.0.0.1", "work", "claude", 2)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if resp.Status != "pending" || resp.RequestID == "" {
		t.Fatalf("expected status pending with request ID, got: %+v", resp)
	}

	// Verify request is listed in pending
	pending := server.GetPendingRequests()
	if len(pending) != 1 || pending[0].RequestID != resp.RequestID {
		t.Fatalf("expected 1 pending request, got %+v", pending)
	}

	// Approve request
	approvedResp, err := server.ApproveRequest(resp.RequestID)
	if err != nil {
		t.Fatalf("failed to approve: %v", err)
	}
	if approvedResp.Status != "approved" || approvedResp.Payload == nil {
		t.Errorf("expected approved response with payload: %+v", approvedResp)
	}
}

func TestServerCodexCredentials(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	_ = store.SetGlobalMode("auto")
	_ = store.EnableProfile("office", "codex", true, 4*time.Hour)

	profilesDir := filepath.Join(aimDir, "profiles")
	officeCodexDir := filepath.Join(profilesDir, "office", ".codex")
	_ = os.MkdirAll(officeCodexDir, 0700)
	_ = os.WriteFile(filepath.Join(officeCodexDir, "auth.json"), []byte(fakeCodexLogin), 0600)
	_ = os.WriteFile(filepath.Join(officeCodexDir, "config.toml"), []byte(`model = "o3-mini"`), 0600)

	server := NewServer(store, profilesDir, "bob-node", 4319)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	client := NewClient(4319, nil)
	client.baseURLOverride = ts.URL

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	resp, err := client.RequestLease(ctx, "127.0.0.1", "office", "codex", 2)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if resp.Status != "approved" || resp.Payload == nil {
		t.Fatalf("expected approved response with payload: %+v", resp)
	}
	if _, ok := resp.Payload.Files[".codex/auth.json"]; !ok {
		t.Errorf("expected .codex/auth.json in files, got: %+v", resp.Payload.Files)
	}
	if _, ok := resp.Payload.Files[".codex/config.toml"]; ok {
		t.Errorf("expected .codex/config.toml to stay with the lender, got: %+v", resp.Payload.Files)
	}
}

func TestServerGlobalModeOffEnforcement(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	_ = store.SetGlobalMode("off") // Explicitly OFF
	_ = store.EnableProfile("office", "codex", true, 4*time.Hour)

	profilesDir := filepath.Join(aimDir, "profiles")
	server := NewServer(store, profilesDir, "bob-node", 4319)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	client := NewClient(4319, nil)
	client.baseURLOverride = ts.URL

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Should be rejected with 403 Forbidden
	_, err := client.RequestLease(ctx, "127.0.0.1", "office", "codex", 2)
	if err == nil {
		t.Fatalf("expected lease request to fail when global mode is off, but succeeded")
	}

	// Should advertise 0 profiles via ping
	disc := NewDiscovery(store, 4319)
	peer, err := disc.PingPeerWithURL(ctx, ts.URL)
	if err != nil {
		t.Fatalf("ping failed: %v", err)
	}
	if len(peer.Profiles) != 0 || len(peer.SharedProfiles) != 0 {
		t.Fatalf("expected 0 profiles when global mode is off, got %d profiles, %d shared", len(peer.Profiles), len(peer.SharedProfiles))
	}
}

func TestSchedulePolicyActive(t *testing.T) {
	now := time.Now()
	// Schedule from 1 hour ago to 1 hour in the future
	startH := (now.Hour() - 1 + 24) % 24
	endH := (now.Hour() + 1) % 24
	sp := SchedulePolicy{
		Enabled:   true,
		Scope:     "global",
		Mode:      "auto",
		StartTime: fmt.Sprintf("%02d:00", startH),
		EndTime:   fmt.Sprintf("%02d:00", endH),
	}
	if !sp.IsActive(now) {
		t.Errorf("expected schedule to be active at %v, got false", now)
	}

	// Inactive schedule (1 hour in future to 2 hours in future)
	futureStart := (now.Hour() + 1) % 24
	futureEnd := (now.Hour() + 2) % 24
	spFuture := SchedulePolicy{
		Enabled:   true,
		Scope:     "global",
		Mode:      "auto",
		StartTime: fmt.Sprintf("%02d:00", futureStart),
		EndTime:   fmt.Sprintf("%02d:00", futureEnd),
	}
	if spFuture.IsActive(now) {
		t.Errorf("expected future schedule to be inactive, got true")
	}

	// Continuous calendar interval spanning multiple days (e.g. yesterday 09:00 to tomorrow 18:00)
	spCalendarSpan := SchedulePolicy{
		Enabled:   true,
		Scope:     "global",
		Mode:      "auto",
		StartDate: now.Add(-24 * time.Hour).Format("2006-01-02"),
		EndDate:   now.Add(24 * time.Hour).Format("2006-01-02"),
		StartTime: "09:00",
		EndTime:   "18:00",
	}
	if !spCalendarSpan.IsActive(now) {
		t.Errorf("expected multi-day calendar span to remain active continuously, got false")
	}

	// Past calendar interval
	spCalendarExpired := SchedulePolicy{
		Enabled:   true,
		Scope:     "global",
		Mode:      "auto",
		StartDate: now.Add(-48 * time.Hour).Format("2006-01-02"),
		EndDate:   now.Add(-24 * time.Hour).Format("2006-01-02"),
		StartTime: "09:00",
		EndTime:   "18:00",
	}
	if spCalendarExpired.IsActive(now) {
		t.Errorf("expected past calendar span to be inactive, got true")
	}
}

func TestServerApproveRequiresLocalhost(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	_ = store.SetGlobalMode("request")
	_ = store.EnableProfile("work", "claude", false, 4*time.Hour)

	profilesDir := filepath.Join(aimDir, "profiles")
	server := NewServer(store, profilesDir, "alice-node", 4319)

	// Simulate remote request by setting RemoteAddr to a non-localhost IP
	req := httptest.NewRequest("POST", "/api/share/approve", strings.NewReader(`{"request_id":"req_123"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.168.1.100:54321" // Remote peer on network
	w := httptest.NewRecorder()

	server.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for remote caller to /api/share/approve, got %d", w.Code)
	}

	// CSRF rejection: local caller with text/plain (simple CORS) must be rejected
	csrfReq := httptest.NewRequest("POST", "/api/share/approve", strings.NewReader(`{"request_id":"req_123"}`))
	csrfReq.Header.Set("Content-Type", "text/plain")
	csrfReq.RemoteAddr = "127.0.0.1:54321"
	csrfReq.Host = "localhost:4319"
	csrfW := httptest.NewRecorder()
	server.Handler().ServeHTTP(csrfW, csrfReq)
	if csrfW.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for text/plain CSRF bypass, got %d", csrfW.Code)
	}

	// CSRF rejection: cross-origin Origin header must be rejected
	originReq := httptest.NewRequest("POST", "/api/share/approve", strings.NewReader(`{"request_id":"req_123"}`))
	originReq.Header.Set("Content-Type", "application/json")
	originReq.Header.Set("Origin", "https://malicious-website.com")
	originReq.RemoteAddr = "127.0.0.1:54321"
	originReq.Host = "localhost:4319"
	originW := httptest.NewRecorder()
	server.Handler().ServeHTTP(originW, originReq)
	if originW.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for malicious Origin, got %d", originW.Code)
	}

	// CSRF rejection: cross-site Sec-Fetch-Site must be rejected
	sfsReq := httptest.NewRequest("POST", "/api/share/approve", strings.NewReader(`{"request_id":"req_123"}`))
	sfsReq.Header.Set("Content-Type", "application/json")
	sfsReq.Header.Set("Sec-Fetch-Site", "cross-site")
	sfsReq.RemoteAddr = "127.0.0.1:54321"
	sfsReq.Host = "localhost:4319"
	sfsW := httptest.NewRecorder()
	server.Handler().ServeHTTP(sfsW, sfsReq)
	if sfsW.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for cross-site Sec-Fetch-Site, got %d", sfsW.Code)
	}

	// Verify legitimate local caller is allowed to attempt approve
	localReq := httptest.NewRequest("POST", "/api/share/approve", strings.NewReader(`{"request_id":"req_123"}`))
	localReq.Header.Set("Content-Type", "application/json")
	localReq.RemoteAddr = "127.0.0.1:54321"
	localReq.Host = "localhost:4319"
	localW := httptest.NewRecorder()
	server.Handler().ServeHTTP(localW, localReq)
	// Not found (404) because req_123 doesn't exist, but NOT forbidden (403)!
	if localW.Code != http.StatusNotFound {
		t.Errorf("expected 404 Not Found for local caller, got %d", localW.Code)
	}
}

func TestServerPollLeaseEndpoint(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	_ = store.SetGlobalMode("request")
	_ = store.EnableProfile("work", "claude", false, 4*time.Hour)

	profilesDir := filepath.Join(aimDir, "profiles")
	workDir := filepath.Join(profilesDir, "work", ".claude")
	_ = os.MkdirAll(workDir, 0700)
	_ = os.WriteFile(filepath.Join(workDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"secret-token"}}`), 0600)

	server := NewServer(store, profilesDir, "alice-node", 4319)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	client := NewClient(4319, nil)
	client.baseURLOverride = ts.URL

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// 1. Borrower requests lease (returns pending)
	resp, err := client.RequestLease(ctx, "127.0.0.1", "work", "claude", 2)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if resp.Status != "pending" {
		t.Fatalf("expected pending, got %s", resp.Status)
	}

	// 2. Poll while still pending
	pollResp, err := client.PollLease(ctx, "127.0.0.1", resp.RequestID)
	if err != nil {
		t.Fatalf("poll failed: %v", err)
	}
	if pollResp.Status != "pending" {
		t.Errorf("expected poll status pending, got %s", pollResp.Status)
	}

	// 3. Host approves request
	approved, err := server.ApproveRequest(resp.RequestID)
	if err != nil {
		t.Fatalf("failed to approve: %v", err)
	}
	if approved.Status != "approved" {
		t.Fatalf("expected approved, got %s", approved.Status)
	}

	// 4. Poll after approval -> returns approved lease with credentials!
	pollApproved, err := client.PollLease(ctx, "127.0.0.1", resp.RequestID)
	if err != nil {
		t.Fatalf("poll failed after approval: %v", err)
	}
	if pollApproved.Status != "approved" || pollApproved.Payload == nil {
		t.Fatalf("expected approved with payload, got: %+v", pollApproved)
	}
	if _, ok := pollApproved.Payload.Files[".claude/.credentials.json"]; !ok {
		t.Errorf("expected credential file in poll payload")
	}
}

func TestServerDenyRequestRejectionDoesNotHideApproval(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	_ = store.SetGlobalMode("request")
	profilesDir := t.TempDir()

	profileDir := filepath.Join(profilesDir, "work", ".claude")
	_ = os.MkdirAll(profileDir, 0700)
	_ = os.WriteFile(filepath.Join(profileDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"valid"}}`), 0600)

	_ = store.EnableProfile("work", "claude", false, 4*time.Hour)

	server := NewServer(store, profilesDir, "host-node", 0)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	client := NewClient(0, nil)
	client.baseURLOverride = ts.URL
	ctx := context.Background()

	// 1. Borrower requests lease (pending)
	resp, err := client.RequestLease(ctx, "127.0.0.1", "work", "claude", 2)
	if err != nil || resp.Status != "pending" {
		t.Fatalf("request failed: %v, resp: %+v", err, resp)
	}

	// 2. Host approves request
	approved, err := server.ApproveRequest(resp.RequestID)
	if err != nil || approved.Status != "approved" {
		t.Fatalf("approval failed: %v", err)
	}

	// 3. Simulate daemon restart with fresh memory state pointing to the same store
	server2 := NewServer(store, profilesDir, "host-node", 0)
	ts2 := httptest.NewServer(server2.Handler())
	defer ts2.Close()

	client2 := NewClient(0, nil)
	client2.baseURLOverride = ts2.URL

	// 4. Calling DenyRequest on already-approved request must fail
	err = server2.DenyRequest(resp.RequestID)
	if err == nil {
		t.Fatalf("expected DenyRequest to fail on already approved request, but it succeeded")
	}

	// 5. Poll on server2 must still return approved, not falsely marked denied
	pollResp, err := client2.PollLease(ctx, "127.0.0.1", resp.RequestID)
	if err != nil {
		t.Fatalf("poll failed: %v", err)
	}
	if pollResp.Status != "approved" {
		t.Fatalf("expected poll status approved after rejected denial, got %s", pollResp.Status)
	}
}

func TestIsPrivateOrVPNIP(t *testing.T) {
	tests := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:4319", true},
		{"[::1]:4319", true},
		{"localhost:4319", true},
		{"10.8.19.251:4319", true},
		{"10.8.16.9:54321", true},
		{"192.168.1.50:4319", true},
		{"172.16.0.10:4319", true},
		{"100.64.1.2:4319", true},
		{"[fe80::1]:4319", true},
		{"[fe80::1%en0]:4319", true},
		{"[fe80::20c:29ff:fe4a:3b21%utun4]:51234", true},
		{"[fc00::1]:4319", true},
		{"8.8.8.8:4319", false},
		{"1.1.1.1:80", false},
		{"[2001:4860:4860::8888]:4319", false},
	}

	for _, tt := range tests {
		got := isPrivateOrVPNIP(tt.addr)
		if got != tt.want {
			t.Errorf("isPrivateOrVPNIP(%q) = %v, want %v", tt.addr, got, tt.want)
		}
	}
}

func TestPackageProfileCredentials_AgentScoping(t *testing.T) {
	profilesDir := t.TempDir()
	profDir := filepath.Join(profilesDir, "multi-agent")

	// Set up credentials for Claude, Codex, and Agy
	_ = os.MkdirAll(filepath.Join(profDir, ".claude"), 0700)
	_ = os.WriteFile(filepath.Join(profDir, ".claude", ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"claude-secret"}}`), 0600)

	_ = os.MkdirAll(filepath.Join(profDir, ".codex"), 0700)
	_ = os.WriteFile(filepath.Join(profDir, ".codex", "auth.json"), []byte(fakeCodexLogin), 0600)

	_ = os.MkdirAll(filepath.Join(profDir, ".gemini", "antigravity-cli"), 0700)
	_ = os.WriteFile(filepath.Join(profDir, ".gemini", "antigravity-cli", "antigravity-oauth-token"), []byte(`{"access_token":"agy-secret"}`), 0600)

	// 1. When agent == "claude" is requested, ONLY Claude credentials should be packaged
	payloadClaude, err := PackageProfileCredentials(profilesDir, "multi-agent", "claude")
	if err != nil {
		t.Fatalf("PackageProfileCredentials claude failed: %v", err)
	}
	if _, ok := payloadClaude.Files[".claude/.credentials.json"]; !ok {
		t.Errorf("expected claude credentials in payload")
	}
	if _, ok := payloadClaude.Files[".codex/auth.json"]; ok {
		t.Errorf("CRIT-1 failure: codex credentials leaked when only claude was requested!")
	}
	if _, ok := payloadClaude.Files[".gemini/antigravity-cli/antigravity-oauth-token"]; ok {
		t.Errorf("CRIT-1 failure: agy credentials leaked when only claude was requested!")
	}

	// 2. When agent == "codex" is requested, ONLY Codex credentials should be packaged
	payloadCodex, err := PackageProfileCredentials(profilesDir, "multi-agent", "codex")
	if err != nil {
		t.Fatalf("PackageProfileCredentials codex failed: %v", err)
	}
	if _, ok := payloadCodex.Files[".codex/auth.json"]; !ok {
		t.Errorf("expected codex credentials in payload")
	}
	if _, ok := payloadCodex.Files[".claude/.credentials.json"]; ok {
		t.Errorf("CRIT-1 failure: claude credentials leaked when only codex was requested!")
	}

	// 3. When agent == "all" is requested, ALL credentials should be packaged
	payloadAll, err := PackageProfileCredentials(profilesDir, "multi-agent", "all")
	if err != nil {
		t.Fatalf("PackageProfileCredentials all failed: %v", err)
	}
	if _, ok := payloadAll.Files[".claude/.credentials.json"]; !ok {
		t.Errorf("expected claude credentials in 'all' payload")
	}
	if _, ok := payloadAll.Files[".codex/auth.json"]; !ok {
		t.Errorf("expected codex credentials in 'all' payload")
	}
	if _, ok := payloadAll.Files[".gemini/antigravity-cli/antigravity-oauth-token"]; !ok {
		t.Errorf("expected agy credentials in 'all' payload")
	}
}

func TestServer_LeaseCryptographicSigning(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	_ = store.SetGlobalMode("auto")
	_ = store.EnableProfile("work", "claude", true, 4*time.Hour)

	profilesDir := filepath.Join(aimDir, "profiles")
	workDir := filepath.Join(profilesDir, "work", ".claude")
	_ = os.MkdirAll(workDir, 0700)
	_ = os.WriteFile(filepath.Join(workDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"secret-token"}}`), 0600)

	server := NewServer(store, profilesDir, "alice-node", 4319)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	// 1. Verify server loaded/generated keypair
	pubKey := server.PublicKey()
	if len(pubKey) != 32 {
		t.Fatalf("expected 32-byte public key on server, got %d", len(pubKey))
	}

	client := NewClient(4319, nil)
	client.baseURLOverride = ts.URL

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	resp, err := client.RequestLease(ctx, "127.0.0.1", "work", "claude", 2)
	if err != nil {
		t.Fatalf("RequestLease failed: %v", err)
	}

	if resp.Signature == "" {
		t.Fatalf("expected non-empty Signature on LeaseResponse")
	}
	if resp.LenderNodeID != "alice-node" {
		t.Errorf("expected LenderNodeID alice-node, got %q", resp.LenderNodeID)
	}

	borrowerID, _ := os.Hostname()
	if borrowerID == "" {
		borrowerID = "local-node"
	}
	expStr := resp.ExpiresAt.UTC().Format(time.RFC3339)
	valid := VerifyLeaseSignature(pubKey, resp.LeaseID, "alice-node", borrowerID, "work", "claude", expStr, resp.Signature)
	if !valid {
		t.Errorf("expected auto-approved lease signature to verify successfully")
	}

	// Verify granted leases record signature
	leases := store.GetGrantedLeases()
	if len(leases) == 0 {
		t.Fatalf("expected granted lease to be recorded")
	}
	gl := leases[0]
	if gl.Signature != resp.Signature {
		t.Errorf("expected GrantedLease to record signature %q, got %q", resp.Signature, gl.Signature)
	}
	if gl.LenderNodeID != "alice-node" {
		t.Errorf("expected GrantedLease to record lender node ID alice-node, got %q", gl.LenderNodeID)
	}
}

func TestServer_HandleNotifyRevoke_Security(t *testing.T) {
	tempDir := t.TempDir()
	store := NewStore(tempDir)
	defer store.Close()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	profilesDir := filepath.Join(tempDir, "profiles")
	profDir := filepath.Join(profilesDir, "lender-peer:testprof")
	if err := os.MkdirAll(profDir, 0700); err != nil {
		t.Fatal(err)
	}

	leaseID := "ls_revoke_sec_123"
	meta := LeaseMeta{
		LeaseID:        leaseID,
		SourcePeer:     "lender-peer",
		LenderNodeID:   "lender-peer",
		SourceProfile:  "testprof",
		Agent:          "claude",
		GrantedAt:      time.Now(),
		ExpiresAt:      time.Now().Add(2 * time.Hour),
		LastVerifiedAt: time.Now(),
		Revoked:        false,
	}
	metaBytes, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(filepath.Join(profDir, ".aim-lease.json"), metaBytes, 0600); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(store, profilesDir, "borrower-host", 0)

	// 1. Non-private IP -> 403 Forbidden
	reqPublic := httptest.NewRequest("POST", "/api/share/lease/revoke", strings.NewReader(`{"lease_id":"ls_revoke_sec_123"}`))
	reqPublic.RemoteAddr = "8.8.8.8:12345"
	wPublic := httptest.NewRecorder()
	srv.handleNotifyRevoke(wPublic, reqPublic)
	if wPublic.Code != http.StatusForbidden {
		t.Errorf("expected 403 for public IP, got %d", wPublic.Code)
	}

	// 2. Unpinned lender key -> 403 Forbidden
	reqUnpinned := httptest.NewRequest("POST", "/api/share/lease/revoke", strings.NewReader(`{"lease_id":"ls_revoke_sec_123"}`))
	reqUnpinned.RemoteAddr = "127.0.0.1:54321"
	reqUnpinned.Host = "localhost:4319"
	wUnpinned := httptest.NewRecorder()
	srv.handleNotifyRevoke(wUnpinned, reqUnpinned)
	if wUnpinned.Code != http.StatusForbidden || !strings.Contains(wUnpinned.Body.String(), "not pinned") {
		t.Errorf("expected 403 for unpinned lender key, got %d: %s", wUnpinned.Code, wUnpinned.Body.String())
	}

	// Pin lender public key
	_ = store.SavePeer(PeerInfo{
		ID:        "lender-peer",
		HostName:  "lender-peer",
		PublicKey: pub,
	})

	// 3. Missing signature -> 403 Forbidden
	reqMissingSig := httptest.NewRequest("POST", "/api/share/lease/revoke", strings.NewReader(`{"lease_id":"ls_revoke_sec_123"}`))
	reqMissingSig.RemoteAddr = "127.0.0.1:54321"
	reqMissingSig.Host = "localhost:4319"
	wMissingSig := httptest.NewRecorder()
	srv.handleNotifyRevoke(wMissingSig, reqMissingSig)
	if wMissingSig.Code != http.StatusForbidden || !strings.Contains(wMissingSig.Body.String(), "invalid or missing") {
		t.Errorf("expected 403 for missing signature, got %d: %s", wMissingSig.Code, wMissingSig.Body.String())
	}

	// 4. Invalid / tampered signature -> 403 Forbidden
	reqBadSig := httptest.NewRequest("POST", "/api/share/lease/revoke", strings.NewReader(`{"lease_id":"ls_revoke_sec_123","signature":"deadbeef1234"}`))
	reqBadSig.RemoteAddr = "127.0.0.1:54321"
	reqBadSig.Host = "localhost:4319"
	wBadSig := httptest.NewRecorder()
	srv.handleNotifyRevoke(wBadSig, reqBadSig)
	if wBadSig.Code != http.StatusForbidden {
		t.Errorf("expected 403 for invalid signature, got %d", wBadSig.Code)
	}

	// 5. Valid signature -> 200 OK and lease marked revoked
	validSig := SignRevocation(priv, leaseID, "lender-peer")
	validBody := fmt.Sprintf(`{"lease_id":"%s","signature":"%s"}`, leaseID, validSig)
	reqValid := httptest.NewRequest("POST", "/api/share/lease/revoke", strings.NewReader(validBody))
	reqValid.RemoteAddr = "127.0.0.1:54321"
	reqValid.Host = "localhost:4319"
	wValid := httptest.NewRecorder()
	srv.handleNotifyRevoke(wValid, reqValid)
	if wValid.Code != http.StatusOK {
		t.Errorf("expected 200 OK for valid revocation signature, got %d: %s", wValid.Code, wValid.Body.String())
	}

	// Verify on-disk lease metadata is revoked
	mgr := NewLeaseManager(profilesDir)
	updatedMeta, err := mgr.GetLeaseMeta("lender-peer:testprof")
	if err != nil {
		t.Fatalf("failed to read lease meta: %v", err)
	}
	if !updatedMeta.Revoked {
		t.Errorf("expected lease to be marked revoked on disk")
	}
}

func TestServer_HandleNotifyRevoke_FailClosedWithoutStoreOrKnownLease(t *testing.T) {
	profilesDir := filepath.Join(t.TempDir(), "profiles")
	profDir := filepath.Join(profilesDir, "lender-peer:testprof")
	if err := os.MkdirAll(profDir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := LeaseMeta{
		LeaseID:        "ls_nil_store_123",
		SourcePeer:     "lender-peer",
		LenderNodeID:   "lender-peer",
		SourceProfile:  "testprof",
		Agent:          "claude",
		GrantedAt:      time.Now(),
		ExpiresAt:      time.Now().Add(2 * time.Hour),
		LastVerifiedAt: time.Now(),
	}
	metaBytes, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(filepath.Join(profDir, ".aim-lease.json"), metaBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Nil store must fail closed (403) and keep lease unrevoked.
	srvNil := NewServer(nil, profilesDir, "borrower-host", 0)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/lease/revoke", strings.NewReader(`{"lease_id":"ls_nil_store_123"}`))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "localhost:4319"
	w := httptest.NewRecorder()
	srvNil.handleNotifyRevoke(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when share store is nil, got %d: %s", w.Code, w.Body.String())
	}

	mgr := NewLeaseManager(profilesDir)
	gotMeta, err := mgr.GetLeaseMeta("lender-peer:testprof")
	if err != nil || gotMeta.Revoked {
		t.Fatalf("expected lease to stay unrevoked when store is nil, err=%v revoked=%v", err, gotMeta != nil && gotMeta.Revoked)
	}

	// Non-nil store must also reject unknown lease IDs with 403.
	store := NewStore(t.TempDir())
	defer func() { _ = store.Close() }()
	srv := NewServer(store, profilesDir, "borrower-host", 0)
	reqUnknown := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/lease/revoke", strings.NewReader(`{"lease_id":"ls_does_not_exist"}`))
	reqUnknown.RemoteAddr = "127.0.0.1:54321"
	reqUnknown.Host = "localhost:4319"
	wUnknown := httptest.NewRecorder()
	srv.handleNotifyRevoke(wUnknown, reqUnknown)
	if wUnknown.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unknown lease ID, got %d: %s", wUnknown.Code, wUnknown.Body.String())
	}
}

func TestServer_HandleRequest_RespectsRequestedAgent(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	defer func() { _ = store.Close() }()

	profilesDir := filepath.Join(aimDir, "profiles")
	profDir := filepath.Join(profilesDir, "shared")
	if err := os.MkdirAll(filepath.Join(profDir, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(profDir, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profDir, ".claude", ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"claude-secret"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profDir, ".codex", "auth.json"), []byte(fakeCodexLogin), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := store.SetGlobalMode("auto"); err != nil {
		t.Fatal(err)
	}
	if err := store.EnableProfile("shared", "all", true, 2*time.Hour); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(store, profilesDir, "host-node", 0)
	body := `{"requester_id":"borrower","profile_name":"shared","agent":"codex","requested_hours":2}`
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/request", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:50000"
	req.Host = "localhost:4319"
	w := httptest.NewRecorder()

	srv.handleRequest(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}

	var resp LeaseResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Agent != "codex" {
		t.Fatalf("expected resp.Agent='codex', got %q", resp.Agent)
	}
	if resp.Payload == nil || resp.Payload.Files[".codex/auth.json"] == "" {
		t.Fatalf("expected .codex/auth.json in payload, got %+v", resp.Payload)
	}
	if _, hasClaude := resp.Payload.Files[".claude/.credentials.json"]; hasClaude {
		t.Fatalf("expected claude credentials NOT to be packaged for codex-only request")
	}
}

func TestServer_ApproveRequest_AtomicGrantRollback(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	defer func() { _ = store.Close() }()

	profilesDir := filepath.Join(aimDir, "profiles")
	workCodex := filepath.Join(profilesDir, "work", ".codex")
	if err := os.MkdirAll(workCodex, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workCodex, "auth.json"), []byte(`{"tokens":{"access_token":"tok"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	const reqID = "req_atomic_1"
	if err := store.SaveShareRequest(ShareRequestRecord{
		ID:             reqID,
		Direction:      "incoming",
		PeerID:         "borrower-1",
		PeerIP:         "100.64.0.2",
		ProfileName:    "work",
		Agent:          "codex",
		RequestedHours: 2,
		Status:         "pending",
		ExpiresAt:      time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// Make granted.json overwrite fail atomically (point grantedFile to an occupied directory).
	store.grantedFile = t.TempDir()
	srv := NewServer(store, profilesDir, "lender-1", 0)

	if _, err := srv.ApproveRequest(reqID); err == nil {
		t.Fatal("expected ApproveRequest to fail when granted lease persistence fails")
	}
	rec, err := store.GetShareRequest(reqID)
	if err != nil {
		t.Fatalf("GetShareRequest: %v", err)
	}
	if rec.Status != "pending" || rec.LeaseID != "" {
		t.Fatalf("expected request %s to remain pending after grant failure, got status=%q lease=%q", reqID, rec.Status, rec.LeaseID)
	}
}

func TestServer_HandlePing_DoesNotReflectHostHeader(t *testing.T) {
	store := NewStore(t.TempDir())
	defer func() { _ = store.Close() }()
	srv := NewServer(store, t.TempDir(), "lender-node", 4319)

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/share/ping", nil)
	req.Host = "198.51.100.77:9999"
	req.RemoteAddr = "127.0.0.1:54321"
	w := httptest.NewRecorder()
	srv.handlePing(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}
	var pr PingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &pr); err != nil {
		t.Fatalf("decode PingResponse: %v", err)
	}
	if strings.Contains(pr.VPNIP, "198.51.100.77") || strings.Contains(pr.VPNIP, "9999") {
		t.Fatalf("handlePing reflected untrusted Host header in VPNIP: %q", pr.VPNIP)
	}
}

func TestServer_HandlePoll_EvictsRevokedApprovedResult(t *testing.T) {
	store := NewStore(t.TempDir())
	defer func() { _ = store.Close() }()
	srv := NewServer(store, t.TempDir(), "lender-1", 0)

	const reqID = "req_evict_1"
	const leaseID = "ls_evict_1"
	if err := store.SaveGrantedLease(GrantedLease{
		LeaseID:     leaseID,
		ProfileName: "work",
		Agent:       "codex",
		ExpiresAt:   time.Now().Add(time.Hour),
		Revoked:     true,
	}); err != nil {
		t.Fatal(err)
	}
	srv.approvedResults[reqID] = &LeaseResponse{
		Status:    "approved",
		LeaseID:   leaseID,
		ExpiresAt: time.Now().Add(time.Hour),
		Payload:   &SharePayload{Files: map[string]string{".codex/auth.json": "c2VjcmV0"}},
	}

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/share/poll?request_id="+reqID, nil)
	req.RemoteAddr = "127.0.0.1:50001"
	req.Host = "localhost:4319"
	w := httptest.NewRecorder()
	srv.handlePoll(w, req)

	if w.Code != http.StatusGone {
		t.Fatalf("expected 410 Gone, got %d", w.Code)
	}
	srv.pendingMu.Lock()
	_, stillPresent := srv.approvedResults[reqID]
	srv.pendingMu.Unlock()
	if stillPresent {
		t.Fatalf("expected revoked approvedResult %q to be evicted from memory", reqID)
	}
}

func TestServer_ApproveRequest_FailsWhenApprovedCredentialsMissing(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	defer func() { _ = store.Close() }()
	profilesDir := filepath.Join(aimDir, "profiles")

	const reqID = "req_missing_creds"
	const leaseID = "ls_missing_creds"
	if err := store.SaveShareRequest(ShareRequestRecord{
		ID:          reqID,
		Direction:   "incoming",
		PeerID:      "borrower-1",
		ProfileName: "deleted-prof",
		Agent:       "codex",
		Status:      "approved",
		LeaseID:     leaseID,
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveGrantedLease(GrantedLease{
		LeaseID:     leaseID,
		ProfileName: "deleted-prof",
		Agent:       "codex",
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(store, profilesDir, "lender-1", 0)
	if _, err := srv.ApproveRequest(reqID); err == nil {
		t.Fatalf("expected ApproveRequest to return error when credentials cannot be packaged")
	}
}

func TestServer_SetKeypair_ConcurrentAccess(t *testing.T) {
	store := NewStore(t.TempDir())
	defer func() { _ = store.Close() }()
	srv := NewServer(store, t.TempDir(), "node-1", 0)
	pub, priv, err := EnsureNodeKeypair(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			srv.SetKeypair(pub, priv)
		}
	}()
	for range 200 {
		_ = srv.PublicKey()
		_ = srv.PrivateKey()
	}
	<-done
}

func TestServer_RequireLocalAdmin_CSRFGuards(t *testing.T) {
	tests := []struct {
		name        string
		remoteAddr  string
		contentType string
		origin      string
		referer     string
		secFetch    string
		wantErr     bool
	}{
		{name: "valid loopback json", remoteAddr: "127.0.0.1:5000", contentType: "application/json", origin: "http://localhost:4318", secFetch: "same-origin"},
		{name: "rejects non-loopback", remoteAddr: "10.0.0.5:5000", contentType: "application/json", wantErr: true},
		{name: "rejects text/plain content type", remoteAddr: "127.0.0.1:5000", contentType: "text/plain", wantErr: true},
		{name: "rejects foreign origin", remoteAddr: "127.0.0.1:5000", contentType: "application/json", origin: "https://evil.example", wantErr: true},
		{name: "rejects foreign referer", remoteAddr: "127.0.0.1:5000", contentType: "application/json", referer: "https://evil.example/page", wantErr: true},
		{name: "rejects cross-site sec-fetch-site", remoteAddr: "127.0.0.1:5000", contentType: "application/json", secFetch: "cross-site", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/admin", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.referer != "" {
				req.Header.Set("Referer", tc.referer)
			}
			if tc.secFetch != "" {
				req.Header.Set("Sec-Fetch-Site", tc.secFetch)
			}
			err := requireLocalAdmin(req)
			if tc.wantErr && err == nil {
				t.Errorf("expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestServer_CallerMatchesGrantedBorrower(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		granted    *GrantedLease
		claimedID  string
		want       bool
	}{
		{name: "nil granted lease", remoteAddr: "100.64.0.2:1234", granted: nil, want: false},
		{name: "matching VPN IP", remoteAddr: "100.64.0.2:1234", granted: &GrantedLease{BorrowerIP: "100.64.0.2"}, want: true},
		{name: "mismatched VPN IP", remoteAddr: "100.64.0.9:1234", granted: &GrantedLease{BorrowerIP: "100.64.0.2"}, want: false},
		{name: "loopback matching borrower id", remoteAddr: "127.0.0.1:1234", granted: &GrantedLease{BorrowerIP: "127.0.0.1", BorrowerID: "peer-a"}, claimedID: "peer-a", want: true},
		{name: "loopback mismatched borrower id", remoteAddr: "127.0.0.1:1234", granted: &GrantedLease{BorrowerIP: "127.0.0.1", BorrowerID: "peer-a"}, claimedID: "peer-b", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := callerMatchesGrantedBorrower(tc.remoteAddr, tc.granted, tc.claimedID); got != tc.want {
				t.Errorf("callerMatchesGrantedBorrower = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestServer_HandleLeaseStatus_And_HandleCancel(t *testing.T) {
	aimDir := t.TempDir()
	store := NewStore(aimDir)
	defer func() { _ = store.Close() }()
	profilesDir := filepath.Join(aimDir, "profiles")
	srv := NewServer(store, profilesDir, "host-1", 0)

	if err := store.SaveGrantedLease(GrantedLease{
		LeaseID:     "ls_active",
		ProfileName: "work",
		Agent:       "codex",
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveGrantedLease(GrantedLease{
		LeaseID:     "ls_revoked",
		ProfileName: "work",
		Agent:       "codex",
		ExpiresAt:   time.Now().Add(time.Hour),
		Revoked:     true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveGrantedLease(GrantedLease{
		LeaseID:     "ls_expired",
		ProfileName: "work",
		Agent:       "codex",
		ExpiresAt:   time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// On-disk borrowed lease fallback
	borrowedDir := filepath.Join(profilesDir, "peer-a:work")
	if err := os.MkdirAll(borrowedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	metaBytes, _ := json.Marshal(LeaseMeta{LeaseID: "ls_disk", ExpiresAt: time.Now().Add(time.Hour)})
	if err := os.WriteFile(filepath.Join(borrowedDir, ".aim-lease.json"), metaBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	statusCases := []struct {
		name       string
		leaseID    string
		wantActive bool
		wantRev    bool
		wantExp    bool
	}{
		{name: "active granted", leaseID: "ls_active", wantActive: true},
		{name: "revoked granted", leaseID: "ls_revoked", wantRev: true},
		{name: "expired granted", leaseID: "ls_expired", wantExp: true},
		{name: "borrowed on disk", leaseID: "ls_disk", wantActive: true},
		{name: "unknown lease", leaseID: "ls_missing", wantRev: true, wantExp: true},
	}
	for _, tc := range statusCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/share/lease/status?lease_id="+tc.leaseID, nil)
			req.RemoteAddr = "127.0.0.1:50000"
			req.Host = "localhost:4319"
			w := httptest.NewRecorder()
			srv.handleLeaseStatus(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
			}
			var resp LeaseStatusResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Active != tc.wantActive || resp.Revoked != tc.wantRev || resp.Expired != tc.wantExp {
				t.Errorf("got %+v, want active=%v revoked=%v expired=%v", resp, tc.wantActive, tc.wantRev, tc.wantExp)
			}
		})
	}

	// Cancel: reject public IP, bad JSON, and cancel a pending request
	reqPub := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/cancel", strings.NewReader(`{"request_id":"req_1"}`))
	reqPub.RemoteAddr = "203.0.113.10:50000"
	wPub := httptest.NewRecorder()
	srv.handleCancel(wPub, reqPub)
	if wPub.Code != http.StatusForbidden {
		t.Errorf("expected 403 for public IP cancel, got %d", wPub.Code)
	}

	if err := store.SaveShareRequest(ShareRequestRecord{
		ID:          "req_cancel_ok",
		Direction:   "incoming",
		PeerID:      "peer-x",
		ProfileName: "work",
		Agent:       "codex",
		Status:      "pending",
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	reqCancel := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/cancel", strings.NewReader(`{"request_id":"req_cancel_ok"}`))
	reqCancel.RemoteAddr = "127.0.0.1:50000"
	reqCancel.Host = "localhost:4319"
	wCancel := httptest.NewRecorder()
	srv.handleCancel(wCancel, reqCancel)
	if wCancel.Code != http.StatusOK || !strings.Contains(wCancel.Body.String(), `"ok":true`) {
		t.Fatalf("expected cancel ok:true, got %d: %s", wCancel.Code, wCancel.Body.String())
	}
}

func TestServer_HandleNotifyRelease_RejectsSpoofedCallerAndUnknownLease(t *testing.T) {
	store := NewStore(t.TempDir())
	defer func() { _ = store.Close() }()
	srv := NewServer(store, t.TempDir(), "lender-node", 4319)

	now := time.Now()
	if err := store.SaveGrantedLease(GrantedLease{
		LeaseID:     "ls_release_auth",
		ProfileName: "work",
		Agent:       "codex",
		BorrowerID:  "bob-mac",
		BorrowerIP:  "10.8.0.2",
		GrantedAt:   now,
		ExpiresAt:   now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// Unknown lease fails closed with 403
	reqUnknown := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/lease/release", strings.NewReader(`{"lease_id":"ls_unknown","borrower_id":"bob-mac"}`))
	reqUnknown.RemoteAddr = "10.8.0.2:4444"
	wUnknown := httptest.NewRecorder()
	srv.handleNotifyRelease(wUnknown, reqUnknown)
	if wUnknown.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unknown lease, got %d", wUnknown.Code)
	}

	// Different borrower IP claiming bob-mac's borrower_id fails with 403
	reqSpoof := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/lease/release", strings.NewReader(`{"lease_id":"ls_release_auth","borrower_id":"bob-mac"}`))
	reqSpoof.RemoteAddr = "10.8.0.99:5555"
	wSpoof := httptest.NewRecorder()
	srv.handleNotifyRelease(wSpoof, reqSpoof)
	if wSpoof.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for spoofed borrower IP, got %d", wSpoof.Code)
	}

	// Matching borrower IP succeeds and revokes lease
	reqOK := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/lease/release", strings.NewReader(`{"lease_id":"ls_release_auth","borrower_id":"bob-mac"}`))
	reqOK.RemoteAddr = "10.8.0.2:5556"
	wOK := httptest.NewRecorder()
	srv.handleNotifyRelease(wOK, reqOK)
	if wOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for authorized borrower IP, got %d: %s", wOK.Code, wOK.Body.String())
	}
	if active := store.GetActiveGrantedLeases(); len(active) != 0 {
		t.Fatalf("expected lease to be revoked, got active=%+v", active)
	}
}

// Credentials of an agent that nobody asked for would leave the lender without a word to either side.
func TestServer_NeverLendsAnotherAgentThanTheOneAskedFor(t *testing.T) {
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")
	for _, autoApprove := range []bool{true, false} {
		for _, tt := range []struct{ asked, want string }{{"codex", ""}, {"claude", "claude"}, {"", "claude"}} {
			t.Run(fmt.Sprintf("auto=%v agent=%q", autoApprove, tt.asked), func(t *testing.T) {
				srv, store := newLenderNode(t, autoApprove)
				writeProfileFiles(t, filepath.Join(srv.profilesDir, "work"), map[string]string{".codex/auth.json": fakeCodexLogin})
				if err := store.EnableProfileFor("work", "claude", autoApprove, 4*time.Hour); err != nil {
					t.Fatal(err)
				}
				body := fmt.Sprintf(`{"requester_id":"borrower","profile_name":"work","agent":%q,"requested_hours":2}`, tt.asked)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/share/request", strings.NewReader(body))
				req.RemoteAddr, req.Host = "127.0.0.1:50000", "localhost:4319"
				w := httptest.NewRecorder()
				srv.handleRequest(w, req)
				var resp *LeaseResponse
				if w.Code == http.StatusOK {
					resp = new(LeaseResponse)
					if err := json.Unmarshal(w.Body.Bytes(), resp); err != nil {
						t.Fatal(err)
					}
				}
				if resp != nil && resp.Status == "pending" {
					var err error
					if resp, err = srv.ApproveRequest(resp.RequestID); err != nil {
						resp = nil
					}
				}
				if tt.want == "" {
					if resp != nil || len(store.GetGrantedLeases()) != 0 {
						t.Fatalf("lent %+v", resp)
					}
					return
				}
				if resp == nil || resp.Agent != tt.want || !slices.Equal(DetectAgentsInFiles(resp.Payload.Files), []string{tt.want}) {
					t.Fatalf("got %d %s, want a lease for %s", w.Code, w.Body, tt.want)
				}
			})
		}
	}
}
