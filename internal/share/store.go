package share

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/merge"
)

type ShareStore struct {
	aimDir       string
	shareFile    string
	peerFile     string
	grantedFile  string
	auditFile    string
	scheduleFile string
	db           *ShareDB
	dbErr        error
	mu           sync.RWMutex
}

func NewStore(aimDir string) *ShareStore {
	db, err := NewShareDB(aimDir)
	return &ShareStore{
		aimDir:       aimDir,
		shareFile:    filepath.Join(aimDir, "share.json"),
		peerFile:     filepath.Join(aimDir, "peers.json"),
		grantedFile:  filepath.Join(aimDir, "granted_leases.json"),
		auditFile:    filepath.Join(aimDir, "share_audit.json"),
		scheduleFile: filepath.Join(aimDir, "share_schedules.json"),
		db:           db,
		dbErr:        err,
	}
}

// DBError returns any error encountered initializing the share database during NewStore.
func (s *ShareStore) DBError() error {
	return s.dbErr
}

// EnableProfile shares a profile, or changes the settings of a shared one. The dashboard calls this for every change of
// a setting, with the agent that it shows for the profile, so agent and limit of a profile shared before stay.
func (s *ShareStore) EnableProfile(profileName, agent string, autoApprove bool, ttl time.Duration) error {
	return s.enableProfile(SharedProfileConfig{Name: profileName, Agent: agent, AutoApprove: autoApprove, MaxLeaseTTL: ttl})
}

// EnableProfileFor shares a profile for agent alone, or without a limit when agent is "all".
func (s *ShareStore) EnableProfileFor(profileName, agent string, autoApprove bool, ttl time.Duration) error {
	limit := []string{agent}
	if agent == "all" {
		limit = []string{}
	} else if !canBeLent(agent) {
		return fmt.Errorf("unknown agent %q: use claude, codex, gemini, agy or all", agent)
	}
	return s.enableProfile(SharedProfileConfig{Name: profileName, Agent: agent, Agents: limit, AutoApprove: autoApprove, MaxLeaseTTL: ttl})
}

// enableProfile saves shared as enabled. What it does not set, by a nil Agents or no MaxLeaseTTL, keeps its saved value.
func (s *ShareStore) enableProfile(shared SharedProfileConfig) error {
	return s.updateShares(func(configs []SharedProfileConfig) []SharedProfileConfig {
		shared.Enabled = true
		index := slices.IndexFunc(configs, func(c SharedProfileConfig) bool { return c.Name == shared.Name })
		if index < 0 {
			shared.MaxLeaseTTL = leaseTTL(shared.MaxLeaseTTL)
			return append(configs, shared)
		}
		saved := configs[index]
		if shared.Agents == nil {
			shared.Agent, shared.Agents = cmp.Or(saved.Agent, shared.Agent), saved.Agents
		}
		shared.MaxLeaseTTL = leaseTTL(shared.MaxLeaseTTL, saved.MaxLeaseTTL)
		updated := slices.Clone(configs)
		updated[index] = shared
		return updated
	})
}

// RegisterProfile records or updates profile sharing settings without forcibly enabling it if it was disabled.
func (s *ShareStore) RegisterProfile(profileName, agent string, enabled bool, autoApprove bool, ttl time.Duration) error {
	return s.updateShares(func(configs []SharedProfileConfig) []SharedProfileConfig {
		index := slices.IndexFunc(configs, func(c SharedProfileConfig) bool { return c.Name == profileName })
		if index < 0 {
			return append(configs, SharedProfileConfig{
				Name:        profileName,
				Agent:       agent,
				AutoApprove: autoApprove,
				MaxLeaseTTL: leaseTTL(ttl),
				Enabled:     enabled,
			})
		}
		saved := configs[index]
		if len(saved.Agents) == 0 || slices.Contains(saved.Agents, agent) {
			saved.Agent = agent
		}
		saved.AutoApprove = autoApprove
		saved.MaxLeaseTTL = leaseTTL(ttl, saved.MaxLeaseTTL)
		updated := slices.Clone(configs)
		updated[index] = saved
		return updated
	})
}

// leaseTTL returns the first of ttls that is a duration, or the default.
func leaseTTL(ttls ...time.Duration) time.Duration {
	for _, ttl := range ttls {
		if ttl > 0 {
			return ttl
		}
	}
	return 4 * time.Hour
}

