package web

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/share"
)

type ShareStatusResponse struct {
	VPN                 *share.VPNStatus            `json:"vpn"`
	GlobalMode          string                      `json:"global_mode"`
	EffectiveGlobalMode string                      `json:"effective_global_mode"`
	SharedProfiles      []share.SharedProfileConfig `json:"shared_profiles"`
	Peers               []share.PeerInfo            `json:"peers"`
	ActiveLeases        []ActiveLeaseInfo           `json:"active_leases"`
	GrantedLeases       []share.GrantedLease        `json:"granted_leases"`
	PendingRequests     []share.PendingRequestInfo  `json:"pending_requests,omitempty"`
	OutgoingRequests    []share.ShareRequestRecord  `json:"outgoing_requests,omitempty"`
	AuditLogs           []share.AuditEntry          `json:"audit_logs,omitempty"`
	TotalAuditCount     int                         `json:"total_audit_count"`
	Schedules           []share.SchedulePolicy      `json:"schedules,omitempty"`
}

type ActiveLeaseInfo struct {
	LocalProfile  string    `json:"local_profile"`
	SourcePeer    string    `json:"source_peer"`
	SourceProfile string    `json:"source_profile"`
	Agent         string    `json:"agent"`
	Agents        []string  `json:"agents,omitempty"`
	GrantedAt     time.Time `json:"granted_at"`
	ExpiresAt     time.Time `json:"expires_at"`
	IsExpired     bool      `json:"is_expired"`
	IsRevoked     bool      `json:"is_revoked"`

	meta share.LeaseMeta
}

func extractPeerHost(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "/\\?#@ \t\r\n") {
		return "", false
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if strings.ContainsAny(s, "[]") {
		return "", false
	}
	if zoneIdx := strings.IndexByte(s, '%'); zoneIdx != -1 {
		base := s[:zoneIdx]
		if addr, err := netip.ParseAddr(base); err == nil && addr.Is6() {
			s = base
		} else {
			return "", false
		}
	}
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsRune(s, '%') {
		return "", false
	}
	if addr, err := netip.ParseAddr(s); err == nil && addr.IsValid() {
		return addr.String(), true
	}
	if !isValidPeerHostname(s) {
		return "", false
	}
	return s, true
}

func isValidPeerHostname(host string) bool {
	if len(host) == 0 || len(host) > 253 || host == "." || host == ".." {
		return false
	}
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" {
		return false
	}
	for label := range strings.SplitSeq(trimmed, ".") {
		if !isValidHostLabel(label) {
			return false
		}
	}
	return true
}

func isValidHostLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 {
		return false
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := range label {
		if !isHostnameChar(label[i]) {
			return false
		}
	}
	return true
}

func isHostnameChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-'
}

const (
	// leaseCheckTimeout bounds one attempt to check a lease while the dashboard waits.
	leaseCheckTimeout = 600 * time.Millisecond
	// leaseChecksTimeout bounds all checks of one refresh together, well within the server's write timeout.
	leaseChecksTimeout = 8 * time.Second
	// maxLeaseChecks is how many leases are checked at once.
	maxLeaseChecks = 8
)

// leaseEnded asks the peer at the other end of a lease whether it is over. Only an answer from the machine with the
// saved key counts: a forged one would end a lease that is still good.
func leaseEnded(ctx context.Context, peers share.PeerSource, lease *share.LeaseMeta) bool {
	if _, key := lease.Lender(peers); key == nil {
		return false
	}
	peers = share.PeersNow(peers)
	client := share.NewClient(4319, peers)
	status, _, err := share.AskLender(ctx, peers, lease, leaseCheckTimeout, func(ctx context.Context, address string) (*share.LeaseStatusResponse, error) {
		return client.CheckLeaseStatus(ctx, address, lease.LeaseID)
	})
	if err != nil {
		logger.Debug("[web] lease check with %q failed: %v", lease.SourcePeer, err)
		return false
	}
	return status.Revoked || !status.Active
}

// checkLeases runs check for the leases 0 to n-1, several at once, and skips what is left when ctx ends.
func checkLeases(ctx context.Context, n int, check func(i int)) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, maxLeaseChecks)
	for i := range n {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			check(i)
		})
	}
	wg.Wait()
}

