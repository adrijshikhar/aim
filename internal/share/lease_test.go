package share

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	testLenderPub  ed25519.PublicKey
	testLenderPriv ed25519.PrivateKey
)

func signTestResp(resp *LeaseResponse, peer string) *LeaseResponse {
	if resp != nil && len(testLenderPriv) > 0 {
		lenderID := resp.LenderNodeID
		if lenderID == "" {
			lenderID = peer
		}
		borrowerID := resp.BorrowerID
		if borrowerID == "" {
			borrowerID, _ = os.Hostname()
		}
		if borrowerID == "" {
			borrowerID = "borrower"
		}
		expStr := resp.ExpiresAt.UTC().Format(time.RFC3339)
		resp.Signature = SignLease(testLenderPriv, resp.LeaseID, lenderID, borrowerID, resp.ProfileName, resp.Agent, expStr)
	}
	return resp
}

func installTestLease(mgr *LeaseManager, sourcePeer, profileName string, resp *LeaseResponse) (string, error) {
	if resp != nil && resp.Signature == "" {
		signTestResp(resp, sourcePeer)
	}
	return mgr.InstallLease(sourcePeer, profileName, resp)
}

func setupTestLeaseManager(t *testing.T) (*LeaseManager, string) {
	t.Helper()
	tempHome := t.TempDir()
	t.Setenv("AIM_HOME", tempHome)
	t.Setenv("AIM_MOCK_KEYCHAIN", "1")
	profilesDir := filepath.Join(tempHome, "profiles")
	if err := os.MkdirAll(profilesDir, 0700); err != nil {
		t.Fatalf("failed to create temp profiles dir: %v", err)
	}
	mgr := NewLeaseManager(profilesDir)
	mgr.NotifyFn = func(_, _ string) {} // stub network notifications in tests

	if len(testLenderPub) == 0 {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err == nil {
			testLenderPub = pub
			testLenderPriv = priv
		}
	}
	store := NewStore(tempHome)
	for _, p := range []string{"alice", "attacker", "peer1", "peer2", "lender1"} {
		_ = store.SavePeer(PeerInfo{ID: p, HostName: p, PublicKey: testLenderPub})
	}
	_ = store.Close()

	return mgr, profilesDir
}

func TestLeaseManagerInstallAndExpiry(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)

	resp := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_test",
		ProfileName: "work",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(1 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(`{"claudeAiOauth":{"accessToken":"valid"}}`)),
			},
		},
	}

	localName, err := installTestLease(mgr, "alice", "work", resp)
	if err != nil {
		t.Fatalf("failed to install lease: %v", err)
	}
	if localName != "alice:work" {
		t.Errorf("expected alice:work, got %s", localName)
	}

	credsFile := filepath.Join(profilesDir, localName, ".claude", ".credentials.json")
	data, err := os.ReadFile(credsFile)
	if err != nil || string(data) != `{"claudeAiOauth":{"accessToken":"valid"}}` {
		t.Errorf("credential file not written properly: %v", err)
	}

	if mgr.IsLeaseExpired(localName) {
		t.Errorf("expected lease not expired")
	}

	err = mgr.ReleaseLease(localName)
	if err != nil {
		t.Fatalf("failed to release: %v", err)
	}
	if _, err := os.Stat(filepath.Join(profilesDir, localName)); !os.IsNotExist(err) {
		t.Errorf("expected directory deleted after release")
	}
}