// DisableProfile stops sharing a profile and forgets its settings, a limit to one agent included.
func (s *ShareStore) DisableProfile(profileName string) error {
	return s.updateShares(func(configs []SharedProfileConfig) []SharedProfileConfig {
		return slices.DeleteFunc(slices.Clone(configs), func(c SharedProfileConfig) bool { return c.Name == profileName })
	})
}

// updateShares replaces the saved settings by what change makes of them. The file lock keeps a command and the
// dashboard from undoing each other's changes, and settings that cannot be read are not replaced: a limit to one agent
// would be lost with them.
func (s *ShareStore) updateShares(change func([]SharedProfileConfig) []SharedProfileConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, err := merge.LockExclusive(s.shareFile+".lock", storeLockTimeout)
	if err != nil {
		return fmt.Errorf("lock the sharing settings: %w", err)
	}
	defer func() { _ = lock.Unlock() }()

	var configs []SharedProfileConfig
	data, err := os.ReadFile(s.shareFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read the sharing settings: %w", err)
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &configs); err != nil {
			return fmt.Errorf("%s is damaged, so the sharing settings were not changed; repair or remove it: %w", s.shareFile, err)
		}
	}
	return s.saveSharesLocked(change(configs))
}

func (s *ShareStore) GetSharedProfiles() []SharedProfileConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	all := s.loadSharesLocked()
	active := make([]SharedProfileConfig, 0, len(all))
	for _, c := range all {
		if c.Enabled {
			active = append(active, c)
		}
	}
	return active
}

// GetAllSharedProfiles returns all registered profiles, including those with Enabled=false.
func (s *ShareStore) GetAllSharedProfiles() []SharedProfileConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadSharesLocked()
}

func (s *ShareStore) loadSharesLocked() []SharedProfileConfig {
	data, err := os.ReadFile(s.shareFile)
	if err != nil {
		return []SharedProfileConfig{}
	}
	var configs []SharedProfileConfig
	_ = json.Unmarshal(data, &configs)
	if configs == nil {
		return []SharedProfileConfig{}
	}
	return configs
}

func stripPortAndZone(raw string) string {
	s := strings.TrimSpace(raw)
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	s = strings.Trim(s, "[]")
	if idx := strings.IndexByte(s, '%'); idx >= 0 {
		s = s[:idx]
	}
	return s
}

func (s *ShareStore) saveSharesLocked(configs []SharedProfileConfig) error {
	_ = os.MkdirAll(s.aimDir, 0o700)
	data, err := json.MarshalIndent(configs, "", "  ")
	if err != nil {
		return err
	}
	return merge.AtomicWrite(s.shareFile, data, 0o600)
}

func (s *ShareStore) GetGlobalMode() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	data, err := os.ReadFile(filepath.Join(s.aimDir, "share_global.json"))
	if err != nil {
		return "off"
	}
	var m struct {
		Mode string `json:"mode"`
	}
	if err := json.Unmarshal(data, &m); err != nil || m.Mode == "" {
		return "off"
	}
	return m.Mode
}

func (s *ShareStore) SetGlobalMode(mode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mode != "off" && mode != "request" && mode != "auto" {
		mode = "off"
	}
	_ = os.MkdirAll(s.aimDir, 0o700)
	target := filepath.Join(s.aimDir, "share_global.json")
	data, err := json.MarshalIndent(map[string]string{"mode": mode}, "", "  ")
	if err != nil {
		return err
	}
	return merge.AtomicWrite(target, data, 0o600)
}

func (s *ShareStore) SaveGrantedLease(lease GrantedLease) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveGrantedLeaseLocked(lease)
}