// refreshGrantedLeases notes which borrowers gave a lease back. The borrower is known by its address, and has to be
// the saved peer that it called itself: any other machine knows nothing of the lease and would seem to have ended it.
// The lease of a borrower that is no saved peer stays listed until it says so itself or the lease expires. So does one
// that the borrower may not have collected yet, because it would not know that one either.
func refreshGrantedLeases(ctx context.Context, store *share.ShareStore, granted []share.GrantedLease, now time.Time) {
	checkLeases(ctx, len(granted), func(i int) {
		gl := &granted[i]
		if gl.Revoked || !now.Before(gl.ExpiresAt) || now.Sub(gl.GrantedAt) < collectionTime(gl) {
			return
		}
		borrower, key := share.KnownPeer(store, gl.BorrowerIP)
		_, named := share.KnownPeer(store, gl.BorrowerID)
		if key == nil || !key.Equal(named) || !leaseEnded(ctx, store, &share.LeaseMeta{LeaseID: gl.LeaseID, SourcePeer: borrower}) {
			return
		}
		gl.Revoked = true
		if _, err := store.RevokeGrantedLease(gl.LeaseID); err != nil {
			logger.Warn("[web] could not record that lease %s ended: %v", gl.LeaseID, err)
		}
	})
}

// collectionTime is how long a borrower can take to install a granted lease.
func collectionTime(gl *share.GrantedLease) time.Duration {
	if gl.AutoApproved {
		return time.Minute // the lease was the answer to the request
	}
	return share.RequestLifetime
}

func collectActiveLeases(ctx context.Context, peers share.PeerSource, refresh bool, now time.Time) []ActiveLeaseInfo {
	profRoot := filepath.Join(config.BaseDir(), "profiles")
	activeLeases := readActiveLeases(profRoot, now)
	if !refresh {
		return activeLeases
	}
	mgr := share.NewLeaseManager(profRoot)
	checkLeases(ctx, len(activeLeases), func(i int) {
		lease := &activeLeases[i]
		if lease.IsRevoked || lease.IsExpired {
			return
		}
		if !leaseEnded(ctx, peers, &lease.meta) {
			return
		}
		lease.IsRevoked = true
		// Only the lease that was checked ends, not one that replaced it meanwhile.
		if err := mgr.RecordLeaseHeartbeat(lease.LocalProfile, lease.meta.LeaseID, false); err != nil {
			logger.Warn("[web] could not end lease %s: %v", lease.LocalProfile, err)
		}
		if current, err := mgr.GetLeaseMeta(lease.LocalProfile); err == nil && current.LeaseID != lease.meta.LeaseID {
			*lease = activeLeaseInfo(lease.LocalProfile, *current, now)
		}
	})
	return activeLeases
}

func readActiveLeases(profRoot string, now time.Time) []ActiveLeaseInfo {
	activeLeases := make([]ActiveLeaseInfo, 0)
	root, err := os.OpenRoot(profRoot)
	if err != nil {
		return activeLeases
	}
	defer func() { _ = root.Close() }()
	entries, err := os.ReadDir(profRoot)
	if err != nil {
		return activeLeases
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := root.ReadFile(filepath.Join(e.Name(), ".aim-lease.json"))
		if err != nil {
			continue
		}
		var meta share.LeaseMeta
		if err := json.Unmarshal(data, &meta); err != nil {
			continue
		}
		activeLeases = append(activeLeases, activeLeaseInfo(e.Name(), meta, now))
	}
	return activeLeases
}

func activeLeaseInfo(localProfile string, meta share.LeaseMeta, now time.Time) ActiveLeaseInfo {
	return ActiveLeaseInfo{
		LocalProfile:  localProfile,
		SourcePeer:    meta.SourcePeer,
		SourceProfile: meta.SourceProfile,
		Agent:         meta.Agent,
		Agents:        meta.Agents,
		GrantedAt:     meta.GrantedAt,
		ExpiresAt:     meta.ExpiresAt,
		IsExpired:     now.After(meta.ExpiresAt),
		IsRevoked:     meta.Revoked,
		meta:          meta,
	}
}

func buildPeerShareURL(rawAddr, port, path, rawQuery string) (string, bool) {
	host, ok := extractPeerHost(rawAddr)
	if !ok {
		return "", false
	}
	u := neturl.URL{
		Scheme:   "http",
		Host:     net.JoinHostPort(host, port),
		Path:     path,
		RawQuery: rawQuery,
	}
	return u.String(), true
}