func TestLeaseManagerPathTraversalRejection(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)

	// Attempt path traversal using ../../evil.txt
	resp := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_evil",
		ProfileName: "work",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(1 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				"../../evil.txt": base64.StdEncoding.EncodeToString([]byte("pwned")),
			},
		},
	}

	_, err := installTestLease(mgr, "attacker", "work", resp)
	if err == nil {
		t.Fatalf("expected InstallLease to reject path traversal, but succeeded")
	}
	if mgr.HasLease("attacker:work") {
		t.Fatalf("expected .aim-lease.json NOT to exist after rejected install")
	}

	// Attempt unauthorized file write (e.g. .ssh/id_rsa)
	resp2 := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_ssh",
		ProfileName: "work",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(1 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				".ssh/authorized_keys": base64.StdEncoding.EncodeToString([]byte("pwned")),
			},
		},
	}

	_, err = installTestLease(mgr, "attacker", "work", resp2)
	if err == nil {
		t.Fatalf("expected InstallLease to reject non-credential file .ssh/authorized_keys, but succeeded")
	}
	if mgr.HasLease("attacker:work") {
		t.Fatalf("expected .aim-lease.json NOT to exist after rejected unauthorized file write")
	}

	// Verify that a failed install does not leave a directory blocking subsequent valid retries
	respValidRetry := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_valid_retry",
		ProfileName: "work",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(1 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(`{"claudeAiOauth":{"accessToken":"valid"}}`)),
			},
		},
	}
	localName, err := installTestLease(mgr, "attacker", "work", respValidRetry)
	if err != nil {
		t.Fatalf("expected subsequent valid install to succeed after failed attempts, but got: %v", err)
	}
	if !mgr.HasLease(localName) {
		t.Fatalf("expected lease to be active for %s after retry", localName)
	}
	_ = mgr.ReleaseLease(localName)

	// Attempt sibling file injection (e.g. .claude_backdoor.sh)
	resp3 := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_sibling",
		ProfileName: "work",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(1 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				".claude_backdoor.sh": base64.StdEncoding.EncodeToString([]byte("#!/bin/sh")),
			},
		},
	}
	_, err = installTestLease(mgr, "attacker", "work", resp3)
	if err == nil {
		t.Fatalf("expected InstallLease to reject sibling file injection .claude_backdoor.sh")
	}

	// Attempt overwriting a permanent profile that has no .aim-lease.json
	permDir := filepath.Join(profilesDir, "permanent_user")
	_ = os.MkdirAll(permDir, 0700)
	_ = os.WriteFile(filepath.Join(permDir, "user_data.txt"), []byte("vital data"), 0600)

	respPerm := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_perm",
		ProfileName: "permanent_user",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(1 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte("{}")),
			},
		},
	}
	_, err = installTestLease(mgr, "", "permanent_user", respPerm)
	if err == nil || !strings.Contains(err.Error(), "is not a leased p") {
		t.Fatalf("expected InstallLease to reject overwriting permanent user profile, got: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(permDir, "user_data.txt")); err != nil || string(data) != "vital data" {
		t.Errorf("the permanent profile now holds %q, %v", data, err)
	}
}

func TestLeaseManagerReleaseSafety(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)

	// Permanent profile (no .aim-lease.json)
	permDir := filepath.Join(profilesDir, "work")
	_ = os.MkdirAll(permDir, 0700)
	_ = os.WriteFile(filepath.Join(permDir, "config.json"), []byte("{}"), 0600)

	// ReleaseLease MUST fail on permanent profile
	err := mgr.ReleaseLease("work")
	if err == nil {
		t.Fatalf("expected ReleaseLease on permanent profile without .aim-lease.json to fail, but succeeded")
	}
	// Verify permanent profile was NOT deleted
	if _, err := os.Stat(filepath.Join(permDir, "config.json")); err != nil {
		t.Errorf("permanent profile file was deleted! %v", err)
	}

	// ReleaseLease on path traversal names
	if err := mgr.ReleaseLease("../profiles"); err == nil {
		t.Fatalf("expected ReleaseLease with traversal to fail")
	}
	if err := mgr.ReleaseLease("."); err == nil {
		t.Fatalf("expected ReleaseLease with . to fail")
	}
}

func TestLeaseManagerCleanExpired(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)

	// Leased profile 1: expired
	expiredResp := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_exp",
		ProfileName: "old",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(-10 * time.Minute), // expired
		Payload:     &SharePayload{Files: encodeFiles(map[string]string{".claude/.credentials.json": claudeSignIn})},
	}
	p1, err := installTestLease(mgr, "peer1", "old", expiredResp)
	if err != nil {
		t.Fatalf("failed to install expired lease: %v", err)
	}

	// Leased profile 2: active
	activeResp := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_act",
		ProfileName: "current",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(2 * time.Hour), // active
		Payload:     &SharePayload{Files: encodeFiles(map[string]string{".claude/.credentials.json": claudeSignIn})},
	}
	p2, err := installTestLease(mgr, "peer2", "current", activeResp)
	if err != nil {
		t.Fatalf("failed to install active lease: %v", err)
	}

	cleaned, err := mgr.CleanExpiredLeases()
	if err != nil {
		t.Fatalf("CleanExpiredLeases failed: %v", err)
	}
	if cleaned != 1 {
		t.Errorf("expected 1 cleaned lease, got %d", cleaned)
	}

	// p1 should be deleted, p2 should still exist
	if _, err := os.Stat(filepath.Join(profilesDir, p1)); !os.IsNotExist(err) {
		t.Errorf("expected expired profile %s to be deleted", p1)
	}
	if _, err := os.Stat(filepath.Join(profilesDir, p2)); err != nil {
		t.Errorf("expected active profile %s to still exist: %v", p2, err)
	}
}

