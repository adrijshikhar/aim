package share

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/merge"
	"github.com/aim-cli/aim/internal/profile"
)

func peerMatchesIdentifier(p PeerInfo, identifier string) bool {
	if identifier == "" {
		return false
	}
	if p.ID == identifier || p.VPNIP == identifier || strings.EqualFold(p.HostName, identifier) {
		return true
	}
	normID := strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(identifier), ".local"), ".")
	normHost := strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(p.HostName), ".local"), ".")
	return normID != "" && normHost != "" && normID == normHost
}

type LeaseMeta struct {
	LeaseID        string    `json:"lease_id"`
	SourcePeer     string    `json:"source_peer"`
	SourceProfile  string    `json:"source_profile"`
	Agent          string    `json:"agent"`
	Agents         []string  `json:"agents,omitempty"`
	GrantedAt      time.Time `json:"granted_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	Revoked        bool      `json:"revoked,omitempty"`
	Signature      string    `json:"signature,omitempty"`
	LenderNodeID   string    `json:"lender_node_id,omitempty"`
	LastVerifiedAt time.Time `json:"last_verified_at,omitempty"`
	BorrowerID     string    `json:"borrower_id,omitempty"`
	// Filtered marks a lease whose files were filtered on arrival. Older versions installed the lender's files whole.
	Filtered bool `json:"filtered,omitempty"`
}

type LeaseManager struct {
	profilesDir string
	aimDir      string
	store       *ShareStore
	NotifyFn    func(sourcePeer, leaseID string)
	notices     sync.WaitGroup
}

func NewLeaseManager(profilesDir string) *LeaseManager {
	return &LeaseManager{profilesDir: profilesDir}
}

func (m *LeaseManager) SetAimDir(dir string) {
	m.aimDir = dir
}

func (m *LeaseManager) SetStore(s *ShareStore) {
	m.store = s
}

func (m *LeaseManager) getAimDir() string {
	if m.aimDir != "" {
		return m.aimDir
	}
	parent := filepath.Dir(m.profilesDir)
	if _, err := os.Stat(filepath.Join(parent, "peers.json")); err == nil {
		return parent
	}
	return config.BaseDir()
}

// peerSource returns the saved peers.
func (m *LeaseManager) peerSource() PeerSource {
	if m.store != nil {
		return m.store
	}
	return PeersIn(m.getAimDir())
}

func readLeaseMeta(path string) *LeaseMeta {
	data, err := os.ReadFile(path) //nolint:gosec // G304: a lease file below the profiles directory
	if err != nil {
		return nil
	}
	var meta LeaseMeta
	if json.Unmarshal(data, &meta) != nil {
		return nil
	}
	return &meta
}

// verifyLender checks that the lease was signed with the key saved for its lender. The lender is found as the
// request found it: a renewal also goes by the ID in the previous lease, for a peer that is now known otherwise.
func (m *LeaseManager) verifyLender(sourcePeer, profileName, borrowerID string, resp *LeaseResponse, previous *LeaseMeta) error {
	names := []string{sourcePeer}
	if previous != nil {
		names = append(names, previous.LenderNodeID)
	}
	_, lender, err := knownPeer(m.peerSource(), names...)
	if err != nil {
		return fmt.Errorf("lease rejected: lender %q has no pinned public key in peers.json: %w", sourcePeer, err)
	}
	if lender.ID != "" && resp.LenderNodeID != "" && lender.ID != resp.LenderNodeID {
		return fmt.Errorf("security violation: lease response lender_node_id %q does not match pinned peer %q (%q)", resp.LenderNodeID, sourcePeer, lender.ID)
	}
	if resp.Signature == "" {
		return fmt.Errorf("lease rejected: lender %q provided no signature", sourcePeer)
	}
	lenderNodeID := cmp.Or(resp.LenderNodeID, sourcePeer)
	signed := func(lenderID, name string) bool {
		return VerifyLeaseSignature(lender.PublicKey, resp.LeaseID, lenderID, borrowerID, name, resp.Agent,
			resp.ExpiresAt.UTC().Format(time.RFC3339), resp.Signature)
	}
	if signed(lenderNodeID, profileName) || resp.ProfileName != "" && signed(lenderNodeID, resp.ProfileName) || signed(sourcePeer, profileName) {
		return nil
	}
	return fmt.Errorf("lease rejected: cryptographic verification failed against pinned public key for lender %q", sourcePeer)
}

func (m *LeaseManager) InstallLease(sourcePeer, profileName string, resp *LeaseResponse) (string, error) {
	// Format as host:<profile_name> (e.g., Adrijs-MacBook-Pro:work)
	cleanPeer := strings.TrimSuffix(strings.TrimSuffix(sourcePeer, ".local"), ".LOCAL")
	sanitizedPeer := strings.ReplaceAll(cleanPeer, ".", "-")
	sanitizedPeer = strings.ReplaceAll(sanitizedPeer, "/", "-")
	sanitizedPeer = strings.ReplaceAll(sanitizedPeer, "\\", "-")
	sanitizedProfile := strings.ReplaceAll(profileName, "/", "-")
	sanitizedProfile = strings.ReplaceAll(sanitizedProfile, "\\", "-")
	localProfileName := fmt.Sprintf("%s:%s", sanitizedPeer, sanitizedProfile)
	if sanitizedPeer == "" {
		localProfileName = sanitizedProfile
	}
	targetDir := filepath.Join(m.profilesDir, localProfileName)

	cleanTargetDir := filepath.Clean(targetDir)
	cleanProfilesRoot := filepath.Clean(m.profilesDir)
	if !strings.HasPrefix(cleanTargetDir, cleanProfilesRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid profile target path traversal: %s", localProfileName)
	}

	lockName := fmt.Sprintf(".lease-%s.lock", strings.ReplaceAll(localProfileName, ":", "-"))
	lockPath := filepath.Join(cleanProfilesRoot, lockName)
	lk, err := merge.LockExclusive(lockPath, 10*time.Second)
	if err != nil {
		return "", fmt.Errorf("failed to acquire lease lock for %s: %w", localProfileName, err)
	}
	defer func() {
		_ = lk.Unlock()
	}()

	// Protect existing permanent user profiles from being overwritten or deleted as leases
	if info, err := os.Stat(cleanTargetDir); err == nil && info.IsDir() {
		leaseFile := filepath.Join(cleanTargetDir, ".aim-lease.json")
		if _, err := os.Stat(leaseFile); errors.Is(err, os.ErrNotExist) {
			entries, readErr := os.ReadDir(cleanTargetDir)
			if readErr != nil {
				return "", fmt.Errorf("failed to inspect existing profile directory %q: %w", localProfileName, readErr)
			}
			if len(entries) > 0 {
				return "", fmt.Errorf("target profile %q already exists and is not a leased profile", localProfileName)
			}
		}
	}

	if err := validateLeaseAgents(resp); err != nil {
		return "", fmt.Errorf("lease rejected: lender %q sent %w", sourcePeer, err)
	}

	type stagedFile struct {
		relPath string
		content []byte
	}
	var staged []stagedFile
	kept := make(map[string]string)

	// Validate and filter all payload files before modifying disk or creating directories. The lender filters
	// too, but it is not trusted to: a planted config could make the borrower's agent run a command.
	if resp.Payload != nil && resp.Payload.Files != nil {
		for relPath, b64 := range resp.Payload.Files {
			cleanRel := filepath.Clean(relPath)
			if filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, "..") {
				return "", fmt.Errorf("illegal relative path in payload: %s", relPath)
			}
			slashRel := filepath.ToSlash(cleanRel)
			if _, known := payloadRules[slashRel]; !known {
				return "", fmt.Errorf("disallowed credential path in payload: %s", relPath)
			}

			fullPath := filepath.Join(cleanTargetDir, cleanRel)
			if !strings.HasPrefix(filepath.Clean(fullPath), cleanTargetDir+string(filepath.Separator)) {
				return "", fmt.Errorf("path traversal in credential path: %s", relPath)
			}

			decoded, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return "", fmt.Errorf("invalid base64 encoding in file %s: %w", relPath, err)
			}
			content, err := sanitizePayloadFile(slashRel, decoded)
			if err != nil {
				return "", fmt.Errorf("lease rejected: lender %q sent an unusable file: %w", sourcePeer, err)
			}
			if len(content) == 0 {
				continue
			}
			staged = append(staged, stagedFile{relPath: slashRel, content: content})
			kept[slashRel] = b64
		}
	}

	existingLease := filepath.Join(cleanTargetDir, ".aim-lease.json")
	previous := readLeaseMeta(existingLease)
	lenderNodeID := cmp.Or(resp.LenderNodeID, sourcePeer)
	borrowerID := resp.BorrowerID
	if borrowerID == "" {
		borrowerID, _ = os.Hostname()
	}
	if err := m.verifyLender(sourcePeer, profileName, borrowerID, resp, previous); err != nil {
		return "", err
	}
	if len(DetectAgentsInFiles(kept)) == 0 {
		return "", fmt.Errorf("lease rejected: lender %q sent no login that an agent could use", sourcePeer)
	}

	meta := LeaseMeta{
		LeaseID:        resp.LeaseID,
		SourcePeer:     sourcePeer,
		SourceProfile:  profileName,
		Agent:          resp.Agent,
		Agents:         leasedAgents(resp, kept),
		GrantedAt:      time.Now(),
		ExpiresAt:      resp.ExpiresAt,
		Signature:      resp.Signature,
		LenderNodeID:   lenderNodeID,
		LastVerifiedAt: time.Now(),
		BorrowerID:     borrowerID,
		Filtered:       true,
	}
	metaData, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to encode lease metadata: %w", err)
	}

	// Check if this is a renewal of an existing lease
	if _, err := os.Stat(existingLease); err == nil {
		// What an older version installed can hold the lender's commands and secrets, such as MCP servers in
		// config.toml, which an agent would go on using. What this renewal does not replace goes.
		if previous == nil || !previous.Filtered {
			old := slices.DeleteFunc(slices.Sorted(maps.Keys(payloadRules)), func(rel string) bool {
				_, replaced := kept[rel]
				return replaced
			})
			if err := scrubFiles(cleanTargetDir, old); err != nil {
				return "", fmt.Errorf("failed to clear the files of the earlier lease: %w", err)
			}
		}

		// Renewal: update credential files in-place and refresh lease metadata,
		// preserving the borrower's local conversation history, databases, and custom settings.
		type fileBackup struct {
			path    string
			bakPath string
			existed bool
		}
		type stagedItem struct {
			destPath string
			tmpPath  string
		}

		var backups []fileBackup
		var stagedItems []stagedItem
		var createdPaths []string

		trackTemp := func(p string) {
			createdPaths = append(createdPaths, p)
		}

		cleanTemps := func() {
			for _, p := range createdPaths {
				_ = os.Remove(p)
			}
		}

		nowNano := time.Now().UnixNano()
		pid := os.Getpid()

		// 1a. Stage credential files and create backups of existing files
		for _, f := range staged {
			destPath := filepath.Join(cleanTargetDir, filepath.FromSlash(f.relPath))
			if err := os.MkdirAll(filepath.Dir(destPath), 0700); err != nil {
				cleanTemps()
				return "", fmt.Errorf("failed to create dir for %s: %w", destPath, err)
			}

			if _, err := os.Stat(destPath); err == nil {
				oldData, err := os.ReadFile(destPath)
				if err != nil {
					cleanTemps()
					return "", fmt.Errorf("failed to read existing file for backup %s: %w", destPath, err)
				}
				bakPath := fmt.Sprintf("%s.bak.%d.%d", destPath, pid, nowNano)
				trackTemp(bakPath)
				if err := os.WriteFile(bakPath, oldData, 0600); err != nil {
					cleanTemps()
					return "", fmt.Errorf("failed to backup existing file %s: %w", destPath, err)
				}
				backups = append(backups, fileBackup{path: destPath, bakPath: bakPath, existed: true})
			} else {
				backups = append(backups, fileBackup{path: destPath, existed: false})
			}

			tmpFile := fmt.Sprintf("%s.tmp.%d.%d", destPath, pid, nowNano)
			trackTemp(tmpFile)
			if err := os.WriteFile(tmpFile, f.content, 0600); err != nil {
				cleanTemps()
				return "", fmt.Errorf("failed to stage write %s: %w", destPath, err)
			}
			stagedItems = append(stagedItems, stagedItem{destPath: destPath, tmpPath: tmpFile})
		}

		// 1b. Stage lease metadata and create backup of existing metadata
		oldMeta, err := os.ReadFile(existingLease)
		if err != nil {
			cleanTemps()
			return "", fmt.Errorf("failed to read existing lease metadata for backup: %w", err)
		}
		bakMeta := fmt.Sprintf("%s.bak.%d.%d", existingLease, pid, nowNano)
		trackTemp(bakMeta)
		if err := os.WriteFile(bakMeta, oldMeta, 0600); err != nil {
			cleanTemps()
			return "", fmt.Errorf("failed to backup existing lease metadata: %w", err)
		}
		backups = append(backups, fileBackup{path: existingLease, bakPath: bakMeta, existed: true})

		tmpMeta := fmt.Sprintf("%s.tmp.%d.%d", existingLease, pid, nowNano)
		trackTemp(tmpMeta)
		if err := os.WriteFile(tmpMeta, metaData, 0600); err != nil {
			cleanTemps()
			return "", fmt.Errorf("failed to stage write lease metadata: %w", err)
		}
		stagedItems = append(stagedItems, stagedItem{destPath: existingLease, tmpPath: tmpMeta})

		// Stage 2: Atomic commit of all staged items.
		// If any rename fails, rollback restores every file from its backup.
		rollback := func() {
			for _, item := range stagedItems {
				_ = os.Remove(item.tmpPath)
			}
			for _, b := range backups {
				if b.existed {
					_ = os.Rename(b.bakPath, b.path)
				} else {
					_ = os.Remove(b.path)
				}
			}
		}

		for _, item := range stagedItems {
			if err := os.Rename(item.tmpPath, item.destPath); err != nil {
				rollback()
				return "", fmt.Errorf("failed to commit renewal file %s: %w", item.destPath, err)
			}
		}

		// Success! Clean up backup files
		for _, b := range backups {
			if b.existed {
				_ = os.Remove(b.bakPath)
			}
		}
	} else {
		// First install: write into a clean staging directory first so failed/interrupted installs leave no partial directory behind
		stagingDir := fmt.Sprintf("%s.tmp.%d.%d", cleanTargetDir, os.Getpid(), time.Now().UnixNano())
		if err := os.MkdirAll(stagingDir, 0700); err != nil {
			return "", fmt.Errorf("failed to create staging dir: %w", err)
		}
		success := false
		defer func() {
			if !success {
				_ = os.RemoveAll(stagingDir)
			}
		}()

		// Write credential files into staging directory
		for _, f := range staged {
			destPath := filepath.Join(stagingDir, filepath.FromSlash(f.relPath))
			if err := os.MkdirAll(filepath.Dir(destPath), 0700); err != nil {
				return "", fmt.Errorf("failed to create dir for %s: %w", destPath, err)
			}
			if err := os.WriteFile(destPath, f.content, 0600); err != nil {
				return "", fmt.Errorf("failed to write %s: %w", destPath, err)
			}
		}

		// Write metadata into staging directory
		if err := os.WriteFile(filepath.Join(stagingDir, ".aim-lease.json"), metaData, 0600); err != nil {
			return "", fmt.Errorf("failed to write lease metadata: %w", err)
		}

		// Atomically replace target directory
		if _, err := os.Stat(cleanTargetDir); err == nil {
			_ = os.RemoveAll(cleanTargetDir)
		}
		if err := os.Rename(stagingDir, cleanTargetDir); err != nil {
			return "", fmt.Errorf("failed to publish lease: %w", err)
		}
		success = true
	}

	return localProfileName, nil
}

func (m *LeaseManager) HasLease(localProfileName string) bool {
	metaFile := filepath.Join(m.profilesDir, localProfileName, ".aim-lease.json")
	_, err := os.Stat(metaFile)
	return err == nil
}

func (m *LeaseManager) IsLeaseExpired(localProfileName string) bool {
	metaFile := filepath.Join(m.profilesDir, localProfileName, ".aim-lease.json")
	data, err := os.ReadFile(metaFile)
	if err != nil {
		return false
	}
	var meta LeaseMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return false
	}
	return meta.Revoked || time.Now().After(meta.ExpiresAt)
}

// RevokeLease marks a local profile as revoked and immediately scrubs all credentials from disk.
func (m *LeaseManager) RevokeLease(localProfileName string) error {
	return m.updateLeaseStatus(localProfileName, "", false)
}

// RecordLeaseHeartbeat applies the lender's response only to the lease that was checked.
func (m *LeaseManager) RecordLeaseHeartbeat(localProfileName, leaseID string, active bool) error {
	if leaseID == "" {
		return fmt.Errorf("empty lease_id")
	}
	return m.updateLeaseStatus(localProfileName, leaseID, active)
}

func (m *LeaseManager) updateLeaseStatus(localProfileName, leaseID string, active bool) error {
	if localProfileName == "" || localProfileName == "." || localProfileName == ".." ||
		strings.Contains(localProfileName, "/") || strings.Contains(localProfileName, "\\") {
		return fmt.Errorf("invalid profile name: %q", localProfileName)
	}
	cleanProfilesRoot := filepath.Clean(m.profilesDir)
	targetDir := filepath.Join(cleanProfilesRoot, localProfileName)
	cleanTargetDir := filepath.Clean(targetDir)
	if !strings.HasPrefix(cleanTargetDir, cleanProfilesRoot+string(filepath.Separator)) {
		return fmt.Errorf("profile path escapes profiles root: %q", localProfileName)
	}

	lockName := fmt.Sprintf(".lease-%s.lock", strings.ReplaceAll(localProfileName, ":", "-"))
	lockPath := filepath.Join(cleanProfilesRoot, lockName)
	lk, err := merge.LockExclusive(lockPath, 10*time.Second)
	if err != nil {
		return fmt.Errorf("failed to acquire lease lock for %s: %w", localProfileName, err)
	}
	defer func() {
		_ = lk.Unlock()
	}()

	metaFile := filepath.Join(cleanTargetDir, ".aim-lease.json")
	data, err := os.ReadFile(metaFile)
	if err != nil {
		return err
	}
	var meta LeaseMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return err
	}
	if leaseID != "" && meta.LeaseID != leaseID {
		return nil
	}
	if active {
		if meta.Revoked {
			return nil
		}
		meta.LastVerifiedAt = time.Now()
	} else {
		meta.Revoked = true
	}
	updated, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	writeErr := merge.AtomicWrite(metaFile, updated, 0o600)
	var errs []error
	if writeErr != nil {
		errs = append(errs, writeErr)
	}
	if !active {
		if err := m.ScrubCredentials(cleanTargetDir); err != nil {
			errs = append(errs, fmt.Errorf("scrub credentials: %w", err))
		}
		seenAgents := make(map[string]bool)
		purgeOnce := func(ag string) {
			if ag == "" || seenAgents[ag] {
				return
			}
			seenAgents[ag] = true
			if err := profile.PurgeProfileKeychain(ag, cleanTargetDir); err != nil {
				errs = append(errs, fmt.Errorf("purge keychain for %s: %w", ag, err))
			}
		}
		purgeOnce(meta.Agent)
		for _, ag := range meta.Agents {
			purgeOnce(ag)
		}
	}
	return errors.Join(errs...)
}

// GetLeaseMeta retrieves the lease metadata for a leased profile if it exists.
func (m *LeaseManager) GetLeaseMeta(localProfileName string) (*LeaseMeta, error) {
	metaFile := filepath.Join(m.profilesDir, localProfileName, ".aim-lease.json")
	data, err := os.ReadFile(metaFile)
	if err != nil {
		return nil, err
	}
	var meta LeaseMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func (m *LeaseManager) RevokeLeaseByID(leaseID string) (string, error) {
	if leaseID == "" {
		return "", fmt.Errorf("empty lease_id")
	}
	entries, err := os.ReadDir(m.profilesDir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		targetDir := filepath.Join(m.profilesDir, e.Name())
		metaFile := filepath.Join(targetDir, ".aim-lease.json")
		data, err := os.ReadFile(metaFile)
		if err != nil {
			continue
		}
		var meta LeaseMeta
		if err := json.Unmarshal(data, &meta); err != nil {
			continue
		}
		if meta.LeaseID == leaseID {
			if err := m.RevokeLease(e.Name()); err != nil {
				return "", err
			}
			return e.Name(), nil
		}
	}
	return "", fmt.Errorf("lease %s not found locally", leaseID)
}

func (m *LeaseManager) ReleaseLease(localProfileName string) error {
	return m.releaseLeaseInternal(localProfileName, false)
}

func (m *LeaseManager) releaseLeaseInternal(localProfileName string, onlyIfExpired bool) error {
	if localProfileName == "" || localProfileName == "." || localProfileName == ".." ||
		strings.Contains(localProfileName, "/") || strings.Contains(localProfileName, "\\") {
		return fmt.Errorf("invalid profile name: %q", localProfileName)
	}

	targetDir := filepath.Join(m.profilesDir, localProfileName)
	cleanTarget := filepath.Clean(targetDir)
	cleanProfilesRoot := filepath.Clean(m.profilesDir)
	if !strings.HasPrefix(cleanTarget, cleanProfilesRoot+string(filepath.Separator)) {
		return fmt.Errorf("profile path escapes profiles root: %q", localProfileName)
	}

	lockName := fmt.Sprintf(".lease-%s.lock", strings.ReplaceAll(localProfileName, ":", "-"))
	lockPath := filepath.Join(cleanProfilesRoot, lockName)
	lk, err := merge.LockExclusive(lockPath, 10*time.Second)
	if err != nil {
		return fmt.Errorf("failed to acquire lease lock for %s: %w", localProfileName, err)
	}
	defer func() {
		_ = lk.Unlock()
	}()

	// Strictly require .aim-lease.json so permanent non-leased profiles cannot be removed
	leaseFile := filepath.Join(cleanTarget, ".aim-lease.json")
	if _, err := os.Stat(leaseFile); os.IsNotExist(err) {
		return fmt.Errorf("profile %q is not an ephemeral leased profile (missing .aim-lease.json)", localProfileName)
	}

	var meta LeaseMeta
	if data, err := os.ReadFile(leaseFile); err == nil {
		_ = json.Unmarshal(data, &meta)
	}

	if onlyIfExpired {
		if !meta.Revoked && !time.Now().After(meta.ExpiresAt) {
			return fmt.Errorf("lease %q is not expired", localProfileName)
		}
	}

	err = os.RemoveAll(cleanTarget)
	if err == nil {
		if cfg, cfgErr := config.LoadConfig(); cfgErr == nil && cfg != nil && cfg.Profiles != nil {
			if _, exists := cfg.Profiles[localProfileName]; exists {
				delete(cfg.Profiles, localProfileName)
				_ = config.SaveConfig(cfg)
			}
		}
		if meta.LeaseID != "" && meta.SourcePeer != "" {
			m.notifyLender(meta)
		}
	}
	return err
}

// notifyLender tells the lender in the background that a lease was given back; see WaitForNotices.
func (m *LeaseManager) notifyLender(meta LeaseMeta) {
	if m.NotifyFn != nil {
		m.NotifyFn(meta.SourcePeer, meta.LeaseID)
		return
	}
	peers := m.peerSource()
	m.notices.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		lender, _ := meta.Lender(peers)
		client := NewClient(4319, peers)
		_, _, err := AskPeer(ctx, peers, lender, 1500*time.Millisecond, func(ctx context.Context, address string) (struct{}, error) {
			return struct{}{}, client.ReleaseLease(ctx, address, meta.LeaseID)
		})
		if err != nil {
			logger.Debug("[share] lender %q was not told that lease %s was released: %v", lender, meta.LeaseID, err)
		}
	})
}

// WaitForNotices returns once the lenders of released leases were told or could not be reached. A command that
// releases a lease calls it, because its notices end with the process.
func (m *LeaseManager) WaitForNotices() { m.notices.Wait() }

func (m *LeaseManager) CleanExpiredLeases() (int, error) {
	entries, err := os.ReadDir(m.profilesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	cleaned := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if m.IsLeaseExpired(e.Name()) {
			if err := m.releaseLeaseInternal(e.Name(), true); err == nil {
				cleaned++
			}
		}
	}
	return cleaned, nil
}