func (s *ShareStore) saveGrantedLeaseLocked(lease GrantedLease) error {
	var leases []GrantedLease
	if data, err := os.ReadFile(s.grantedFile); err == nil {
		_ = json.Unmarshal(data, &leases)
	}

	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	var retained []GrantedLease
	found := false
	for _, l := range leases {
		if l.LeaseID == lease.LeaseID {
			retained = append(retained, lease)
			found = true
		} else if l.GrantedAt.After(cutoff) || l.ExpiresAt.After(cutoff) {
			retained = append(retained, l)
		}
	}
	if !found {
		retained = append(retained, lease)
	}

	// Retain all active leases. Limit only expired or revoked leases to the 100 newest.
	now := time.Now()
	var active []GrantedLease
	var inactive []GrantedLease
	for _, l := range retained {
		if !l.Revoked && now.Before(l.ExpiresAt) {
			active = append(active, l)
		} else {
			inactive = append(inactive, l)
		}
	}
	if len(inactive) > 100 {
		inactive = inactive[len(inactive)-100:]
	}

	finalList := make([]GrantedLease, 0, len(active)+len(inactive))
	finalList = append(finalList, active...)
	finalList = append(finalList, inactive...)

	data, err := json.MarshalIndent(finalList, "", "  ")
	if err != nil {
		return err
	}
	return merge.AtomicWrite(s.grantedFile, data, 0o600)
}

