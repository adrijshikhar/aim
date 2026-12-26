package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aim-cli/aim/internal/share"
)

func TestBuildPeerShareURL_IPv4IPv6AndHostnames(t *testing.T) {
	cases := []struct {
		name  string
		addr  string
		want  string
		valid bool
	}{
		{name: "ipv4", addr: "100.64.0.1", want: "http://100.64.0.1:4319/api/share/lease/revoke", valid: true},
		{name: "ipv4_with_port", addr: "100.64.0.1:9999", want: "http://100.64.0.1:4319/api/share/lease/revoke", valid: true},
		{name: "ipv6_bare", addr: "fd7a:115c:a1e0::1", want: "http://[fd7a:115c:a1e0::1]:4319/api/share/lease/revoke", valid: true},
		{name: "ipv6_bracketed_with_port", addr: "[fd7a:115c:a1e0::1]:4319", want: "http://[fd7a:115c:a1e0::1]:4319/api/share/lease/revoke", valid: true},
		{name: "ipv6_zoned", addr: "fe80::1%en0", want: "http://[fe80::1]:4319/api/share/lease/revoke", valid: true},
		{name: "hostname", addr: "alice-mac.local", want: "http://alice-mac.local:4319/api/share/lease/revoke", valid: true},
		{name: "empty", addr: "   ", valid: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := buildPeerShareURL(tc.addr, "4319", "/api/share/lease/revoke", "")
			if ok != tc.valid {
				t.Fatalf("ok=%v, want %v (got=%q)", ok, tc.valid, got)
			}
			if tc.valid && got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEntryMatchesPeer_CanonicalHostEquality(t *testing.T) {
	shortPeer := share.PeerInfo{HostName: "mac.local", VPNIP: "100.64.0.5"}
	if entryMatchesPeer("macbook-pro:work", "other-peer", shortPeer) {
		t.Fatal("substring host match collision: 'mac' must not match 'macbook-pro:work'")
	}

	fullPeer := share.PeerInfo{HostName: "MacBook-Pro.local", VPNIP: "100.64.0.9"}
	if !entryMatchesPeer("macbook-pro:work", "", fullPeer) {
		t.Fatal("expected canonical peer prefix match for 'macbook-pro:work'")
	}
	if !entryMatchesPeer("other:work", "100.64.0.9", fullPeer) {
		t.Fatal("expected exact VPNIP match for sourcePeer")
	}
}

func FuzzParsePeerHost(f *testing.F) {
	for _, seed := range []string{"", "100.64.0.1", "100.64.0.1:4319", "::1", "[::1]:4319", "fe80::1%en0", "host.local:4319"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, addr string) {
		got, ok := buildPeerShareURL(addr, "4319", "/api/share/lease/status", "lease_id=ls_1")
		if ok {
			if _, err := url.Parse(got); err != nil {
				t.Fatalf("buildPeerShareURL(%q) produced unparseable URL %q: %v", addr, got, err)
			}
		}
	})
}

func TestExtractPeerHost_RejectsMaliciousAndInvalidHosts(t *testing.T) {
	invalid := []string{
		"",
		"   ",
		".",
		"..",
		"alice@evil.com",
		"10.0.0.1/admin",
		"10.0.0.1?x=1",
		"10.0.0.1#frag",
		"bad host.local",
		"-bad.local",
		"bad-.local",
		"127.0.0.1%en0",
		"foo%2Fbar.local",
		"not_valid_underscore.local",
	}
	for _, raw := range invalid {
		if got, ok := extractPeerHost(raw); ok {
			t.Fatalf("expected extractPeerHost(%q) to reject, got (%q, true)", raw, got)
		}
	}
	if got, ok := extractPeerHost("[fe80::1%en0]:4319"); !ok || got != "fe80::1" {
		t.Fatalf("expected bracketed IPv6 zone host fe80::1, got (%q, %v)", got, ok)
	}
	if got, ok := extractPeerHost("bobs-mac.local:4319"); !ok || got != "bobs-mac.local" {
		t.Fatalf("expected bobs-mac.local, got (%q, %v)", got, ok)
	}
}

func newTestShareWebServer(t *testing.T) (*Server, *share.ShareStore) {
	t.Helper()
	aimDir := t.TempDir()
	t.Setenv("AIM_HOME", aimDir)
	t.Setenv("AIM_REAL_HOME", aimDir)
	t.Setenv("HOME", aimDir)

	store := share.NewStore(aimDir)
	t.Cleanup(func() { _ = store.Close() })
	srv := NewServer(nil, nil, nil, 0, false)
	srv.SetShareStore(store)
	return srv, store
}

func TestHandleShare_ModeTogglePeersAudit(t *testing.T) {
	srv, store := newTestShareWebServer(t)

	// Method not allowed on GET /mode
	w := httptest.NewRecorder()
	srv.handleSetGlobalMode(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/share/mode", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET mode: got %d, want 405", w.Code)
	}

	// Empty mode -> 400
	w = httptest.NewRecorder()
	srv.handleSetGlobalMode(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/mode", strings.NewReader(`{}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty mode: got %d, want 400", w.Code)
	}

	// Valid mode -> 200
	w = httptest.NewRecorder()
	srv.handleSetGlobalMode(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/mode", strings.NewReader(`{"mode":"auto"}`)))
	if w.Code != http.StatusOK || store.GetGlobalMode() != "auto" {
		t.Fatalf("set mode auto: code=%d mode=%q body=%s", w.Code, store.GetGlobalMode(), w.Body.String())
	}

	// Toggle share ON then OFF
	w = httptest.NewRecorder()
	srv.handleToggleShare(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/toggle", strings.NewReader(`{"name":"work","agent":"codex","auto_approve":true,"ttl":"2h","enabled":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("toggle on: code=%d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	srv.handleToggleShare(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/toggle", strings.NewReader(`{"name":"work","enabled":false}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("toggle off: code=%d body=%s", w.Code, w.Body.String())
	}

	// Peers GET & AddPeer validation
	if err := store.SavePeer(share.PeerInfo{ID: "p1", HostName: "alice.local", VPNIP: "10.8.0.2"}); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	srv.handleGetSharePeers(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/share/peers", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "alice.local") {
		t.Fatalf("get peers: code=%d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	srv.handleAddSharePeer(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/peers", strings.NewReader(`{}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("add peer empty host: got %d, want 400", w.Code)
	}

	// Audit logs contain our actions
	w = httptest.NewRecorder()
	srv.handleGetShareAudit(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/share/audit", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "GLOBAL_MODE_CHANGED") {
		t.Fatalf("get audit: code=%d body=%s", w.Code, w.Body.String())
	}
}

func TestHandleShare_ReleaseCleanRevokeAndSchedules(t *testing.T) {
	srv, store := newTestShareWebServer(t)

	// Release validation
	w := httptest.NewRecorder()
	srv.handleReleaseShareLease(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/release", strings.NewReader(`{}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("release empty profile: got %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	srv.handleReleaseShareLease(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/release", strings.NewReader(`{"profile":"../escape"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("release traversal profile: got %d, want 400", w.Code)
	}

	// Clean expired leases
	w = httptest.NewRecorder()
	srv.handleCleanExpiredShareLeases(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/share/clean", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET clean: got %d, want 405", w.Code)
	}
	w = httptest.NewRecorder()
	srv.handleCleanExpiredShareLeases(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/clean", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("POST clean: got %d body=%s", w.Code, w.Body.String())
	}

	// Revoke lease
	if err := store.SaveGrantedLease(share.GrantedLease{
		LeaseID:     "ls_web_rev",
		ProfileName: "work",
		Agent:       "codex",
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	srv.handleRevokeShareLease(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/share/revoke", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET revoke: got %d, want 405", w.Code)
	}
	w = httptest.NewRecorder()
	srv.handleRevokeShareLease(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/revoke", strings.NewReader(`{}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty lease_id revoke: got %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	srv.handleRevokeShareLease(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/revoke", strings.NewReader(`{"lease_id":"ls_web_rev"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("valid revoke: got %d body=%s", w.Code, w.Body.String())
	}

	// Schedules CRUD + validation
	w = httptest.NewRecorder()
	srv.handleSaveSchedule(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/schedules", strings.NewReader(`{"scope":"../bad"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid schedule scope: got %d, want 400", w.Code)
	}
	saveBody, _ := json.Marshal(share.SchedulePolicy{
		ID:        "sch_test_1",
		Scope:     "work",
		Mode:      "auto",
		StartTime: "09:00",
		EndTime:   "17:00",
		Enabled:   true,
	})
	w = httptest.NewRecorder()
	srv.handleSaveSchedule(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/schedules", bytes.NewReader(saveBody)))
	if w.Code != http.StatusOK {
		t.Fatalf("save schedule: got %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	srv.handleGetSchedules(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/share/schedules", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sch_test_1") {
		t.Fatalf("get schedules: got %d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	srv.handleDeleteSchedule(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/schedules/delete", strings.NewReader(`{}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("delete empty id: got %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	srv.handleDeleteSchedule(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/schedules/delete", strings.NewReader(`{"id":"sch_test_1"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("delete schedule: got %d body=%s", w.Code, w.Body.String())
	}
}

func TestHandleShare_ApproveDenyAndPollFlows(t *testing.T) {
	srv, store := newTestShareWebServer(t)

	// Approve validation: missing request_id
	w := httptest.NewRecorder()
	srv.handleApproveShareRequest(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/approve", strings.NewReader(`{}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("approve empty id: got %d, want 400", w.Code)
	}

	// Deny validation: missing request_id
	w = httptest.NewRecorder()
	srv.handleDenyShareRequest(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/deny", strings.NewReader(`{}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("deny empty id: got %d, want 400", w.Code)
	}

	// Poll validation: GET -> 405, missing request_id -> 400, unknown -> 404
	w = httptest.NewRecorder()
	srv.handlePollShareRequest(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/share/poll", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET poll: got %d, want 405", w.Code)
	}
	w = httptest.NewRecorder()
	srv.handlePollShareRequest(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/poll", strings.NewReader(`{}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("poll empty id: got %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	srv.handlePollShareRequest(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/poll", strings.NewReader(`{"request_id":"req_unknown"}`)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("poll unknown id: got %d, want 404", w.Code)
	}

	// Request lease validation: missing peer / profile
	w = httptest.NewRecorder()
	srv.handleRequestShareLease(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/request", strings.NewReader(`{}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("request missing fields: got %d, want 400", w.Code)
	}

	// Save pending incoming request and verify deny succeeds locally when daemon isn't listening
	if err := store.SaveShareRequest(share.ShareRequestRecord{
		ID:          "req_deny_1",
		Direction:   "incoming",
		PeerID:      "peer-d",
		ProfileName: "work",
		Agent:       "codex",
		Status:      "pending",
		ExpiresAt:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	srv.handleDenyShareRequest(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/share/deny", strings.NewReader(`{"request_id":"req_deny_1"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("deny pending request: got %d body=%s", w.Code, w.Body.String())
	}
	rec, err := store.GetShareRequest("req_deny_1")
	if err != nil || rec == nil || rec.Status != "denied" {
		t.Fatalf("expected denied status persisted, err=%v rec=%+v", err, rec)
	}
}