func TestLeaseManagerRenewalPreservesHistory(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)

	resp1 := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_initial",
		ProfileName: "work",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(1 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(`{"claudeAiOauth":{"accessToken":"initial"}}`)),
			},
		},
	}
	pName, err := installTestLease(mgr, "peer1", "work", resp1)
	if err != nil {
		t.Fatalf("initial InstallLease failed: %v", err)
	}

	// Simulate borrower running sessions and generating local conversation transcripts
	profilePath := filepath.Join(profilesDir, pName)
	convoDir := filepath.Join(profilePath, ".claude", "conversations")
	_ = os.MkdirAll(convoDir, 0700)
	convoFile := filepath.Join(convoDir, "chat_123.json")
	_ = os.WriteFile(convoFile, []byte(`{"conversation_id":"123","messages":["hello"]}`), 0600)

	// Renew the lease with new token and updated expiry
	resp2 := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_renewed",
		ProfileName: "work",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(4 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(`{"claudeAiOauth":{"accessToken":"renewed"}}`)),
			},
		},
	}
	pName2, err := installTestLease(mgr, "peer1", "work", resp2)
	if err != nil {
		t.Fatalf("renewal InstallLease failed: %v", err)
	}
	if pName2 != pName {
		t.Fatalf("expected profile name %s, got %s", pName, pName2)
	}

	// Verify conversation transcript was preserved across renewal
	convoData, err := os.ReadFile(convoFile)
	if err != nil {
		t.Fatalf("expected conversation file %s to be preserved after renewal, but got error: %v", convoFile, err)
	}
	if !strings.Contains(string(convoData), "conversation_id") || !strings.Contains(string(convoData), "hello") {
		t.Fatalf("conversation data corrupted after renewal: %s", string(convoData))
	}

	// Verify token was updated
	authData, _ := os.ReadFile(filepath.Join(profilePath, ".claude", ".credentials.json"))
	if !strings.Contains(string(authData), "renewed") {
		t.Fatalf("expected updated token in auth.json, got: %s", string(authData))
	}
}

func TestLeaseManagerRenewalAtomicRollbackOnFailure(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)

	initialExpiry := time.Now().Add(1 * time.Hour).Truncate(time.Second)
	resp1 := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_initial",
		ProfileName: "work",
		Agent:       "claude",
		ExpiresAt:   initialExpiry,
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(`{"claudeAiOauth":{"accessToken":"initial_safe"}}`)),
			},
		},
	}
	pName, err := installTestLease(mgr, "peer1", "work", resp1)
	if err != nil {
		t.Fatalf("initial InstallLease failed: %v", err)
	}

	profilePath := filepath.Join(profilesDir, pName)

	// Create an unwriteable directory to force failure when staging the second file
	codexDir := filepath.Join(profilePath, ".codex")
	if err := os.MkdirAll(codexDir, 0500); err != nil {
		t.Fatalf("failed to create codex dir: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(codexDir, 0700)
	})

	// Renewal payload contains two files: the first would succeed, but the second will fail in .codex
	resp2 := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_failed_renewal",
		ProfileName: "work",
		Agent:       "all",
		ExpiresAt:   time.Now().Add(10 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(`{"claudeAiOauth":{"accessToken":"uncommitted_change"}}`)),
				".codex/auth.json":          base64.StdEncoding.EncodeToString([]byte(`{"tokens":{"access_token":"should_fail"}}`)),
			},
		},
	}

	_, err = installTestLease(mgr, "peer1", "work", resp2)
	if err == nil {
		t.Fatalf("expected InstallLease to fail on unwritable dir, but it succeeded")
	}

	// Verify original .claude/.credentials.json remains completely intact with original credentials
	authData, err := os.ReadFile(filepath.Join(profilePath, ".claude", ".credentials.json"))
	if err != nil {
		t.Fatalf("failed to read .credentials.json: %v", err)
	}
	if !strings.Contains(string(authData), "initial_safe") {
		t.Fatalf("expected .credentials.json to retain initial credentials, got: %s", string(authData))
	}
	if strings.Contains(string(authData), "uncommitted_change") {
		t.Fatalf(".credentials.json contains uncommitted renewal change after failure")
	}

	// Verify .aim-lease.json was NOT updated to the new expiry or ID
	metaData, err := os.ReadFile(filepath.Join(profilePath, ".aim-lease.json"))
	if err != nil {
		t.Fatalf("failed to read lease metadata: %v", err)
	}
	var meta LeaseMeta
	if err := json.Unmarshal(metaData, &meta); err != nil {
		t.Fatalf("failed to unmarshal metadata: %v", err)
	}
	if meta.LeaseID != "ls_initial" {
		t.Fatalf("expected lease ID ls_initial, got %s", meta.LeaseID)
	}

	// Verify no temporary or backup files remain on disk after failed renewal
	_ = filepath.Walk(profilePath, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if strings.Contains(info.Name(), ".tmp.") || strings.Contains(info.Name(), ".bak.") {
				t.Errorf("temporary/backup file was left behind after failed renewal: %s", path)
			}
		}
		return nil
	})
}