func (s *ShareStore) deleteGrantedLeaseLocked(leaseID string) error {
	data, err := os.ReadFile(s.grantedFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var leases []GrantedLease
	if err := json.Unmarshal(data, &leases); err != nil {
		return err
	}
	filtered := leases[:0]
	for _, l := range leases {
		if l.LeaseID != leaseID {
			filtered = append(filtered, l)
		}
	}
	out, err := json.MarshalIndent(filtered, "", "  ")
	if err != nil {
		return err
	}
	return merge.AtomicWrite(s.grantedFile, out, 0o600)
}

// ApproveShareRequestGrant persists the granted lease before transitioning reqID from
// "pending" to "approved" in SQLite, rolling back the granted lease on failure or lost race.
func (s *ShareStore) ApproveShareRequestGrant(reqID string, lease GrantedLease) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.db == nil {
		if s.dbErr != nil {
			return false, fmt.Errorf("share database unavailable: %w", s.dbErr)
		}
		return false, errors.New("share database unavailable")
	}

	if err := s.saveGrantedLeaseLocked(lease); err != nil {
		return false, fmt.Errorf("save granted lease: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	transitioned, err := s.db.TransitionRequestStatus(ctx, reqID, "pending", "approved", lease.LeaseID, "")
	if err != nil {
		if rbErr := s.deleteGrantedLeaseLocked(lease.LeaseID); rbErr != nil {
			return false, fmt.Errorf("transition request status: %w (rollback failed: %w)", err, rbErr)
		}
		return false, err
	}
	if !transitioned {
		if rbErr := s.deleteGrantedLeaseLocked(lease.LeaseID); rbErr != nil {
			return false, fmt.Errorf("rollback unapproved grant: %w", rbErr)
		}
		return false, nil
	}
	return true, nil
}

func (s *ShareStore) pruneExpiredGrantedLeasesLocked() ([]GrantedLease, int) {
	data, err := os.ReadFile(s.grantedFile)
	if err != nil {
		return nil, 0
	}
	var leases []GrantedLease
	if err := json.Unmarshal(data, &leases); err != nil {
		return nil, 0
	}
	now := time.Now()
	var active []GrantedLease
	pruned := 0
	for _, l := range leases {
		if !l.Revoked && now.Before(l.ExpiresAt) {
			active = append(active, l)
		} else {
			pruned++
		}
	}
	return active, pruned
}

// GetGrantedLeases returns all retained granted leases (active, revoked, and recent expired history within 7 days).
func (s *ShareStore) GetGrantedLeases() []GrantedLease {
	s.mu.Lock()
	defer s.mu.Unlock()

	leases := make([]GrantedLease, 0)
	if data, err := os.ReadFile(s.grantedFile); err == nil {
		_ = json.Unmarshal(data, &leases)
	}
	return leases
}

// GetActiveGrantedLeases returns only currently active, non-revoked leases.
func (s *ShareStore) GetActiveGrantedLeases() []GrantedLease {
	s.mu.Lock()
	defer s.mu.Unlock()

	active, _ := s.pruneExpiredGrantedLeasesLocked()
	return active
}

func (s *ShareStore) PruneExpiredGrantedLeases() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	active, pruned := s.pruneExpiredGrantedLeasesLocked()
	if pruned > 0 {
		data, err := json.MarshalIndent(active, "", "  ")
		if err == nil {
			_ = merge.AtomicWrite(s.grantedFile, data, 0o600)
		}
	}
	return pruned
}

func (s *ShareStore) RevokeGrantedLease(leaseID string) (*GrantedLease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var leases []GrantedLease
	if data, err := os.ReadFile(s.grantedFile); err == nil {
		_ = json.Unmarshal(data, &leases)
	}

	var revoked *GrantedLease
	for i := range leases {
		if leases[i].LeaseID == leaseID {
			leases[i].Revoked = true
			revoked = &leases[i]
			break
		}
	}
	if revoked == nil {
		return nil, fmt.Errorf("lease %s not found", leaseID)
	}

	data, err := json.MarshalIndent(leases, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := merge.AtomicWrite(s.grantedFile, data, 0o600); err != nil {
		return nil, err
	}
	return revoked, nil
}

func (s *ShareStore) AppendAudit(entry AuditEntry) error {
	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err := s.db.AppendAudit(ctx, entry)
		if err == nil {
			return nil
		}
		logger.Debug("[share] SQLite AppendAudit failed, falling back to JSON: %v", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if entry.ID == "" {
		entry.ID = GenerateID("aud")
	}
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now()
	}

	var logs []AuditEntry
	if data, err := os.ReadFile(s.auditFile); err == nil {
		_ = json.Unmarshal(data, &logs)
	}

	// Prepend so newest is first, bounded to 500 entries
	logs = append([]AuditEntry{entry}, logs...)
	if len(logs) > 500 {
		logs = logs[:500]
	}

	_ = os.MkdirAll(s.aimDir, 0o700)
	data, err := json.MarshalIndent(logs, "", "  ")
	if err != nil {
		return err
	}
	return merge.AtomicWrite(s.auditFile, data, 0o600)
}

func (s *ShareStore) GetAuditLogs(limit int) []AuditEntry {
	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		logs, err := s.db.GetAuditLogs(ctx, limit)
		if err == nil {
			return logs
		}
		logger.Debug("[share] SQLite GetAuditLogs failed, falling back to JSON: %v", err)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	data, err := os.ReadFile(s.auditFile)
	if err != nil {
		return nil
	}
	var logs []AuditEntry
	if err := json.Unmarshal(data, &logs); err != nil {
		return nil
	}
	if limit > 0 && len(logs) > limit {
		return logs[:limit]
	}
	return logs
}

// GetAuditCount returns the total number of audit logs in the system.
func (s *ShareStore) GetAuditCount() int {
	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		count, err := s.db.GetAuditCount(ctx)
		if err == nil {
			return count
		}
		logger.Debug("[share] SQLite GetAuditCount failed, falling back to JSON: %v", err)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	data, err := os.ReadFile(s.auditFile)
	if err != nil {
		return 0
	}
	var logs []AuditEntry
	if err := json.Unmarshal(data, &logs); err != nil {
		return 0
	}
	return len(logs)
}

// SaveShareRequest persists a lease request (incoming or outgoing) in SQLite.
func (s *ShareStore) SaveShareRequest(req ShareRequestRecord) error {
	if s.db == nil {
		if s.dbErr != nil {
			return fmt.Errorf("share database unavailable: %w", s.dbErr)
		}
		return fmt.Errorf("share database unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.db.SaveRequest(ctx, req)
}

// GetShareRequest retrieves a request by ID.
func (s *ShareStore) GetShareRequest(id string) (*ShareRequestRecord, error) {
	if s.db == nil {
		if s.dbErr != nil {
			return nil, fmt.Errorf("share database unavailable: %w", s.dbErr)
		}
		return nil, fmt.Errorf("share database unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.db.GetRequest(ctx, id)
}

// GetPendingIncomingRequests returns all active incoming requests awaiting manual host approval.
func (s *ShareStore) GetPendingIncomingRequests() []ShareRequestRecord {
	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if reqs, err := s.db.GetPendingIncomingRequests(ctx); err == nil {
			return reqs
		}
	}
	return nil
}

// GetPendingOutgoingRequests returns all active outgoing requests sent by this node.
func (s *ShareStore) GetPendingOutgoingRequests() []ShareRequestRecord {
	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if reqs, err := s.db.GetPendingOutgoingRequests(ctx); err == nil {
			return reqs
		}
	}
	return nil
}

// UpdateRequestStatus updates status, lease ID, and error message for a request.
func (s *ShareStore) UpdateRequestStatus(id, status, leaseID, errMsg string) error {
	if s.db == nil {
		if s.dbErr != nil {
			return fmt.Errorf("share database unavailable: %w", s.dbErr)
		}
		return fmt.Errorf("share database unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.db.UpdateRequestStatus(ctx, id, status, leaseID, errMsg)
}

// TransitionRequestStatus atomically updates status from fromStatus to toStatus.
// Returns (true, nil) if successfully transitioned, or (false, nil) if the request was not in fromStatus.
func (s *ShareStore) TransitionRequestStatus(id, fromStatus, toStatus, leaseID, errMsg string) (bool, error) {
	if s.db == nil {
		if s.dbErr != nil {
			return false, fmt.Errorf("share database unavailable: %w", s.dbErr)
		}
		return false, errors.New("share database unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.db.TransitionRequestStatus(ctx, id, fromStatus, toStatus, leaseID, errMsg)
}

// CancelShareRequest marks a request as cancelled if it is currently pending.
// Returns (true, nil) if successfully cancelled, or (false, nil) if not pending or not found.
func (s *ShareStore) CancelShareRequest(id string) (bool, error) {
	if s.db == nil {
		if s.dbErr != nil {
			return false, fmt.Errorf("share database unavailable: %w", s.dbErr)
		}
		return false, errors.New("share database unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.db.CancelRequest(ctx, id)
}

// Close releases the SQLite connection pool if open.
func (s *ShareStore) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *ShareStore) GetSchedules() []SchedulePolicy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadSchedulesLocked()
}

func (s *ShareStore) loadSchedulesLocked() []SchedulePolicy {
	data, err := os.ReadFile(s.scheduleFile)
	if err != nil {
		return nil
	}
	var list []SchedulePolicy
	_ = json.Unmarshal(data, &list)
	return list
}

func (s *ShareStore) SaveSchedule(sched SchedulePolicy) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	list := s.loadSchedulesLocked()
	found := false
	if sched.ID == "" {
		sched.ID = GenerateID("sch")
	}
	if sched.CreatedAt.IsZero() {
		sched.CreatedAt = time.Now()
	}
	for i := range list {
		if list[i].ID == sched.ID {
			list[i] = sched
			found = true
			break
		}
	}
	if !found {
		list = append(list, sched)
	}

	return s.saveSchedulesLocked(list)
}

func (s *ShareStore) DeleteSchedule(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	list := s.loadSchedulesLocked()
	var updated []SchedulePolicy
	for _, sc := range list {
		if sc.ID != id {
			updated = append(updated, sc)
		}
	}
	return s.saveSchedulesLocked(updated)
}

func (s *ShareStore) saveSchedulesLocked(list []SchedulePolicy) error {
	_ = os.MkdirAll(s.aimDir, 0o700)
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return merge.AtomicWrite(s.scheduleFile, data, 0o600)
}

// GetEffectiveGlobalMode returns the active global mode considering scheduled policies.
func (s *ShareStore) GetEffectiveGlobalMode() string {
	now := time.Now()
	// Check global schedules first
	schedules := s.GetSchedules()
	for _, sc := range schedules {
		if sc.Scope == "global" && sc.IsActive(now) {
			return sc.Mode
		}
	}
	return s.GetGlobalMode()
}

// GetEffectiveProfileMode returns whether a profile is shareable and if it is auto-approved.
func (s *ShareStore) GetEffectiveProfileMode(profileName string) (enabled bool, autoApprove bool) {
	now := time.Now()
	gMode := s.GetEffectiveGlobalMode()

	// Check if this specific profile has an active schedule
	schedules := s.GetSchedules()
	for _, sc := range schedules {
		if sc.Scope == profileName && sc.IsActive(now) {
			return true, sc.Mode == "auto"
		}
	}

	// If global mode is off and no active schedule overrides it:
	if gMode == "off" {
		return false, false
	}

	// Look up profile configuration in shared_profiles
	profiles := s.GetAllSharedProfiles()
	for _, p := range profiles {
		if p.Name == profileName {
			if !p.Enabled {
				return false, false
			}
			if gMode == "auto" {
				return true, true
			}
			return true, p.AutoApprove
		}
	}

	return false, false
}
