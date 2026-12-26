package share

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aim-cli/aim/internal/profile"
)

var (
	errRequestNotFound   = errors.New("request not found")
	errRequestNotPending = errors.New("request is not pending")
	errRequestExpired    = errors.New("request has expired")
)

type Server struct {
	store           *ShareStore
	profilesDir     string
	nodeID          string
	port            int
	mux             *http.ServeMux
	srvMu           sync.Mutex
	httpServer      *http.Server
	listener        net.Listener
	pendingMu       sync.Mutex
	approveMu       sync.Mutex
	pending         map[string]*pendingRequest
	approvedResults map[string]*LeaseResponse
	deniedResults   map[string]bool
	pubKey          ed25519.PublicKey
	privKey         ed25519.PrivateKey
}

type pendingRequest struct {
	info    PendingRequestInfo
	matched *SharedProfileConfig
}

func NewServer(store *ShareStore, profilesDir string, nodeID string, port int) *Server {
	var pubKey ed25519.PublicKey
	var privKey ed25519.PrivateKey
	if store != nil && store.aimDir != "" {
		if pub, priv, err := EnsureNodeKeypair(store.aimDir); err == nil {
			pubKey = pub
			privKey = priv
		}
	}
	if len(privKey) == 0 {
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		pubKey = pub
		privKey = priv
	}

	s := &Server{
		store:           store,
		profilesDir:     profilesDir,
		nodeID:          nodeID,
		port:            port,
		mux:             http.NewServeMux(),
		pending:         make(map[string]*pendingRequest),
		approvedResults: make(map[string]*LeaseResponse),
		deniedResults:   make(map[string]bool),
		pubKey:          pubKey,
		privKey:         privKey,
	}
	s.routes()
	return s
}

func (s *Server) PublicKey() ed25519.PublicKey {
	s.srvMu.Lock()
	defer s.srvMu.Unlock()
	return s.pubKey
}

func (s *Server) PrivateKey() ed25519.PrivateKey {
	s.srvMu.Lock()
	defer s.srvMu.Unlock()
	return s.privKey
}

func (s *Server) SetKeypair(pub ed25519.PublicKey, priv ed25519.PrivateKey) {
	s.srvMu.Lock()
	defer s.srvMu.Unlock()
	s.pubKey = pub
	s.privKey = priv
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) SetListener(ln net.Listener) {
	s.srvMu.Lock()
	defer s.srvMu.Unlock()
	s.listener = ln
}

func (s *Server) Serve(ln net.Listener) error {
	hs := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	s.srvMu.Lock()
	s.listener = ln
	s.httpServer = hs
	s.srvMu.Unlock()
	return hs.Serve(ln)
}

func (s *Server) Start(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.srvMu.Lock()
	hs := s.httpServer
	s.srvMu.Unlock()
	if hs != nil {
		return hs.Shutdown(ctx)
	}
	return nil
}

func (s *Server) Close() error {
	s.srvMu.Lock()
	hs := s.httpServer
	ln := s.listener
	s.srvMu.Unlock()
	if hs != nil {
		return hs.Close()
	}
	if ln != nil {
		return ln.Close()
	}
	return nil
}

func isLocalhost(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host == "localhost"
	}
	return ip.IsLoopback()
}

func requireLocalAdmin(r *http.Request) error {
	if !isLocalhost(r) {
		return fmt.Errorf("forbidden: requires local host authorization")
	}

	// Enforce application/json to prevent browser simple CORS requests (text/plain, form-urlencoded)
	ct := r.Header.Get("Content-Type")
	if !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		return fmt.Errorf("forbidden: invalid Content-Type, expected application/json")
	}

	// Validate Origin header if present (reject cross-origin requests)
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil {
			return fmt.Errorf("forbidden: invalid Origin header")
		}
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("forbidden: cross-origin requests rejected")
		}
	}

	// Validate Referer header if present
	if referer := r.Header.Get("Referer"); referer != "" {
		u, err := url.Parse(referer)
		if err != nil {
			return fmt.Errorf("forbidden: invalid Referer header")
		}
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("forbidden: cross-origin referer rejected")
		}
	}

	// Validate Sec-Fetch-Site if present (modern browser CSRF defense)
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs == "cross-site" {
		return fmt.Errorf("forbidden: cross-site requests rejected")
	}

	return nil
}

func requireLocalAdminRead(r *http.Request) error {
	if !isLocalhost(r) {
		return fmt.Errorf("forbidden: requires local host authorization")
	}

	// Validate Origin header if present
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil {
			return fmt.Errorf("forbidden: invalid Origin header")
		}
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("forbidden: cross-origin requests rejected")
		}
	}

	// Validate Referer header if present
	if referer := r.Header.Get("Referer"); referer != "" {
		u, err := url.Parse(referer)
		if err != nil {
			return fmt.Errorf("forbidden: invalid Referer header")
		}
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("forbidden: cross-origin referer rejected")
		}
	}

	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs == "cross-site" {
		return fmt.Errorf("forbidden: cross-site requests rejected")
	}

	return nil
}