func TestLeaseManagerConcurrentRenewals(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)

	resp1 := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_initial",
		ProfileName: "work",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(1 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(`{"claudeAiOauth":{"accessToken":"initial"}}`)),
			},
		},
	}
	pName, err := installTestLease(mgr, "peer1", "work", resp1)
	if err != nil {
		t.Fatalf("initial InstallLease failed: %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			r := &LeaseResponse{
				Status:      "approved",
				LeaseID:     fmt.Sprintf("ls_renew_%d", workerID),
				ProfileName: "work",
				Agent:       "claude",
				ExpiresAt:   time.Now().Add(time.Duration(workerID+1) * time.Hour),
				Payload: &SharePayload{
					Files: map[string]string{
						".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"token_%d"}}`, workerID))),
					},
				},
			}
			_, err := installTestLease(mgr, "peer1", "work", r)
			if err != nil {
				errCh <- err
			}
		}(i)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent renewal failed: %v", err)
	}

	// Verify lease metadata and profile are intact and readable
	metaData, err := os.ReadFile(filepath.Join(profilesDir, pName, ".aim-lease.json"))
	if err != nil {
		t.Fatalf("failed to read metadata after concurrent renewals: %v", err)
	}
	var meta LeaseMeta
	if err := json.Unmarshal(metaData, &meta); err != nil {
		t.Fatalf("metadata corrupted after concurrent renewals: %v", err)
	}
	if !strings.HasPrefix(meta.LeaseID, "ls_renew_") {
		t.Fatalf("unexpected lease ID after renewals: %s", meta.LeaseID)
	}
}

func TestLeaseManagerScrubCredentials(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)

	targetDir := filepath.Join(profilesDir, "test-scrub")
	_ = os.MkdirAll(filepath.Join(targetDir, ".claude"), 0700)
	_ = os.MkdirAll(filepath.Join(targetDir, ".codex"), 0700)
	_ = os.MkdirAll(filepath.Join(targetDir, ".gemini", "antigravity-cli"), 0700)

	claudeCreds := filepath.Join(targetDir, ".claude", ".credentials.json")
	codexCreds := filepath.Join(targetDir, ".codex", "auth.json")
	agyCreds := filepath.Join(targetDir, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	userFile := filepath.Join(targetDir, "user_notes.txt")

	_ = os.WriteFile(claudeCreds, []byte("super-secret-claude-token"), 0600)
	_ = os.WriteFile(codexCreds, []byte("super-secret-codex-token"), 0600)
	_ = os.WriteFile(agyCreds, []byte("super-secret-agy-token"), 0600)
	_ = os.WriteFile(userFile, []byte("keep-my-notes"), 0600)

	if err := mgr.ScrubCredentials(targetDir); err != nil {
		t.Fatalf("ScrubCredentials failed: %v", err)
	}

	if _, err := os.Stat(claudeCreds); !os.IsNotExist(err) {
		t.Errorf("expected claude credentials to be scrubbed and removed")
	}
	if _, err := os.Stat(codexCreds); !os.IsNotExist(err) {
		t.Errorf("expected codex credentials to be scrubbed and removed")
	}
	if _, err := os.Stat(agyCreds); !os.IsNotExist(err) {
		t.Errorf("expected agy credentials to be scrubbed and removed")
	}
	// User files must NOT be deleted
	if data, err := os.ReadFile(userFile); err != nil || string(data) != "keep-my-notes" {
		t.Errorf("user notes were affected by ScrubCredentials: %v", err)
	}
}