func (s *Server) handleGetShareStatus(w http.ResponseWriter, r *http.Request) {
	s.respondShareStatus(w, r, false)
}

func (s *Server) handleRefreshShareStatus(w http.ResponseWriter, r *http.Request) {
	s.respondShareStatus(w, r, true)
}

func (s *Server) respondShareStatus(w http.ResponseWriter, r *http.Request, refresh bool) {
	vpn, _ := share.DetectVPN()
	store := s.getShareStore()

	// Live refresh of known peers only on explicit POST /api/share/refresh
	if refresh {
		disc := share.NewDiscovery(store, 4319)
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		_, _ = disc.RefreshPeers(ctx)
		cancel()
	}

	shared := store.GetSharedProfiles()
	peers := store.GetPeers()
	granted := store.GetGrantedLeases()
	audit := store.GetAuditLogs(250)
	totalAudit := store.GetAuditCount()

	now := time.Now()
	checkCtx, cancelChecks := context.WithTimeout(r.Context(), leaseChecksTimeout)
	defer cancelChecks()
	if refresh {
		refreshGrantedLeases(checkCtx, store, granted, now)
	}

	// Read active leased profiles on disk
	activeLeases := collectActiveLeases(checkCtx, store, refresh, now)

	// Query active pending approval requests from P2P daemon on :4319
	var pendingRequests []share.PendingRequestInfo
	ctxPending, cancelPending := context.WithTimeout(r.Context(), 500*time.Millisecond)
	defer cancelPending()
	pReq, err := http.NewRequestWithContext(ctxPending, http.MethodGet, "http://127.0.0.1:4319/api/share/pending", nil)
	if err == nil {
		tr := &http.Transport{DisableKeepAlives: true}
		defer tr.CloseIdleConnections()
		pClient := &http.Client{Timeout: 500 * time.Millisecond, Transport: tr}
		if pResp, err := pClient.Do(pReq); err == nil {
			if pResp.StatusCode == http.StatusOK {
				_ = json.NewDecoder(io.LimitReader(pResp.Body, 4<<20)).Decode(&pendingRequests)
			}
			pResp.Body.Close()
		}
	}

	// If background daemon did not return pending requests, fallback to SQLite store
	if len(pendingRequests) == 0 {
		dbIncoming := store.GetPendingIncomingRequests()
		for _, req := range dbIncoming {
			pendingRequests = append(pendingRequests, req.ToPendingInfo())
		}
	}

	outgoingRequests := store.GetPendingOutgoingRequests()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ShareStatusResponse{
		VPN:                 vpn,
		GlobalMode:          store.GetGlobalMode(),
		EffectiveGlobalMode: store.GetEffectiveGlobalMode(),
		SharedProfiles:      shared,
		Peers:               peers,
		ActiveLeases:        activeLeases,
		GrantedLeases:       granted,
		PendingRequests:     pendingRequests,
		OutgoingRequests:    outgoingRequests,
		AuditLogs:           audit,
		TotalAuditCount:     totalAudit,
		Schedules:           store.GetSchedules(),
	})
}

type SetGlobalModeRequest struct {
	Mode string `json:"mode"`
}

func (s *Server) handleSetGlobalMode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req SetGlobalModeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Mode == "" {
		writeJSONError(w, http.StatusBadRequest, "mode is required")
		return
	}
	store := s.getShareStore()
	if err := store.SetGlobalMode(req.Mode); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = store.AppendAudit(share.AuditEntry{
		Action:  "GLOBAL_MODE_CHANGED",
		Actor:   "local",
		Details: fmt.Sprintf("Host switched global sharing mode to %s", req.Mode),
	})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "mode": req.Mode})
}

type ToggleShareRequest struct {
	Name        string `json:"name"`
	Agent       string `json:"agent"`
	AutoApprove bool   `json:"auto_approve"`
	TTL         string `json:"ttl"`
	Enabled     bool   `json:"enabled"`
}