func isPrivateOrVPNIP(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	if idx := strings.Index(host, "%"); idx != -1 {
		host = host[:idx]
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host == "localhost"
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	_, cgnat, _ := net.ParseCIDR("100.64.0.0/10")
	if cgnat != nil && cgnat.Contains(ip) {
		return true
	}
	return false
}

func (s *Server) routes() {
	s.mux.HandleFunc("/api/share/ping", s.handlePing)
	s.mux.HandleFunc("/api/share/profiles", s.handleListProfiles)
	s.mux.HandleFunc("/api/share/request", s.handleRequest)
	s.mux.HandleFunc("/api/share/poll", s.handlePoll)
	s.mux.HandleFunc("/api/share/pending", s.handlePending)
	s.mux.HandleFunc("/api/share/approve", s.handleApprove)
	s.mux.HandleFunc("/api/share/deny", s.handleDeny)
	s.mux.HandleFunc("/api/share/cancel", s.handleCancel)
	s.mux.HandleFunc("/api/share/lease/status", s.handleLeaseStatus)
	s.mux.HandleFunc("/api/share/lease/revoke", s.handleNotifyRevoke)
	s.mux.HandleFunc("/api/share/lease/release", s.handleNotifyRelease)
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isPrivateOrVPNIP(r.RemoteAddr) {
		http.Error(w, "Forbidden: ping only accepted from private VPN / LAN subnets", http.StatusForbidden)
		return
	}
	profiles := make([]SharedProfileConfig, 0)
	names := make([]string, 0)
	for _, p := range s.store.GetAllSharedProfiles() {
		enabled, autoApprove := s.store.GetEffectiveProfileMode(p.Name)
		if enabled {
			p.AutoApprove = autoApprove
			p.Enabled = true
			s.populateProfileAgents(&p)
			profiles = append(profiles, p)
			names = append(names, p.Name)
		}
	}
	host := s.nodeID
	if host == "" {
		host, _ = os.Hostname()
	}
	resp := PingResponse{
		NodeID:         s.nodeID,
		HostName:       host,
		VPNIP:          s.resolveAdvertisedVPNIP(r),
		Profiles:       names,
		SharedProfiles: profiles,
		PublicKey:      s.PublicKey(),
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) resolveAdvertisedVPNIP(r *http.Request) string {
	ip, isLoopback := localBoundIP(r)
	if ip != "" && !isLoopback {
		return ip
	}
	if vpn, err := DetectVPN(); err == nil && vpn != nil && vpn.Connected && vpn.IP != "" {
		return vpn.IP
	}
	return ip
}

func localBoundIP(r *http.Request) (string, bool) {
	localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok || localAddr == nil {
		return "", false
	}
	ipStr := extractAddrHost(localAddr.String())
	ip := net.ParseIP(ipStr)
	if ip == nil || ip.IsUnspecified() {
		return "", false
	}
	return ip.String(), ip.IsLoopback()
}

func extractAddrHost(raw string) string {
	s := strings.TrimSpace(raw)
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	if idx := strings.IndexByte(s, '%'); idx >= 0 {
		s = s[:idx]
	}
	return strings.Trim(s, "[]")
}

func callerMatchesGrantedBorrower(remoteAddr string, gl *GrantedLease, claimedBorrowerID string) bool {
	if gl == nil {
		return false
	}
	callerHost := extractAddrHost(remoteAddr)
	callerIP := net.ParseIP(callerHost)
	grantedHost := extractAddrHost(gl.BorrowerIP)
	grantedIP := net.ParseIP(grantedHost)
	if callerIP != nil && grantedIP != nil {
		if callerIP.IsLoopback() && grantedIP.IsLoopback() {
			return claimedBorrowerID == "" || gl.BorrowerID == "" || claimedBorrowerID == gl.BorrowerID
		}
		return callerIP.Equal(grantedIP)
	}
	if callerIP != nil && callerIP.IsLoopback() && grantedHost == "" {
		return claimedBorrowerID != "" && gl.BorrowerID == claimedBorrowerID
	}
	return grantedHost != "" && strings.EqualFold(callerHost, grantedHost)
}

func (s *Server) handleListProfiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isPrivateOrVPNIP(r.RemoteAddr) {
		http.Error(w, "Forbidden: profile listing only accepted from private VPN / LAN subnets", http.StatusForbidden)
		return
	}
	allProfiles := s.store.GetAllSharedProfiles()
	exposed := make([]SharedProfileConfig, 0)
	for _, p := range allProfiles {
		enabled, autoApprove := s.store.GetEffectiveProfileMode(p.Name)
		if enabled {
			p.AutoApprove = autoApprove
			p.Enabled = true
			s.populateProfileAgents(&p)
			exposed = append(exposed, p)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(exposed)
}

func (s *Server) handleRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isPrivateOrVPNIP(r.RemoteAddr) {
		http.Error(w, "Forbidden: lease requests only accepted from private VPN / LAN subnets", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req LeaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	hostIP, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		hostIP = r.RemoteAddr
	}
	if idx := strings.Index(hostIP, "%"); idx != -1 {
		hostIP = hostIP[:idx]
	}
	// Enforce peer IP derived strictly from TCP socket remote address to prevent SSRF
	req.RequesterIP = hostIP

	enabled, autoApprove := s.store.GetEffectiveProfileMode(req.ProfileName)
	if !enabled {
		http.Error(w, fmt.Sprintf("profile %q is not currently available for sharing (host policy is off or restricted)", req.ProfileName), http.StatusForbidden)
		return
	}

	profiles := s.store.GetAllSharedProfiles()
	var matched *SharedProfileConfig
	for _, p := range profiles {
		if p.Name == req.ProfileName {
			matched = &p
			break
		}
	}
	if matched == nil {
		http.Error(w, "profile not shared or found", http.StatusNotFound)
		return
	}
	matched.AutoApprove = autoApprove

	effectiveAgent := matched.Agent
	if reqAgent := strings.TrimSpace(req.Agent); reqAgent != "" && reqAgent != "all" {
		effectiveAgent = reqAgent
	}
	if matched.AutoApprove {
		payload, err := s.packageCredentials(matched.Name, effectiveAgent)
		if err != nil && effectiveAgent != matched.Agent {
			effectiveAgent = matched.Agent
			payload, err = s.packageCredentials(matched.Name, effectiveAgent)
		}
		if err != nil {
			http.Error(w, "failed to read credentials: "+err.Error(), http.StatusInternalServerError)
			return
		}
		leaseID := generateID("ls")
		duration := time.Duration(req.RequestedHours) * time.Hour
		if duration <= 0 || (matched.MaxLeaseTTL > 0 && duration > matched.MaxLeaseTTL) {
			if matched.MaxLeaseTTL > 0 {
				duration = matched.MaxLeaseTTL
			} else {
				duration = 2 * time.Hour
			}
		}
		expiresAt := time.Now().Add(duration)
		detectedAgents := DetectAgentsInFiles(payload.Files)

		lenderID := s.nodeID
		if lenderID == "" {
			lenderID, _ = os.Hostname()
		}
		borrowerID := req.RequesterID
		if borrowerID == "" {
			borrowerID = hostIP
		}
		expiresAtStr := expiresAt.UTC().Format(time.RFC3339)
		sig := ""
		if priv := s.PrivateKey(); len(priv) > 0 {
			sig = SignLease(priv, leaseID, lenderID, borrowerID, matched.Name, effectiveAgent, expiresAtStr)
		}

		resp := LeaseResponse{
			Status:       "approved",
			LeaseID:      leaseID,
			ProfileName:  matched.Name,
			Agent:        effectiveAgent,
			Agents:       detectedAgents,
			ExpiresAt:    expiresAt,
			Payload:      payload,
			Signature:    sig,
			LenderNodeID: lenderID,
			BorrowerID:   borrowerID,
		}

		if err := s.store.SaveGrantedLease(GrantedLease{
			LeaseID:      leaseID,
			ProfileName:  matched.Name,
			Agent:        effectiveAgent,
			Agents:       detectedAgents,
			BorrowerID:   borrowerID,
			BorrowerIP:   hostIP,
			GrantedAt:    time.Now(),
			ExpiresAt:    expiresAt,
			Revoked:      false,
			AutoApproved: true,
			Signature:    sig,
			LenderNodeID: lenderID,
		}); err != nil {
			http.Error(w, "failed to record granted lease: "+err.Error(), http.StatusInternalServerError)
			return
		}

		_ = s.store.AppendAudit(AuditEntry{
			Action:  "LEASE_GRANTED",
			Actor:   borrowerID,
			Profile: matched.Name,
			Agent:   effectiveAgent,
			Details: fmt.Sprintf("Auto-approved lease %s (%s) for %v to %s", leaseID, matched.Name, duration, borrowerID),
		})

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	// Manual approval pending
	reqID := generateID("req")
	expiresAt := time.Now().Add(30 * time.Minute)
	s.pendingMu.Lock()
	pr := &pendingRequest{
		info: PendingRequestInfo{
			RequestID: reqID,
			Request:   req,
			CreatedAt: time.Now(),
			ExpiresAt: expiresAt,
		},
		matched: matched,
	}
	s.pending[reqID] = pr
	s.pendingMu.Unlock()

	_ = s.store.SaveShareRequest(ShareRequestRecord{
		ID:             reqID,
		Direction:      "incoming",
		PeerID:         req.RequesterID,
		PeerIP:         req.RequesterIP,
		ProfileName:    matched.Name,
		Agent:          effectiveAgent,
		RequestedHours: req.RequestedHours,
		Status:         "pending",
		CreatedAt:      time.Now(),
		ExpiresAt:      expiresAt,
	})

	_ = s.store.AppendAudit(AuditEntry{
		Action:  "LEASE_REQUESTED",
		Actor:   req.RequesterID,
		Profile: matched.Name,
		Agent:   effectiveAgent,
		Details: fmt.Sprintf("Lease request %s created by %s for %dh", reqID, req.RequesterID, req.RequestedHours),
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(LeaseResponse{
		Status:    "pending",
		RequestID: reqID,
		Message:   "approval pending on host",
	})
}

func (s *Server) handlePending(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := requireLocalAdminRead(r); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	pending := s.GetPendingRequests()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(pending)
}

func (s *Server) handlePoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isPrivateOrVPNIP(r.RemoteAddr) {
		http.Error(w, "Forbidden: poll requests only accepted from private VPN / LAN subnets", http.StatusForbidden)
		return
	}
	reqID := r.URL.Query().Get("request_id")
	if reqID == "" {
		http.Error(w, "request_id is required", http.StatusBadRequest)
		return
	}

	s.pendingMu.Lock()
	resp, approved := s.approvedResults[reqID]
	denied := s.deniedResults[reqID]
	pr, pending := s.pending[reqID]
	s.pendingMu.Unlock()

	if approved {
		if time.Now().After(resp.ExpiresAt) {
			s.pendingMu.Lock()
			delete(s.approvedResults, reqID)
			s.pendingMu.Unlock()
			http.Error(w, "lease has expired", http.StatusGone)
			return
		}
		// Verify lease is not revoked
		leases := s.store.GetGrantedLeases()
		for _, gl := range leases {
			if gl.LeaseID == resp.LeaseID && gl.Revoked {
				s.pendingMu.Lock()
				delete(s.approvedResults, reqID)
				s.pendingMu.Unlock()
				http.Error(w, "lease was revoked", http.StatusGone)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	if denied {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":     "denied",
			"request_id": reqID,
			"message":    "Lease request was denied by host",
		})
		return
	}

	if pending {
		if time.Now().After(pr.info.ExpiresAt) {
			s.pendingMu.Lock()
			delete(s.pending, reqID)
			s.pendingMu.Unlock()
			http.Error(w, "request expired", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":     "pending",
			"request_id": reqID,
			"message":    "approval pending on host",
		})
		return
	}

	// Check SQLite for durable state
	rec, err := s.store.GetShareRequest(reqID)
	if err == nil && rec != nil {
		if rec.Status == "approved" {
			if rec.LeaseID != "" {
				leases := s.store.GetGrantedLeases()
				for _, gl := range leases {
					if gl.LeaseID == rec.LeaseID {
						if gl.Revoked || time.Now().After(gl.ExpiresAt) {
							http.Error(w, "lease has expired or was revoked", http.StatusGone)
							return
						}
						payload, _ := s.packageCredentials(gl.ProfileName, gl.Agent)
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(LeaseResponse{
							Status:       "approved",
							LeaseID:      gl.LeaseID,
							ProfileName:  gl.ProfileName,
							Agent:        gl.Agent,
							ExpiresAt:    gl.ExpiresAt,
							Payload:      payload,
							Signature:    gl.Signature,
							LenderNodeID: gl.LenderNodeID,
							BorrowerID:   gl.BorrowerID,
						})
						return
					}
				}
			}
			// Status is approved in SQLite, but lease payload is still being finalized or written.
			// Return status "pending" so the client continues polling instead of 404.
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":     "pending",
				"request_id": reqID,
				"message":    "approval completed, preparing credentials",
			})
			return
		}
		if rec.Status == "denied" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":     "denied",
				"request_id": reqID,
				"message":    "Lease request was denied by host",
			})
			return
		}
		if rec.Status == "cancelled" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":     "cancelled",
				"request_id": reqID,
				"message":    "Lease request was cancelled",
			})
			return
		}
		if rec.Status == "pending" {
			if time.Now().After(rec.ExpiresAt) {
				_ = s.store.UpdateRequestStatus(reqID, "expired", "", "Request expired")
				http.Error(w, "request expired", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":     "pending",
				"request_id": reqID,
				"message":    "approval pending on host",
			})
			return
		}
	}

	http.Error(w, "request not found or expired", http.StatusNotFound)
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isPrivateOrVPNIP(r.RemoteAddr) {
		http.Error(w, "Forbidden: cancellation requests only accepted from private VPN / LAN subnets", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req struct {
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RequestID == "" {
		http.Error(w, "request_id is required", http.StatusBadRequest)
		return
	}

	s.pendingMu.Lock()
	pr, exists := s.pending[req.RequestID]
	if exists {
		delete(s.pending, req.RequestID)
	}
	s.pendingMu.Unlock()

	actor := "remote"
	profile := ""
	agent := ""
	if exists {
		actor = pr.info.Request.RequesterID
		profile = pr.matched.Name
		agent = pr.matched.Agent
	} else if rec, _ := s.store.GetShareRequest(req.RequestID); rec != nil {
		actor = rec.PeerID
		profile = rec.ProfileName
		agent = rec.Agent
	}

	cancelled, _ := s.store.CancelShareRequest(req.RequestID)
	if !cancelled && !exists {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "message": "request was already decided or cancelled"})
		return
	}

	_ = s.store.AppendAudit(AuditEntry{
		Action:  "LEASE_CANCELLED",
		Actor:   actor,
		Profile: profile,
		Agent:   agent,
		Details: fmt.Sprintf("Lease request %s was cancelled by %s", req.RequestID, actor),
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (s *Server) handleLeaseStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isPrivateOrVPNIP(r.RemoteAddr) {
		http.Error(w, "Forbidden: status requests only accepted from private VPN / LAN subnets", http.StatusForbidden)
		return
	}
	leaseID := r.URL.Query().Get("lease_id")
	if leaseID == "" {
		http.Error(w, "lease_id is required", http.StatusBadRequest)
		return
	}

	leases := s.store.GetGrantedLeases()
	for _, gl := range leases {
		if gl.LeaseID == leaseID {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"lease_id": gl.LeaseID,
				"revoked":  gl.Revoked,
				"expired":  time.Now().After(gl.ExpiresAt),
				"active":   !gl.Revoked && time.Now().Before(gl.ExpiresAt),
			})
			return
		}
	}

	// Also check local borrowed profiles on disk (if this node is the borrower)
	if s.profilesDir != "" {
		entries, err := os.ReadDir(s.profilesDir)
		if err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				metaPath := filepath.Join(s.profilesDir, e.Name(), ".aim-lease.json")
				if data, err := os.ReadFile(metaPath); err == nil {
					var meta LeaseMeta
					if err := json.Unmarshal(data, &meta); err == nil && meta.LeaseID == leaseID {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"lease_id": meta.LeaseID,
							"revoked":  meta.Revoked,
							"expired":  time.Now().After(meta.ExpiresAt),
							"active":   !meta.Revoked && time.Now().Before(meta.ExpiresAt),
						})
						return
					}
				}
			}
		}
	}

	// Lease not found on host or borrower implies it was released, revoked or pruned
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"lease_id": leaseID,
		"revoked":  true,
		"expired":  true,
		"active":   false,
	})
}