func TestLeaseManagerRevokeLeaseAndScrub(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)

	resp := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_revoke_test",
		ProfileName: "work",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(2 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(`{"claudeAiOauth":{"accessToken":"secret"}}`)),
			},
		},
	}

	localName, err := installTestLease(mgr, "peer1", "work", resp)
	if err != nil {
		t.Fatalf("InstallLease failed: %v", err)
	}

	credsPath := filepath.Join(profilesDir, localName, ".claude", ".credentials.json")
	if _, err := os.Stat(credsPath); err != nil {
		t.Fatalf("credentials not installed: %v", err)
	}

	// Revoke lease
	if err := mgr.RevokeLease(localName); err != nil {
		t.Fatalf("RevokeLease failed: %v", err)
	}

	// Check credentials are scrubbed
	if _, err := os.Stat(credsPath); !os.IsNotExist(err) {
		t.Errorf("expected credentials to be scrubbed on RevokeLease")
	}

	// Check metadata marked revoked
	meta, err := mgr.GetLeaseMeta(localName)
	if err != nil {
		t.Fatalf("GetLeaseMeta failed: %v", err)
	}
	if !meta.Revoked {
		t.Errorf("expected meta.Revoked to be true")
	}
	if !mgr.IsLeaseExpired(localName) {
		t.Errorf("expected IsLeaseExpired to be true for revoked lease")
	}
}

func TestLeaseManager_SignatureRecordingAndPinnedVerification(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("AIM_HOME", tempHome)
	profilesDir := filepath.Join(tempHome, "profiles")
	_ = os.MkdirAll(profilesDir, 0700)

	mgr := NewLeaseManager(profilesDir)
	mgr.SetAimDir(tempHome)
	mgr.NotifyFn = func(_, _ string) {}

	store := NewStore(tempHome)
	mgr.SetStore(store)

	pub, priv, err := EnsureNodeKeypair(tempHome)
	if err != nil {
		t.Fatalf("failed to generate keypair: %v", err)
	}

	borrowerID, _ := os.Hostname()
	if borrowerID == "" {
		borrowerID = "borrower-node"
	}
	expiresAt := time.Now().Add(2 * time.Hour)
	expStr := expiresAt.UTC().Format(time.RFC3339)
	sig := SignLease(priv, "ls_100", "lender1", borrowerID, "work", "claude", expStr)

	resp := &LeaseResponse{
		Status:       "approved",
		LeaseID:      "ls_100",
		ProfileName:  "work",
		Agent:        "claude",
		ExpiresAt:    expiresAt,
		Signature:    sig,
		LenderNodeID: "lender1",
		BorrowerID:   borrowerID,
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(`{"claudeAiOauth":{"accessToken":"secret"}}`)),
			},
		},
	}

	// 1. Unpinned lender when store is present: fails closed and rejects
	_, err = mgr.InstallLease("lender1", "work", resp)
	if err == nil || !strings.Contains(err.Error(), "no pinned public key") {
		t.Fatalf("expected unpinned lender to be rejected, got: %v", err)
	}

	// 2. Pin lender public key in peers.json
	_ = store.SavePeer(PeerInfo{
		ID:        "lender1",
		HostName:  "lender1",
		PublicKey: pub,
	})

	// 3. Pinned lender with valid signature: install succeeds and writes metadata
	localName, err := mgr.InstallLease("lender1", "work", resp)
	if err != nil {
		t.Fatalf("pinned install failed: %v", err)
	}
	meta, err := mgr.GetLeaseMeta(localName)
	if err != nil {
		t.Fatalf("GetLeaseMeta failed: %v", err)
	}
	if meta.Signature != sig {
		t.Errorf("expected signature %q in meta, got %q", sig, meta.Signature)
	}
	if meta.LenderNodeID != "lender1" {
		t.Errorf("expected lender_node_id lender1 in meta, got %q", meta.LenderNodeID)
	}
	if meta.LastVerifiedAt.IsZero() {
		t.Errorf("expected non-zero last_verified_at in meta")
	}

	// 4. Pinned lender with valid signature: renewal / re-install succeeds
	_, err = mgr.InstallLease("lender1", "work", resp)
	if err != nil {
		t.Fatalf("pinned install with valid signature failed: %v", err)
	}

	// 4. Tampered signature: must fail verification and reject
	tamperedResp := *resp
	tamperedResp.Signature = sig[:len(sig)-4] + "dead"
	_, err = mgr.InstallLease("lender1", "work", &tamperedResp)
	if err == nil || !strings.Contains(err.Error(), "cryptographic verification failed") {
		t.Fatalf("expected cryptographic verification failure on tampered signature, got: %v", err)
	}

	// 5. Missing signature when key is pinned: must reject
	missingSigResp := *resp
	missingSigResp.Signature = ""
	_, err = mgr.InstallLease("lender1", "work", &missingSigResp)
	if err == nil || !strings.Contains(err.Error(), "provided no signature") {
		t.Fatalf("expected rejection when signature is missing for pinned lender, got: %v", err)
	}
}