func (s *Server) handleToggleShare(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req ToggleShareRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	store := s.getShareStore()
	if !req.Enabled {
		if err := store.DisableProfile(req.Name); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = store.AppendAudit(share.AuditEntry{
			Action:  "PROFILE_SHARING_OFF",
			Actor:   "local",
			Profile: req.Name,
			Details: fmt.Sprintf("Disabled sharing for profile %s", req.Name),
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "enabled": false})
		return
	}

	ttl, err := time.ParseDuration(req.TTL)
	if err != nil || ttl <= 0 {
		ttl = 30 * 24 * time.Hour
	}

	if err := store.EnableProfile(req.Name, req.Agent, req.AutoApprove, ttl); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = store.AppendAudit(share.AuditEntry{
		Action:  "PROFILE_SHARING_ON",
		Actor:   "local",
		Profile: req.Name,
		Agent:   req.Agent,
		Details: fmt.Sprintf("Enabled sharing for profile %s (%s, auto_approve=%v, ttl=%s)", req.Name, req.Agent, req.AutoApprove, ttl),
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "enabled": true})
}

func (s *Server) handleGetSharePeers(w http.ResponseWriter, r *http.Request) {
	store := s.getShareStore()
	peers := store.GetPeers()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(peers)
}

type AddPeerRequest struct {
	Host string `json:"host"`
}

func (s *Server) handleAddSharePeer(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req AddPeerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Host == "" {
		writeJSONError(w, http.StatusBadRequest, "host is required")
		return
	}

	store := s.getShareStore()
	disc := share.NewDiscovery(store, 4319)
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	peer, err := disc.PingPeer(ctx, req.Host)
	cancel()
	if err != nil && !strings.Contains(req.Host, ".") {
		retryCtx, retryCancel := context.WithTimeout(r.Context(), 3*time.Second)
		peer, err = disc.PingPeer(retryCtx, req.Host+".local")
		retryCancel()
	}
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "could not reach peer: "+err.Error())
		return
	}

	// The browser needs the fingerprint: the first contact is only safe once the user has compared it.
	var body map[string]any
	data, err := json.Marshal(peer)
	if err == nil {
		err = json.Unmarshal(data, &body)
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not encode the peer")
		return
	}
	body["fingerprint"] = share.KeyFingerprint(peer.PublicKey)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

type RequestLeasePayload struct {
	Peer string `json:"peer"`
	// PublicKey is the saved key of the peer that was selected, in hex. Peer is then only the name to show for it.
	PublicKey string `json:"public_key,omitempty"`
	Profile   string `json:"profile"`
	Agent     string `json:"agent"`
	Hours     int    `json:"hours"`
}