func (s *Server) handleNotifyRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isPrivateOrVPNIP(r.RemoteAddr) {
		http.Error(w, "Forbidden: release notifications only accepted from private VPN / LAN subnets", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req struct {
		LeaseID    string `json:"lease_id"`
		BorrowerID string `json:"borrower_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.LeaseID == "" {
		http.Error(w, "lease_id is required", http.StatusBadRequest)
		return
	}
	if s.store == nil {
		http.Error(w, "Forbidden: share store unavailable", http.StatusForbidden)
		return
	}
	var granted *GrantedLease
	for _, gl := range s.store.GetGrantedLeases() {
		if gl.LeaseID == req.LeaseID {
			cp := gl
			granted = &cp
			break
		}
	}
	if granted == nil {
		http.Error(w, "Forbidden: unknown lease", http.StatusForbidden)
		return
	}
	if !callerMatchesGrantedBorrower(r.RemoteAddr, granted, req.BorrowerID) {
		http.Error(w, "Forbidden: caller does not match lease borrower", http.StatusForbidden)
		return
	}

	revoked, err := s.store.RevokeGrantedLease(req.LeaseID)
	if err == nil && revoked != nil {
		actor := req.BorrowerID
		if actor == "" {
			actor = r.RemoteAddr
		}
		_ = s.store.AppendAudit(AuditEntry{
			Action:  "LEASE_RELEASED",
			Actor:   actor,
			Profile: revoked.ProfileName,
			Agent:   revoked.Agent,
			Details: fmt.Sprintf("Borrower %s released lease %s for profile %s", actor, req.LeaseID, revoked.ProfileName),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (s *Server) findLeaseMetaByID(mgr *LeaseManager, leaseID string) (*LeaseMeta, int, string) {
	profiles, err := os.ReadDir(s.profilesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, http.StatusForbidden, "Forbidden: lease not found for revocation verification"
		}
		return nil, http.StatusInternalServerError, "Failed to inspect local leases"
	}
	for _, entry := range profiles {
		if !entry.IsDir() {
			continue
		}
		meta, metaErr := mgr.GetLeaseMeta(entry.Name())
		if metaErr == nil && meta != nil && meta.LeaseID == leaseID {
			return meta, 0, ""
		}
	}
	return nil, http.StatusForbidden, "Forbidden: unknown lease ID"
}

func (s *Server) findPinnedPeerPublicKey(lenderID string) (ed25519.PublicKey, bool) {
	for _, p := range s.store.GetPeers() {
		if (p.ID == lenderID || strings.EqualFold(p.HostName, lenderID) || p.VPNIP == lenderID) &&
			len(p.PublicKey) == ed25519.PublicKeySize {
			return p.PublicKey, true
		}
	}
	return nil, false
}

func (s *Server) verifyRevocationRequest(mgr *LeaseManager, leaseID, signature string) (int, string) {
	meta, status, msg := s.findLeaseMetaByID(mgr, leaseID)
	if status != 0 {
		return status, msg
	}
	lenderID := meta.LenderNodeID
	if lenderID == "" {
		lenderID = meta.SourcePeer
	}
	if lenderID == "" {
		return http.StatusForbidden, "Forbidden: lender identity missing from lease metadata"
	}
	pinnedPubKey, ok := s.findPinnedPeerPublicKey(lenderID)
	if !ok {
		return http.StatusForbidden, "Forbidden: lender public key is not pinned in peers.json"
	}
	if signature == "" || !VerifyRevocationSignature(pinnedPubKey, leaseID, lenderID, signature) {
		return http.StatusForbidden, "Forbidden: invalid or missing lender revocation signature"
	}
	return 0, ""
}

func (s *Server) handleNotifyRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isPrivateOrVPNIP(r.RemoteAddr) {
		http.Error(w, "Forbidden: revoke notifications only accepted from private VPN / LAN subnets", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req struct {
		LeaseID   string `json:"lease_id"`
		LenderID  string `json:"lender_id,omitempty"`
		Signature string `json:"signature,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.LeaseID == "" {
		http.Error(w, "lease_id is required", http.StatusBadRequest)
		return
	}

	if s.store == nil {
		http.Error(w, "Forbidden: share store not configured for revocation verification", http.StatusForbidden)
		return
	}

	mgr := NewLeaseManager(s.profilesDir)
	status, msg := s.verifyRevocationRequest(mgr, req.LeaseID, req.Signature)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}

	localProf, err := mgr.RevokeLeaseByID(req.LeaseID)
	if err == nil && localProf != "" {
		_ = s.store.AppendAudit(AuditEntry{
			Action:  "LEASE_REVOKED",
			Actor:   "host",
			Profile: localProf,
			Details: fmt.Sprintf("Host revoked lease %s; local sandbox access disabled", req.LeaseID),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := requireLocalAdmin(r); err != nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req struct {
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RequestID == "" {
		http.Error(w, "request_id is required", http.StatusBadRequest)
		return
	}
	resp, err := s.ApproveRequest(req.RequestID)
	if err != nil {
		switch {
		case errors.Is(err, errRequestNotFound):
			http.Error(w, "request not found", http.StatusNotFound)
		case errors.Is(err, errRequestNotPending):
			http.Error(w, "request is not pending", http.StatusConflict)
		case errors.Is(err, errRequestExpired):
			http.Error(w, "request has expired", http.StatusGone)
		default:
			http.Error(w, "failed to approve request", http.StatusBadRequest)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleDeny(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := requireLocalAdmin(r); err != nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req struct {
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RequestID == "" {
		http.Error(w, "request_id is required", http.StatusBadRequest)
		return
	}
	if err := s.DenyRequest(req.RequestID); err != nil {
		switch {
		case errors.Is(err, errRequestNotFound):
			http.Error(w, "request not found", http.StatusNotFound)
		case errors.Is(err, errRequestNotPending):
			http.Error(w, "request is not pending", http.StatusConflict)
		case errors.Is(err, errRequestExpired):
			http.Error(w, "request has expired", http.StatusGone)
		default:
			http.Error(w, "failed to deny request", http.StatusBadRequest)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (s *Server) GetPendingRequests() []PendingRequestInfo {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	seen := make(map[string]bool)
	var result []PendingRequestInfo
	now := time.Now()

	for id, pr := range s.pending {
		if now.After(pr.info.ExpiresAt) {
			delete(s.pending, id)
			continue
		}
		seen[id] = true
		result = append(result, pr.info)
	}

	// Also retrieve unexpired pending requests persisted in SQLite
	dbReqs := s.store.GetPendingIncomingRequests()
	for _, r := range dbReqs {
		if !seen[r.ID] && now.Before(r.ExpiresAt) {
			seen[r.ID] = true
			result = append(result, r.ToPendingInfo())
		}
	}

	return result
}

func (s *Server) ApproveRequest(reqID string) (*LeaseResponse, error) {
	s.pendingMu.Lock()
	if resp, ok := s.approvedResults[reqID]; ok {
		s.pendingMu.Unlock()
		return resp, nil
	}
	if s.deniedResults[reqID] {
		s.pendingMu.Unlock()
		return nil, fmt.Errorf("%w: request %s was denied", errRequestNotPending, reqID)
	}
	pr, exists := s.pending[reqID]
	s.pendingMu.Unlock()

	if s.store == nil {
		return nil, errors.New("share store not configured")
	}

	var (
		profileName    string
		agent          string
		requesterID    string
		requesterIP    string
		requestedHours int
	)

	if exists {
		profileName = pr.matched.Name
		agent = pr.matched.Agent
		if reqAgent := strings.TrimSpace(pr.info.Request.Agent); reqAgent != "" && reqAgent != "all" {
			agent = reqAgent
		}
		requesterID = pr.info.Request.RequesterID
		requesterIP = pr.info.Request.RequesterIP
		requestedHours = pr.info.Request.RequestedHours
	} else {
		// Look up in SQLite
		rec, err := s.store.GetShareRequest(reqID)
		if err != nil || rec == nil {
			return nil, fmt.Errorf("%w: request %s", errRequestNotFound, reqID)
		}
		if rec.Status == "approved" && rec.LeaseID != "" {
			leases := s.store.GetGrantedLeases()
			for _, gl := range leases {
				if gl.LeaseID == rec.LeaseID {
					payload, err := s.packageCredentials(gl.ProfileName, gl.Agent)
					if err != nil {
						return nil, fmt.Errorf("failed to read credentials for approved lease %s: %w", gl.LeaseID, err)
					}
					return &LeaseResponse{
						Status:       "approved",
						LeaseID:      gl.LeaseID,
						ProfileName:  gl.ProfileName,
						Agent:        gl.Agent,
						ExpiresAt:    gl.ExpiresAt,
						Payload:      payload,
						Signature:    gl.Signature,
						LenderNodeID: gl.LenderNodeID,
						BorrowerID:   gl.BorrowerID,
					}, nil
				}
			}
		}
		if rec.Status != "pending" {
			return nil, fmt.Errorf("%w: request %s has status %s", errRequestNotPending, reqID, rec.Status)
		}
		if time.Now().After(rec.ExpiresAt) {
			_ = s.store.UpdateRequestStatus(reqID, "expired", "", "Request expired")
			return nil, fmt.Errorf("%w: request %s", errRequestExpired, reqID)
		}

		profileName = rec.ProfileName
		agent = rec.Agent
		requesterID = rec.PeerID
		requesterIP = rec.PeerIP
		requestedHours = rec.RequestedHours
	}

	duration := time.Duration(requestedHours) * time.Hour
	if duration <= 0 {
		duration = 2 * time.Hour
	}
	for _, p := range s.store.GetAllSharedProfiles() {
		if p.Name == profileName && p.MaxLeaseTTL > 0 && duration > p.MaxLeaseTTL {
			duration = p.MaxLeaseTTL
			break
		}
	}

	expiresAt := time.Now().Add(duration)
	leaseID := generateID("ls")

	payload, err := s.packageCredentials(profileName, agent)
	if err != nil && exists && pr.matched.Agent != "" && agent != pr.matched.Agent {
		agent = pr.matched.Agent
		payload, err = s.packageCredentials(profileName, agent)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read credentials: %w", err)
	}

	detectedAgents := DetectAgentsInFiles(payload.Files)
	lenderID := s.nodeID
	if lenderID == "" {
		lenderID, _ = os.Hostname()
	}
	expiresAtStr := expiresAt.UTC().Format(time.RFC3339)
	sig := ""
	if priv := s.PrivateKey(); len(priv) > 0 {
		sig = SignLease(priv, leaseID, lenderID, requesterID, profileName, agent, expiresAtStr)
	}

	resp := &LeaseResponse{
		Status:       "approved",
		LeaseID:      leaseID,
		ProfileName:  profileName,
		Agent:        agent,
		Agents:       detectedAgents,
		ExpiresAt:    expiresAt,
		Payload:      payload,
		Signature:    sig,
		LenderNodeID: lenderID,
		BorrowerID:   requesterID,
	}

	s.approveMu.Lock()
	defer s.approveMu.Unlock()

	// Persist granted lease and commit status transition atomically before exposing approved result.
	transitioned, err := s.store.ApproveShareRequestGrant(reqID, GrantedLease{
		LeaseID:      leaseID,
		ProfileName:  profileName,
		Agent:        agent,
		Agents:       detectedAgents,
		BorrowerID:   requesterID,
		BorrowerIP:   requesterIP,
		GrantedAt:    time.Now(),
		ExpiresAt:    expiresAt,
		Revoked:      false,
		AutoApproved: false,
		Signature:    sig,
		LenderNodeID: lenderID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to approve request %s: %w", reqID, err)
	}
	if !transitioned {
		// Check current status for idempotent replay or rejection reason
		rec, _ := s.store.GetShareRequest(reqID)
		if rec != nil && rec.Status == "approved" && rec.LeaseID != "" {
			leases := s.store.GetGrantedLeases()
			for _, gl := range leases {
				if gl.LeaseID == rec.LeaseID {
					approvedPayload, _ := s.packageCredentials(gl.ProfileName, gl.Agent)
					return &LeaseResponse{
						Status:       "approved",
						LeaseID:      gl.LeaseID,
						ProfileName:  gl.ProfileName,
						Agent:        gl.Agent,
						ExpiresAt:    gl.ExpiresAt,
						Payload:      approvedPayload,
						Signature:    gl.Signature,
						LenderNodeID: gl.LenderNodeID,
						BorrowerID:   gl.BorrowerID,
					}, nil
				}
			}
		}
		if rec != nil {
			return nil, fmt.Errorf("%w: cannot approve request %s (status %s)", errRequestNotPending, reqID, rec.Status)
		}
		return nil, fmt.Errorf("%w: request %s was already decided or cancelled", errRequestNotPending, reqID)
	}

	s.pendingMu.Lock()
	delete(s.pending, reqID)
	s.approvedResults[reqID] = resp
	s.pendingMu.Unlock()

	_ = s.store.AppendAudit(AuditEntry{
		Action:  "LEASE_GRANTED",
		Actor:   requesterID,
		Profile: profileName,
		Agent:   agent,
		Details: fmt.Sprintf("Manually approved lease %s (%s) for %v to %s", leaseID, profileName, duration, requesterID),
	})

	return resp, nil
}

func (s *Server) DenyRequest(reqID string) error {
	s.pendingMu.Lock()
	if s.deniedResults[reqID] {
		s.pendingMu.Unlock()
		return nil
	}
	if _, ok := s.approvedResults[reqID]; ok {
		s.pendingMu.Unlock()
		return fmt.Errorf("%w: request %s was already approved", errRequestNotPending, reqID)
	}
	pr, exists := s.pending[reqID]
	s.pendingMu.Unlock()

	if s.store == nil {
		return errors.New("share store not configured")
	}

	var (
		actor   = "unknown"
		profile = ""
		agent   = ""
	)
	if exists {
		actor = pr.info.Request.RequesterID
		profile = pr.matched.Name
		agent = pr.matched.Agent
	} else {
		rec, err := s.store.GetShareRequest(reqID)
		if err != nil || rec == nil {
			return fmt.Errorf("%w: request %s", errRequestNotFound, reqID)
		}
		actor = rec.PeerID
		profile = rec.ProfileName
		agent = rec.Agent
	}

	transitioned, err := s.store.TransitionRequestStatus(reqID, "pending", "denied", "", "Host denied request")
	if err != nil {
		return fmt.Errorf("failed to transition request status: %w", err)
	}
	if !transitioned {
		rec, _ := s.store.GetShareRequest(reqID)
		if rec != nil {
			return fmt.Errorf("%w: request %s status is %s", errRequestNotPending, reqID, rec.Status)
		}
		return fmt.Errorf("%w: request %s was already decided", errRequestNotPending, reqID)
	}

	// Update cached memory state ONLY after database transition successfully commits
	s.pendingMu.Lock()
	delete(s.pending, reqID)
	s.deniedResults[reqID] = true
	s.pendingMu.Unlock()

	_ = s.store.AppendAudit(AuditEntry{
		Action:  "LEASE_DENIED",
		Actor:   "local",
		Profile: profile,
		Agent:   agent,
		Details: fmt.Sprintf("Host denied request %s from %s", reqID, actor),
	})
	return nil
}

func (s *Server) packageCredentials(profileName, agent string) (*SharePayload, error) {
	return PackageProfileCredentials(s.profilesDir, profileName, agent)
}

// PackageProfileCredentials extracts relevant agent credentials for the specified profile.
// If the profile contains multiple agent credentials, all available agent credentials are packaged
// so the borrower can run any of the configured agent engines.
func PackageProfileCredentials(profilesDir, profileName, agent string) (*SharePayload, error) {
	cleanProfilesRoot := filepath.Clean(profilesDir)
	cleanProfDir := filepath.Clean(filepath.Join(profilesDir, profileName))
	if !strings.HasPrefix(cleanProfDir, cleanProfilesRoot+string(filepath.Separator)) {
		return nil, fmt.Errorf("invalid profile name %q: path traversal", profileName)
	}
	profDir := cleanProfDir
	files := make(map[string]string)

	packageAgent := func(ag string) {
		switch ag {
		case "claude":
			for _, rel := range []string{
				".claude/.credentials.json",
				".claude/auth.json",
				".claude.json",
				".claude/.claude.json",
			} {
				p := filepath.Join(profDir, filepath.FromSlash(rel))
				if data, err := os.ReadFile(p); err == nil && len(data) > 0 {
					files[rel] = base64.StdEncoding.EncodeToString(data)
				}
			}
			// If credentials are not on disk, read exclusively from the selected profile's scoped Keychain service
			if _, hasCreds := files[".claude/.credentials.json"]; !hasCreds {
				claudeDir := filepath.Join(profDir, ".claude")
				if tokData := profile.ReadScopedClaudeKeychainCredentials(claudeDir); len(tokData) > 0 {
					files[".claude/.credentials.json"] = base64.StdEncoding.EncodeToString(tokData)
				}
			}
		case "codex":
			for _, rel := range []string{
				".codex/auth.json",
				".codex/config.toml",
				".config/codex/auth.json",
			} {
				p := filepath.Join(profDir, filepath.FromSlash(rel))
				if data, err := os.ReadFile(p); err == nil && len(data) > 0 {
					files[rel] = base64.StdEncoding.EncodeToString(data)
				}
			}
		case "agy":
			for _, rel := range []string{
				".gemini/antigravity-cli/antigravity-oauth-token",
				".gemini/antigravity-cli/config.json",
				".config/gcloud/application_default_credentials.json",
			} {
				p := filepath.Join(profDir, filepath.FromSlash(rel))
				if data, err := os.ReadFile(p); err == nil && len(data) > 0 {
					files[rel] = base64.StdEncoding.EncodeToString(data)
				}
			}
		case "gemini":
			for _, rel := range []string{
				".gemini/gemini-oauth-token",
				".gemini/oauth.json",
			} {
				p := filepath.Join(profDir, filepath.FromSlash(rel))
				if data, err := os.ReadFile(p); err == nil && len(data) > 0 {
					files[rel] = base64.StdEncoding.EncodeToString(data)
				}
			}
		}
	}

	if agent != "" && agent != "all" {
		packageAgent(agent)
	} else {
		// Package all available agent credentials if agent is "all" or unspecified
		for _, candidate := range []string{"claude", "codex", "agy", "gemini"} {
			packageAgent(candidate)
		}
	}

	if len(files) == 0 {
		return nil, fmt.Errorf("no credentials found for profile %q (agent %s)", profileName, agent)
	}

	return &SharePayload{Files: files}, nil
}

// DetectAgentsInFiles determines which agent adapters have valid credential files in the payload map.
func DetectAgentsInFiles(files map[string]string) []string {
	detected := make([]string, 0)
	seen := make(map[string]bool)
	for rel := range files {
		slash := filepath.ToSlash(rel)
		if strings.HasPrefix(slash, ".claude") && !seen["claude"] {
			detected = append(detected, "claude")
			seen["claude"] = true
		} else if strings.HasPrefix(slash, ".codex") && !seen["codex"] {
			detected = append(detected, "codex")
			seen["codex"] = true
		} else if strings.HasPrefix(slash, ".gemini/antigravity") && !seen["agy"] {
			detected = append(detected, "agy")
			seen["agy"] = true
		} else if strings.HasPrefix(slash, ".gemini") && !seen["gemini"] {
			detected = append(detected, "gemini")
			seen["gemini"] = true
		}
	}
	return detected
}

func (s *Server) populateProfileAgents(p *SharedProfileConfig) {
	if len(p.Agents) > 0 {
		return
	}
	seen := make(map[string]bool)
	var agents []string
	if p.Agent != "" {
		agents = append(agents, p.Agent)
		seen[p.Agent] = true
	}
	if s.profilesDir != "" {
		profDir := filepath.Join(s.profilesDir, p.Name)
		checkAgent := func(ag string, paths ...string) {
			if seen[ag] {
				return
			}
			for _, rel := range paths {
				if _, err := os.Stat(filepath.Join(profDir, rel)); err == nil {
					agents = append(agents, ag)
					seen[ag] = true
					break
				}
			}
		}
		checkAgent("claude", ".claude/.credentials.json", ".claude/auth.json", ".claude.json")
		checkAgent("codex", ".codex/auth.json", ".codex/config.toml", ".config/codex/auth.json")
		checkAgent("agy", ".gemini/antigravity-cli/antigravity-oauth-token", ".gemini/antigravity-cli/config.json")
		checkAgent("gemini", ".gemini/gemini-oauth-token", ".gemini/oauth.json")
	}
	if len(agents) > 0 {
		p.Agents = agents
		if p.Agent == "" {
			p.Agent = agents[0]
		}
	}
}

// GenerateID produces a unique prefixed identifier with 128-bit cryptographic random bytes.
func GenerateID(prefix string) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

func generateID(prefix string) string {
	return GenerateID(prefix)
}