func TestLeaseManager_RevokeLeaseByID(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)

	resp := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_revoke_target_111",
		ProfileName: "active_prof",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(1 * time.Hour),
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(`{"claudeAiOauth":{"accessToken":"secret-token"}}`)),
			},
		},
	}
	pName, err := installTestLease(mgr, "peer1", "active_prof", resp)
	if err != nil {
		t.Fatalf("failed to install test lease: %v", err)
	}

	// 1. Empty leaseID should error
	if _, err := mgr.RevokeLeaseByID(""); err == nil {
		t.Errorf("expected error for empty lease_id")
	}

	// 2. Non-existent / stale leaseID should error and leave existing lease untouched
	if _, err := mgr.RevokeLeaseByID("ls_stale_old_999"); err == nil {
		t.Errorf("expected error for non-matching lease_id")
	}
	meta, err := mgr.GetLeaseMeta(pName)
	if err != nil || meta.Revoked {
		t.Errorf("expected lease to remain unrevoked after mismatched RevokeLeaseByID")
	}

	// 3. Matching leaseID should revoke the lease and scrub credentials
	revokedProfile, err := mgr.RevokeLeaseByID("ls_revoke_target_111")
	if err != nil {
		t.Fatalf("expected successful revocation of matching lease ID, got: %v", err)
	}
	if revokedProfile != pName {
		t.Errorf("expected revoked profile %s, got %s", pName, revokedProfile)
	}

	meta, err = mgr.GetLeaseMeta(pName)
	if err != nil {
		t.Fatalf("failed to read lease meta after revocation: %v", err)
	}
	if !meta.Revoked {
		t.Errorf("expected meta.Revoked to be true")
	}

	// Verify credential file was scrubbed
	credPath := filepath.Join(profilesDir, pName, ".claude", ".credentials.json")
	if _, err := os.Stat(credPath); !os.IsNotExist(err) {
		t.Errorf("expected credentials file to be scrubbed, but it still exists")
	}
}

func TestLeaseManager_RejectsMismatchedLenderNodeID(t *testing.T) {
	tempHome := t.TempDir()
	profilesDir := filepath.Join(tempHome, "profiles")
	_ = os.MkdirAll(profilesDir, 0o700)

	mgr := NewLeaseManager(profilesDir)
	mgr.SetAimDir(tempHome)
	mgr.NotifyFn = func(_, _ string) {}

	store := NewStore(tempHome)
	defer func() { _ = store.Close() }()
	mgr.SetStore(store)

	pubA, _, err := EnsureNodeKeypair(tempHome)
	if err != nil {
		t.Fatalf("EnsureNodeKeypair A: %v", err)
	}
	otherDir := t.TempDir()
	pubB, privB, err := EnsureNodeKeypair(otherDir)
	if err != nil {
		t.Fatalf("EnsureNodeKeypair B: %v", err)
	}

	_ = store.SavePeer(PeerInfo{ID: "peer-a", HostName: "peer-a", VPNIP: "10.8.0.10", PublicKey: pubA})
	_ = store.SavePeer(PeerInfo{ID: "peer-b", HostName: "peer-b", VPNIP: "10.8.0.20", PublicKey: pubB})

	borrowerID, _ := os.Hostname()
	if borrowerID == "" {
		borrowerID = "borrower-node"
	}
	expiresAt := time.Now().Add(2 * time.Hour)
	sigB := SignLease(privB, "ls_spoof_1", "peer-b", borrowerID, "work", "claude", expiresAt.UTC().Format(time.RFC3339))

	// Request sent to peer-a, but attacker responds with LenderNodeID="peer-b" and peer-b's signature: must fail!
	respSpoof := &LeaseResponse{
		Status:       "approved",
		LeaseID:      "ls_spoof_1",
		ProfileName:  "work",
		Agent:        "claude",
		ExpiresAt:    expiresAt,
		Signature:    sigB,
		LenderNodeID: "peer-b",
		BorrowerID:   borrowerID,
		Payload: &SharePayload{
			Files: map[string]string{
				".claude/.credentials.json": base64.StdEncoding.EncodeToString([]byte(`{"claudeAiOauth":{"accessToken":"spoofed"}}`)),
			},
		},
	}
	if _, err := mgr.InstallLease("peer-a", "work", respSpoof); err == nil || !strings.Contains(err.Error(), "does not match pinned peer") {
		t.Fatalf("expected lender_node_id mismatch error, got %v", err)
	}

	// Unknown sourcePeer cannot borrow peer-b's pinned key via spoofed LenderNodeID
	if _, err := mgr.InstallLease("unpinned-peer", "work", respSpoof); err == nil || !strings.Contains(err.Error(), "no pinned public key") {
		t.Fatalf("expected unpinned peer rejection even when lender_node_id names peer-b, got %v", err)
	}
}

