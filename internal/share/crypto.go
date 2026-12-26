package share

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/merge"
)

// EnsureNodeKeypair returns the identity key of the node whose data is in aimDir, and creates one if there is none
// yet. A key that is there but cannot be read is an error: peers would refuse this node with a new one.
// node.key is written with 0600 permissions, node.pub with 0644 permissions.
func EnsureNodeKeypair(aimDir string) (ed25519.PublicKey, ed25519.PrivateKey, error) {
	if aimDir == "" {
		return nil, nil, fmt.Errorf("aimDir cannot be empty")
	}
	keyPath := filepath.Join(aimDir, "node.key")
	priv, err := readNodeKey(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		priv, err = createNodeKey(keyPath)
	}
	if err != nil {
		return nil, nil, err
	}
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return nil, nil, errors.New("unexpected ed25519 public key type")
	}

	// node.pub is only a copy for people and tools: the private key says what the public key is.
	pubPath := filepath.Join(aimDir, "node.pub")
	if saved, err := os.ReadFile(pubPath); err != nil || !bytes.Equal(saved, pub) { //nolint:gosec // G304: fixed name in the aim directory
		if err := merge.AtomicWrite(pubPath, pub, 0o644); err != nil {
			logger.Debug("[share] could not write %s: %v", pubPath, err)
		}
	}
	return pub, priv, nil
}

func readNodeKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: fixed name in the aim directory
	if err != nil {
		return nil, fmt.Errorf("read identity key: %w", err)
	}
	// The second half of the file is the public key. If it does not belong to the first, no peer could verify this node.
	if len(data) != ed25519.PrivateKeySize || !bytes.Equal(data, ed25519.NewKeyFromSeed(data[:ed25519.SeedSize])) {
		return nil, fmt.Errorf("identity key %s is damaged; restore it from a backup, or delete it to get a new identity, "+
			"which every teammate then has to add again", path)
	}
	return ed25519.PrivateKey(data), nil
}

// createNodeKey makes a new key, unless another process made one first.
func createNodeKey(path string) (ed25519.PrivateKey, error) {
	lock, err := merge.LockExclusive(path+".lock", storeLockTimeout)
	if err != nil {
		return nil, fmt.Errorf("lock identity key: %w", err)
	}
	defer func() { _ = lock.Unlock() }()
	if priv, err := readNodeKey(path); !errors.Is(err, os.ErrNotExist) {
		return priv, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("failed to generate node keypair: %w", err)
	}
	if err := merge.AtomicWrite(path, priv, 0o600); err != nil {
		return nil, fmt.Errorf("write private key: %w", err)
	}
	return priv, nil
}

// KeyFingerprint returns the SHA-256 of a node's public key in the form ssh-keygen
// prints, for two people to compare. It is empty for anything but a full key.
func KeyFingerprint(pub ed25519.PublicKey) string {
	if len(pub) != ed25519.PublicKeySize {
		return ""
	}
	sum := sha256.Sum256(pub)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// CanonicalRevocationString formats the revocation parameters into a deterministic manifest string.
func CanonicalRevocationString(leaseID, lenderID string) string {
	return fmt.Sprintf("REVOKE|%s|%s", leaseID, lenderID)
}

// SignRevocation signs the canonical revocation manifest using the lender's private key.
func SignRevocation(privKey ed25519.PrivateKey, leaseID, lenderID string) string {
	if len(privKey) != ed25519.PrivateKeySize {
		return ""
	}
	canonical := CanonicalRevocationString(leaseID, lenderID)
	sig := ed25519.Sign(privKey, []byte(canonical))
	return hex.EncodeToString(sig)
}

// VerifyRevocationSignature verifies an Ed25519 signature over a canonical revocation manifest.
func VerifyRevocationSignature(pubKey ed25519.PublicKey, leaseID, lenderID, signatureHex string) bool {
	if len(pubKey) != ed25519.PublicKeySize {
		return false
	}
	sigBytes, err := hex.DecodeString(signatureHex)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return false
	}
	canonical := CanonicalRevocationString(leaseID, lenderID)
	return ed25519.Verify(pubKey, []byte(canonical), sigBytes)
}

// CanonicalLeaseString formats the lease parameters into a deterministic pipe-delimited manifest string.
func CanonicalLeaseString(leaseID, lenderID, borrowerID, profileName, agent, expiresAt string) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s", leaseID, lenderID, borrowerID, profileName, agent, expiresAt)
}

// SignLease signs the canonical lease manifest using the lender's private key and returns a hex string.
func SignLease(privKey ed25519.PrivateKey, leaseID, lenderID, borrowerID, profileName, agent, expiresAt string) string {
	if len(privKey) != ed25519.PrivateKeySize {
		return ""
	}
	canonical := CanonicalLeaseString(leaseID, lenderID, borrowerID, profileName, agent, expiresAt)
	sig := ed25519.Sign(privKey, []byte(canonical))
	return hex.EncodeToString(sig)
}

// VerifyLeaseSignature verifies a hex-encoded Ed25519 signature against the canonical lease manifest.
func VerifyLeaseSignature(pubKey ed25519.PublicKey, leaseID, lenderID, borrowerID, profileName, agent, expiresAt, signatureHex string) bool {
	if len(pubKey) != ed25519.PublicKeySize {
		return false
	}
	sigBytes, err := hex.DecodeString(signatureHex)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return false
	}
	canonical := CanonicalLeaseString(leaseID, lenderID, borrowerID, profileName, agent, expiresAt)
	return ed25519.Verify(pubKey, []byte(canonical), sigBytes)
}