func (s *Server) handleRequestShareLease(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req RequestLeasePayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Peer) == "" || strings.TrimSpace(req.Profile) == "" {
		writeJSONError(w, http.StatusBadRequest, "peer and profile are required")
		return
	}

	store := s.getShareStore()
	peers := share.PeersNow(store)
	// The host name is what the peer calls itself. When it does not lead to the peer that was selected, because
	// another one is saved under that name, the peer goes by its address.
	if req.PublicKey != "" {
		key, _ := hex.DecodeString(req.PublicKey)
		if req.Peer = share.PeerWithKey(peers, key, req.Peer); req.Peer == "" {
			writeJSONError(w, http.StatusConflict, "the selected teammate is no longer saved with that key; refresh the list and select them again")
			return
		}
	}
	client := share.NewClient(4319, peers)
	resp, targetHost, err := share.AskPeer(r.Context(), peers, req.Peer, 5*time.Second, func(ctx context.Context, address string) (*share.LeaseResponse, error) {
		return client.RequestLease(ctx, address, req.Profile, req.Agent, req.Hours)
	})
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "lease request failed: "+err.Error())
		return
	}

	// Always record the lease request action in SQLite audit log
	_ = store.AppendAudit(share.AuditEntry{
		Action:  "LEASE_REQUESTED",
		Actor:   "local",
		Profile: req.Profile,
		Agent:   req.Agent,
		Details: fmt.Sprintf("Requested %d-hour lease for profile %s from %s", req.Hours, req.Profile, req.Peer),
	})

	if resp.Status != "approved" {
		if resp.RequestID != "" {
			_, lenderKey := share.KnownPeer(peers, req.Peer)
			_ = store.SaveShareRequest(share.ShareRequestRecord{
				LenderKey:      lenderKey,
				ID:             resp.RequestID,
				Direction:      "outgoing",
				PeerID:         req.Peer,
				PeerIP:         targetHost,
				ProfileName:    req.Profile,
				Agent:          req.Agent,
				RequestedHours: req.Hours,
				Status:         "pending",
				CreatedAt:      time.Now(),
				ExpiresAt:      time.Now().Add(share.RequestLifetime),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	mgr := share.NewLeaseManager(filepath.Join(config.BaseDir(), "profiles"))
	localName, err := mgr.InstallLease(req.Peer, req.Profile, resp)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to install lease: "+err.Error())
		return
	}

	if resp.RequestID != "" {
		_ = store.UpdateRequestStatus(resp.RequestID, "approved", resp.LeaseID, "")
	}

	runAgent := resp.Agent
	if meta, err := mgr.GetLeaseMeta(localName); err == nil {
		runAgent = meta.RunAgent()
	}
	_ = store.AppendAudit(share.AuditEntry{
		Action:  "LEASE_BORROWED",
		Actor:   req.Peer,
		Profile: req.Profile,
		Agent:   resp.Agent,
		Details: fmt.Sprintf("Lease %s granted by %s for profile %s (installed as %s, expires in %d hours)", resp.LeaseID, req.Peer, req.Profile, localName, req.Hours),
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":            true,
		"local_profile": localName,
		"agent":         runAgent,
		"expires_at":    resp.ExpiresAt,
	})
}

type ReleaseLeasePayload struct {
	Profile string `json:"profile"`
}

func (s *Server) handleReleaseShareLease(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req ReleaseLeasePayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Profile == "" {
		writeJSONError(w, http.StatusBadRequest, "profile is required")
		return
	}
	if strings.ContainsAny(req.Profile, `/\`) || strings.Contains(req.Profile, "..") || req.Profile == "." {
		writeJSONError(w, http.StatusBadRequest, "invalid profile name")
		return
	}

	mgr := share.NewLeaseManager(filepath.Join(config.BaseDir(), "profiles"))
	if err := mgr.ReleaseLease(req.Profile); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (s *Server) handleCleanExpiredShareLeases(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	mgr := share.NewLeaseManager(filepath.Join(config.BaseDir(), "profiles"))
	cleaned, err := mgr.CleanExpiredLeases()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "cleaned": cleaned})
}

type RevokeLeasePayload struct {
	LeaseID string `json:"lease_id"`
}

func (s *Server) handleRevokeShareLease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req RevokeLeasePayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.LeaseID == "" {
		writeJSONError(w, http.StatusBadRequest, "lease_id is required")
		return
	}

	store := s.getShareStore()
	revoked, err := store.RevokeGrantedLease(req.LeaseID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}

	_ = store.AppendAudit(share.AuditEntry{
		Action:  "LEASE_REVOKED",
		Actor:   "local",
		Profile: revoked.ProfileName,
		Agent:   revoked.Agent,
		Details: fmt.Sprintf("Host revoked lease %s granted to %s", req.LeaseID, revoked.BorrowerID),
	})

	// Proactively notify borrower machine to revoke & scrub local credentials
	if revoked != nil && revoked.BorrowerIP != "" {
		go func(ip, leaseID string) {
			url, ok := buildPeerShareURL(ip, "4319", "/api/share/lease/revoke", "")
			if !ok {
				return
			}
			bodyMap := map[string]string{"lease_id": leaseID}
			if _, priv, err := share.EnsureNodeKeypair(config.BaseDir()); err == nil && len(priv) > 0 {
				nodeID, _ := os.Hostname()
				bodyMap["lender_id"] = nodeID
				bodyMap["signature"] = share.SignRevocation(priv, leaseID, nodeID)
			}
			body, _ := json.Marshal(bodyMap)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			nReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
			if err == nil {
				nReq.Header.Set("Content-Type", "application/json")
				tr := &http.Transport{DisableKeepAlives: true}
				notifyClient := &http.Client{Timeout: 2 * time.Second, Transport: tr}
				nResp, err := notifyClient.Do(nReq)
				if err == nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(nResp.Body, 4096))
					_ = nResp.Body.Close()
				}
				tr.CloseIdleConnections()
			}
		}(revoked.BorrowerIP, req.LeaseID)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "revoked": revoked})
}

func forwardShareDaemonRequest(w http.ResponseWriter, ctx context.Context, endpoint string, body []byte) bool {
	pReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return false
	}
	pReq.Header.Set("Content-Type", "application/json")
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Timeout: 5 * time.Second, Transport: tr}
	pResp, err := client.Do(pReq)
	if err != nil {
		return false
	}
	respBody, readErr := io.ReadAll(io.LimitReader(pResp.Body, 4<<20))
	pResp.Body.Close()
	if readErr != nil {
		writeJSONError(w, http.StatusBadGateway, "failed to read share daemon response: "+readErr.Error())
		return true
	}

	// If daemon handled it successfully (200), or explicitly rejected with domain error (400, 403)
	if pResp.StatusCode == http.StatusOK || pResp.StatusCode == http.StatusBadRequest || pResp.StatusCode == http.StatusForbidden {
		w.Header().Set("Content-Type", pResp.Header.Get("Content-Type"))
		w.WriteHeader(pResp.StatusCode)
		_, _ = w.Write(respBody)
		return true
	}
	return false
}

func (s *Server) handleApproveShareRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RequestID == "" {
		writeJSONError(w, http.StatusBadRequest, "request_id is required")
		return
	}
	body, _ := json.Marshal(req)
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	// 1. First attempt to call the running P2P share daemon on port 4319
	if forwardShareDaemonRequest(w, ctx, "http://127.0.0.1:4319/api/share/approve", body) {
		return
	}

	// 2. Direct fallback via Store if daemon on :4319 is unreachable or returned 404
	store := s.getShareStore()
	rec, err := store.GetShareRequest(req.RequestID)
	if err != nil || rec == nil {
		writeJSONError(w, http.StatusNotFound, "request not found")
		return
	}

	if rec.Status == "approved" && rec.LeaseID != "" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "lease_id": rec.LeaseID, "status": "approved"})
		return
	}

	if rec.Status != "pending" {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("cannot approve request %s: request has status %q", req.RequestID, rec.Status))
		return
	}

	if time.Now().After(rec.ExpiresAt) {
		_ = store.UpdateRequestStatus(req.RequestID, "expired", "", "Request expired")
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("cannot approve request %s: request has expired", req.RequestID))
		return
	}

	duration := time.Duration(rec.RequestedHours) * time.Hour
	if duration <= 0 {
		duration = 2 * time.Hour
	}
	for _, p := range store.GetAllSharedProfiles() {
		if p.Name == rec.ProfileName && p.MaxLeaseTTL > 0 && duration > p.MaxLeaseTTL {
			duration = p.MaxLeaseTTL
			break
		}
	}
	expiresAt := time.Now().Add(duration)
	leaseID := share.GenerateID("ls")

	payload, err := share.PackageSharedProfile(store, filepath.Join(config.BaseDir(), "profiles"), rec.ProfileName, rec.Agent)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to read credentials: "+err.Error())
		return
	}

	transitioned, err := store.ApproveShareRequestGrant(req.RequestID, share.GrantedLease{
		LeaseID:      leaseID,
		ProfileName:  rec.ProfileName,
		Agent:        rec.Agent,
		BorrowerID:   rec.PeerID,
		BorrowerIP:   rec.PeerIP,
		GrantedAt:    time.Now(),
		ExpiresAt:    expiresAt,
		Revoked:      false,
		AutoApproved: false,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to approve request: "+err.Error())
		return
	}
	if !transitioned {
		fresh, _ := store.GetShareRequest(req.RequestID)
		if fresh != nil && fresh.Status == "approved" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "lease_id": fresh.LeaseID, "status": "approved"})
			return
		}
		writeJSONError(w, http.StatusBadRequest, "request was already decided or cancelled")
		return
	}

	_ = store.AppendAudit(share.AuditEntry{
		Action:  "LEASE_APPROVED",
		Actor:   "local",
		Profile: rec.ProfileName,
		Agent:   rec.Agent,
		Details: fmt.Sprintf("Host approved lease %s for request %s (peer %s, duration %v)", leaseID, req.RequestID, rec.PeerID, duration),
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(share.LeaseResponse{
		Status:      "approved",
		LeaseID:     leaseID,
		ProfileName: rec.ProfileName,
		Agent:       rec.Agent,
		ExpiresAt:   expiresAt,
		Payload:     payload,
	})
}

func (s *Server) handleDenyShareRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RequestID == "" {
		writeJSONError(w, http.StatusBadRequest, "request_id is required")
		return
	}
	body, _ := json.Marshal(req)
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	// 1. First attempt to call the running P2P share daemon on port 4319
	if forwardShareDaemonRequest(w, ctx, "http://127.0.0.1:4319/api/share/deny", body) {
		return
	}

	// 2. Direct fallback via Store if daemon on :4319 is unreachable or returned 404
	store := s.getShareStore()
	rec, err := store.GetShareRequest(req.RequestID)
	if err != nil || rec == nil {
		writeJSONError(w, http.StatusNotFound, "request not found")
		return
	}

	transitioned, err := store.TransitionRequestStatus(req.RequestID, "pending", "denied", "", "Host denied request")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to update request status: "+err.Error())
		return
	}
	if !transitioned {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("cannot deny request %s: request is not pending (status %q)", req.RequestID, rec.Status))
		return
	}

	_ = store.AppendAudit(share.AuditEntry{
		Action:  "LEASE_DENIED",
		Actor:   "local",
		Profile: rec.ProfileName,
		Agent:   rec.Agent,
		Details: fmt.Sprintf("Host denied request %s from %s", req.RequestID, rec.PeerID),
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (s *Server) handleCancelShareRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RequestID == "" {
		writeJSONError(w, http.StatusBadRequest, "request_id is required")
		return
	}

	store := s.getShareStore()
	rec, _ := store.GetShareRequest(req.RequestID)

	cancelled, _ := store.CancelShareRequest(req.RequestID)
	if !cancelled && rec != nil && rec.Status != "pending" {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("cannot cancel request %s: status is %q", req.RequestID, rec.Status))
		return
	}

	actor := "local"
	profile := ""
	agent := ""
	if rec != nil {
		profile = rec.ProfileName
		agent = rec.Agent
	}

	_ = store.AppendAudit(share.AuditEntry{
		Action:  "LEASE_CANCELLED",
		Actor:   actor,
		Profile: profile,
		Agent:   agent,
		Details: fmt.Sprintf("Cancelled lease request %s for %s", req.RequestID, profile),
	})

	// Forward cancellation to remote peer synchronously so failures are not hidden
	var remoteErr error
	if rec != nil && rec.PeerID != "" {
		peers := share.PeersNow(store)
		client := share.NewClient(4319, peers)
		ctxCancel, cancelCtx := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancelCtx()
		_, _, remoteErr = share.AskLender(ctxCancel, peers, rec.Lease(), 3*time.Second, func(ctx context.Context, address string) (struct{}, error) {
			return struct{}{}, client.CancelLeaseRequest(ctx, address, req.RequestID)
		})
	}

	w.Header().Set("Content-Type", "application/json")
	if remoteErr != nil {
		_ = store.UpdateRequestStatus(req.RequestID, "cancelled", "", "Cancelled locally; remote notification failed: "+remoteErr.Error())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"warning": "Cancelled locally, but could not reach host: " + remoteErr.Error(),
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (s *Server) handlePollShareRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RequestID == "" {
		writeJSONError(w, http.StatusBadRequest, "request_id is required")
		return
	}

	store := s.getShareStore()
	rec, err := store.GetShareRequest(req.RequestID)
	if err != nil || rec == nil {
		writeJSONError(w, http.StatusNotFound, "request not found")
		return
	}

	if rec.Status == "approved" {
		mgr := share.NewLeaseManager(filepath.Join(config.BaseDir(), "profiles"))
		localName := share.LocalLeaseName(rec.PeerID, rec.ProfileName)

		// If local credentials exist on disk, return approved immediately
		if mgr.HasLease(localName) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":        "approved",
				"lease_id":      rec.LeaseID,
				"profile":       rec.ProfileName,
				"local_profile": localName,
				"agent":         rec.Agent,
			})
			return
		}
		// If status is approved in DB but credentials file is missing, fall through to re-poll host and reinstall
	}
	if rec.Status == "denied" || rec.Status == "cancelled" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  rec.Status,
			"message": rec.ErrorMessage,
		})
		return
	}

	// Poll remote host
	peers := share.PeersNow(store)
	client := share.NewClient(4319, peers)
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	resp, _, err := share.AskLender(ctx, peers, rec.Lease(), 3*time.Second, func(ctx context.Context, address string) (*share.LeaseResponse, error) {
		return client.PollLease(ctx, address, req.RequestID)
	})
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "failed to poll peer: "+err.Error())
		return
	}

	if resp.Status == "approved" {
		// Atomically install lease credentials to disk first
		mgr := share.NewLeaseManager(filepath.Join(config.BaseDir(), "profiles"))
		localName, err := mgr.InstallLease(rec.PeerID, rec.ProfileName, resp)
		if err != nil {
			// Leave request in pending state so retry can succeed once issue is resolved
			writeJSONError(w, http.StatusInternalServerError, "failed to install lease credentials: "+err.Error())
			return
		}

		// Only publish status transition to approved once files are verified on disk
		transitioned, _ := store.TransitionRequestStatus(req.RequestID, "pending", "approved", resp.LeaseID, "")
		if transitioned {
			_ = store.AppendAudit(share.AuditEntry{
				Action:  "LEASE_BORROWED",
				Actor:   rec.PeerID,
				Profile: rec.ProfileName,
				Agent:   resp.Agent,
				Details: fmt.Sprintf("Lease %s approved and installed as %s", resp.LeaseID, localName),
			})
		}
	} else if resp.Status == "denied" {
		_ = store.UpdateRequestStatus(req.RequestID, "denied", "", resp.Message)
		_ = store.AppendAudit(share.AuditEntry{
			Action:  "LEASE_DENIED",
			Actor:   rec.PeerID,
			Profile: rec.ProfileName,
			Agent:   rec.Agent,
			Details: fmt.Sprintf("Peer %s denied lease request %s", rec.PeerID, req.RequestID),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleGetShareAudit(w http.ResponseWriter, r *http.Request) {
	store := s.getShareStore()
	logs := store.GetAuditLogs(100)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(logs)
}

func (s *Server) handleGetSchedules(w http.ResponseWriter, r *http.Request) {
	store := s.getShareStore()
	schedules := store.GetSchedules()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(schedules)
}

func (s *Server) handleSaveSchedule(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var sched share.SchedulePolicy
	if err := json.NewDecoder(r.Body).Decode(&sched); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if sched.ID == "" {
		sched.ID = share.GenerateID("sch")
	}
	if sched.CreatedAt.IsZero() {
		sched.CreatedAt = time.Now()
	}
	if sched.Scope == "" {
		sched.Scope = "global"
	}
	if sched.Scope != "global" {
		if strings.Contains(sched.Scope, "/") || strings.Contains(sched.Scope, "\\") || strings.Contains(sched.Scope, "..") || sched.Scope == "." {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid schedule scope: %q", sched.Scope))
			return
		}
	}
	if sched.Mode == "" {
		sched.Mode = "auto"
	}

	store := s.getShareStore()
	if sched.Scope != "global" && sched.Scope != "" {
		// Ensure profile is registered in shared_profiles so teammates can discover & borrow it
		all := store.GetAllSharedProfiles()
		exists := false
		for _, p := range all {
			if p.Name == sched.Scope {
				exists = true
				break
			}
		}
		if !exists {
			agent := "claude"
			cfg, _ := config.LoadConfig()
			if cfg != nil {
				if ags := cfg.GetProfileAgents(sched.Scope); len(ags) > 0 {
					agent = ags[0]
				}
			}
			if agent == "" || agent == "claude" {
				profRoot := filepath.Join(config.BaseDir(), "profiles", sched.Scope)
				if _, err := os.Stat(filepath.Join(profRoot, ".gemini", "antigravity-cli")); err == nil {
					agent = "agy"
				} else if _, err := os.Stat(filepath.Join(profRoot, ".gemini")); err == nil {
					agent = "gemini"
				} else if _, err := os.Stat(filepath.Join(profRoot, ".codex")); err == nil {
					agent = "codex"
				} else if _, err := os.Stat(filepath.Join(profRoot, ".claude")); err == nil {
					agent = "claude"
				}
			}
			// Register profile with enabled=false so it does not stay permanently exposed
			// outside the scheduled window when global sharing mode is request/auto.
			_ = store.RegisterProfile(sched.Scope, agent, false, sched.Mode == "auto", 4*time.Hour)
		}
	}

	if err := store.SaveSchedule(sched); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	_ = store.AppendAudit(share.AuditEntry{
		Action:  "SCHEDULE_SAVED",
		Actor:   "local",
		Profile: sched.Scope,
		Details: fmt.Sprintf("Schedule saved for %s (%s to %s, mode=%s, enabled=%v)", sched.Scope, sched.StartTime, sched.EndTime, sched.Mode, sched.Enabled),
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "schedule": sched})
}

func (s *Server) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		writeJSONError(w, http.StatusBadRequest, "id is required")
		return
	}

	store := s.getShareStore()
	if err := store.DeleteSchedule(req.ID); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	_ = store.AppendAudit(share.AuditEntry{
		Action:  "SCHEDULE_DELETED",
		Actor:   "local",
		Details: fmt.Sprintf("Schedule %s removed", req.ID),
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}