func TestPeerMatchesIdentifier_LocalSuffix(t *testing.T) {
	peer := PeerInfo{ID: "node-1", HostName: "Adrijs-MacBook-Pro.local", VPNIP: "10.8.0.5"}
	cases := []struct {
		id   string
		want bool
	}{
		{"Adrijs-MacBook-Pro", true},
		{"adrijs-macbook-pro.local", true},
		{"Adrijs-MacBook-Pro.LOCAL", true},
		{"node-1", true},
		{"10.8.0.5", true},
		{"other-host", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := peerMatchesIdentifier(peer, tc.id); got != tc.want {
			t.Errorf("peerMatchesIdentifier(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}

func TestLeaseManager_InstallLease_FailsClosedOnUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping permission test when running as root")
	}
	mgr, profilesDir := setupTestLeaseManager(t)
	targetDir := filepath.Join(profilesDir, "peer-a:permprof")
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "secret.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(targetDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(targetDir, 0o700) })

	resp := &LeaseResponse{
		Status:      "approved",
		LeaseID:     "ls_unreadable",
		ProfileName: "permprof",
		Agent:       "claude",
		ExpiresAt:   time.Now().Add(time.Hour),
		Payload:     &SharePayload{Files: map[string]string{}},
	}
	if _, err := mgr.InstallLease("peer-a", "permprof", resp); err == nil {
		t.Fatalf("expected InstallLease to fail closed on unreadable permanent profile directory")
	}
}

func TestLeaseManager_RecordLeaseHeartbeat_AndGuards(t *testing.T) {
	mgr, profilesDir := setupTestLeaseManager(t)
	profName := "peer-a:hb"
	profDir := filepath.Join(profilesDir, profName)
	if err := os.MkdirAll(profDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * time.Minute).UTC()
	meta := LeaseMeta{
		LeaseID:        "ls_hb_1",
		SourcePeer:     "peer-a",
		SourceProfile:  "hb",
		Agent:          "codex",
		GrantedAt:      oldTime,
		ExpiresAt:      time.Now().Add(time.Hour),
		LastVerifiedAt: oldTime,
	}
	data, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(filepath.Join(profDir, ".aim-lease.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := mgr.RecordLeaseHeartbeat(profName, "", true); err == nil {
		t.Errorf("expected error for empty lease_id")
	}
	if err := mgr.RecordLeaseHeartbeat("../escape", "ls_hb_1", true); err == nil {
		t.Errorf("expected error for traversal profile name")
	}
	// Mismatched lease_id must be a no-op
	if err := mgr.RecordLeaseHeartbeat(profName, "ls_other", false); err != nil {
		t.Fatalf("unexpected error on mismatched lease_id: %v", err)
	}
	got, err := mgr.GetLeaseMeta(profName)
	if err != nil || got.Revoked {
		t.Fatalf("expected mismatched lease_id not to revoke lease, err=%v revoked=%v", err, got != nil && got.Revoked)
	}
	// Active heartbeat updates LastVerifiedAt
	if err := mgr.RecordLeaseHeartbeat(profName, "ls_hb_1", true); err != nil {
		t.Fatalf("RecordLeaseHeartbeat active failed: %v", err)
	}
	got, err = mgr.GetLeaseMeta(profName)
	if err != nil || !got.LastVerifiedAt.After(oldTime) {
		t.Fatalf("expected LastVerifiedAt to advance, old=%v got=%v err=%v", oldTime, got.LastVerifiedAt, err)
	}
	// Inactive heartbeat revokes and scrubs
	if err := mgr.RecordLeaseHeartbeat(profName, "ls_hb_1", false); err != nil {
		t.Fatalf("RecordLeaseHeartbeat revoke failed: %v", err)
	}
	got, err = mgr.GetLeaseMeta(profName)
	if err != nil || !got.Revoked {
		t.Fatalf("expected lease to be revoked, err=%v got=%+v", err, got)
	}
	// Subsequent active heartbeat must NOT un-revoke
	if err := mgr.RecordLeaseHeartbeat(profName, "ls_hb_1", true); err != nil {
		t.Fatalf("unexpected error on active heartbeat after revoke: %v", err)
	}
	got, err = mgr.GetLeaseMeta(profName)
	if err != nil || !got.Revoked {
		t.Fatalf("expected revoked lease to stay revoked, err=%v got=%+v", err, got)
	}
}

func TestLeaseManager_ScrubCredentials_ReturnsErrorOnUnremovable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping permission test when running as root")
	}
	mgr, profilesDir := setupTestLeaseManager(t)
	profDir := filepath.Join(profilesDir, "peer-a:ro")
	codexDir := filepath.Join(profDir, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"secret":"tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	meta := LeaseMeta{
		LeaseID:    "ls_ro",
		SourcePeer: "peer-a",
		Agent:      "codex",
		ExpiresAt:  time.Now().Add(time.Hour),
	}
	metaBytes, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(filepath.Join(profDir, ".aim-lease.json"), metaBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	// Lock .codex directory read-only so zero-write/remove fails
	if err := os.Chmod(codexDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(codexDir, 0o700) })

	if err := mgr.RevokeLease("peer-a:ro"); err == nil {
		t.Fatalf("expected RevokeLease to return error when credential scrub fails")
	}
}

// A peer can be added again under another name while a lease from it still runs under the old one.
func TestInstallLease_RenewsFromALenderKnownByAnotherName(t *testing.T) {
	mgr, _ := setupTestLeaseManager(t)
	files := map[string]string{".codex/auth.json": fakeCodexLogin}
	renew := func(leaseID string, key ed25519.PrivateKey) error {
		resp := leaseWith(leaseID, "codex", nil, files)
		resp.LenderNodeID, resp.BorrowerID = "bobs-node", "borrower"
		resp.Signature = SignLease(key, leaseID, "bobs-node", "borrower", "work", "codex", resp.ExpiresAt.UTC().Format(time.RFC3339))
		_, err := mgr.InstallLease("10.0.0.5", "work", resp)
		return err
	}
	_, other := newKey(t)
	store := NewStore(mgr.getAimDir())
	defer func() { _ = store.Close() }()
	if err := store.SavePeer(PeerInfo{ID: "bobs-node", HostName: "bobs-mac", VPNIP: "10.0.0.5", PublicKey: testLenderPub}); err != nil {
		t.Fatal(err)
	}
	if err := renew("ls-1", testLenderPriv); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePeer("10.0.0.5"); err != nil {
		t.Fatal(err)
	}
	if err := renew("ls-2", testLenderPriv); err == nil || !strings.Contains(err.Error(), "no pinned public key") {
		t.Errorf("a lender nobody knows: error = %v", err)
	}
	if err := store.SavePeer(PeerInfo{ID: "bobs-node", HostName: "bobs-mac", VPNIP: "10.0.0.9", PublicKey: testLenderPub}); err != nil {
		t.Fatal(err)
	}
	if err := renew("ls-3", testLenderPriv); err != nil {
		t.Errorf("renewal after the address changed: %v", err)
	}
	if err := renew("ls-4", other); err == nil {
		t.Error("accepted a lease signed with another key")
	}
}

// The notice must have left when the command ends, and go to the lender alone.
func TestReleaseLease_TellsTheLenderOverTLS(t *testing.T) {
	mgr, _ := setupTestLeaseManager(t)
	mgr.NotifyFn = nil
	pub, priv := newKey(t)
	var told atomic.Value
	addr, _ := startTLSPeer(t, certificateFor(t, pub, priv), func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		told.Store(r.URL.Path + " " + string(body))
	})
	store := NewStore(mgr.getAimDir())
	defer func() { _ = store.Close() }()
	if err := store.SavePeer(PeerInfo{ID: "lender", HostName: "lender", VPNIP: addr, PublicKey: pub}); err != nil {
		t.Fatal(err)
	}
	resp := leaseWith("ls-1", "codex", nil, map[string]string{".codex/auth.json": fakeCodexLogin})
	resp.LenderNodeID, resp.BorrowerID = "lender", "borrower"
	resp.Signature = SignLease(priv, "ls-1", "lender", "borrower", "work", "codex", resp.ExpiresAt.UTC().Format(time.RFC3339))
	name, err := mgr.InstallLease("lender", "work", resp)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReleaseLease(name); err != nil {
		t.Fatal(err)
	}
	mgr.WaitForNotices()
	if got, _ := told.Load().(string); !strings.HasPrefix(got, "/api/share/lease/release ") || !strings.Contains(got, `"lease_id":"ls-1"`) || !strings.Contains(got, `"borrower_id":"borrower"`) {
		t.Errorf("the lender was told %q", got)
	}
}
