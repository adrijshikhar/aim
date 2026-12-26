package share

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/profile"
)

const (
	agentClaude = "claude"
	agentCodex  = "codex"
	agentAgy    = "agy"
	agentGemini = "gemini"

	claudeCredentialsFile = ".claude/.credentials.json" //nolint:gosec // G101: a path, not a credential
)

// lendableAgents lists every agent a profile can lend, in the order they are reported.
var lendableAgents = []string{agentClaude, agentCodex, agentAgy, agentGemini}

// payloadRule says how much of one file a lease may carry.
type payloadRule struct {
	agent string
	// signsIn marks a file that signs the agent in. An agent without one has nothing to lend.
	signsIn bool
	// keys, when set, are the only top-level JSON keys kept; without them the file passes unchanged.
	keys []string
	// withheld marks a file that older versions lent whole. It is neither lent nor installed now.
	withheld bool
}

// claudeConfigKeys are what a leased profile needs from .claude.json: who the account is, and that first-run
// onboarding is done, because a leased profile is not seeded from the borrower's own ~/.claude.json. Everything
// else there belongs to the lender: MCP servers with their secrets and commands, projects, prompt history.
var claudeConfigKeys = []string{"oauthAccount", "hasCompletedOnboarding", "lastOnboardingVersion"}

// payloadRules is the closed list of files a lease payload may name. Both sides apply it: the lender so that
// nothing but sign-in data leaves the machine, the borrower so that a hostile lender cannot plant a command.
var payloadRules = map[string]payloadRule{
	// Next to the Claude login this file can hold mcpOAuth, the lender's tokens for MCP servers.
	claudeCredentialsFile:  {agent: agentClaude, signsIn: true, keys: []string{"claudeAiOauth"}},
	".claude/auth.json":    {agent: agentClaude, signsIn: true},
	".claude.json":         {agent: agentClaude, keys: claudeConfigKeys},
	".claude/.claude.json": {agent: agentClaude, keys: claudeConfigKeys},

	".codex/auth.json": {agent: agentCodex, signsIn: true},
	// No adapter reads this file, and .config is usually a link to the user's own home: lending it would send
	// the lender's personal login, and installing it would overwrite the borrower's.
	".config/codex/auth.json": {agent: agentCodex, withheld: true},
	// The Codex adapter gives a leased profile the borrower's own config.toml.
	".codex/config.toml": {agent: agentCodex, withheld: true},

	".gemini/antigravity-cli/antigravity-oauth-token": {agent: agentAgy, signsIn: true},
	// Nothing in aim reads this file.
	".gemini/antigravity-cli/config.json": {agent: agentAgy, withheld: true},
	// A Google Cloud login reaches far beyond an agent's quota.
	".config/gcloud/application_default_credentials.json": {agent: agentAgy, withheld: true},

	".gemini/gemini-oauth-token": {agent: agentGemini, signsIn: true},
	".gemini/oauth.json":         {agent: agentGemini, signsIn: true},
}

// sanitizePayloadFile returns the part of a payload file that may be lent or installed, or nothing when the
// whole file is to be left out. rel must be a key of payloadRules. Errors never quote the file's content.
func sanitizePayloadFile(rel string, data []byte) ([]byte, error) {
	rule, known := payloadRules[rel]
	if !known {
		return nil, fmt.Errorf("%s is not a file that can be lent", rel)
	}
	if rule.withheld || len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	if len(rule.keys) == 0 {
		return data, nil
	}

	var all map[string]json.RawMessage
	if json.Unmarshal(data, &all) != nil {
		// The parser's own message is left out because it quotes the file.
		return nil, fmt.Errorf("%s is not a valid JSON object", rel)
	}
	kept := make(map[string]json.RawMessage, len(rule.keys))
	for _, key := range rule.keys {
		if value, ok := all[key]; ok {
			kept[key] = value
		}
	}
	if len(kept) == 0 {
		return nil, nil
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return nil, fmt.Errorf("%s could not be rewritten as JSON", rel)
	}
	if rel == claudeCredentialsFile && !profile.HasClaudeCredentials(out) {
		return nil, nil
	}
	return out, nil
}

// readLendableFile reads the lendable part of one profile file; a missing file yields nothing.
func readLendableFile(profDir, rel string) ([]byte, error) {
	if payloadRules[rel].withheld {
		return nil, nil
	}
	data, err := os.ReadFile(filepath.Join(profDir, filepath.FromSlash(rel))) //nolint:gosec // G304: rel is a key of payloadRules
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sanitizePayloadFile(rel, data)
}

// PackageProfileCredentials collects what a borrower needs to sign in as the profile: for one agent, or for
// every agent the profile is signed in to when agent is empty or "all".
func PackageProfileCredentials(profilesDir, profileName, agent string) (*SharePayload, error) {
	cleanProfilesRoot := filepath.Clean(profilesDir)
	profDir := filepath.Clean(filepath.Join(profilesDir, profileName))
	if !strings.HasPrefix(profDir, cleanProfilesRoot+string(filepath.Separator)) {
		return nil, fmt.Errorf("invalid profile name %q: path traversal", profileName)
	}

	files := make(map[string]string)
	for _, candidate := range lendableAgents {
		if agent == "" || agent == "all" || agent == candidate {
			packageAgentFiles(profDir, candidate, files)
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no credentials found for profile %q (agent %s)", profileName, agent)
	}
	return &SharePayload{Files: files}, nil
}

// packageAgentFiles adds one agent's lendable files to files, or none when the profile is not signed in to it.
func packageAgentFiles(profDir, agent string, files map[string]string) {
	found := make(map[string][]byte)
	signedIn := false
	for rel, rule := range payloadRules {
		if rule.agent != agent {
			continue
		}
		data, err := readLendableFile(profDir, rel)
		if err != nil {
			logger.Warn("[share] %s of profile %q is not lent: %v", rel, filepath.Base(profDir), err)
			continue
		}
		if len(data) > 0 {
			found[rel] = data
			signedIn = signedIn || rule.signsIn
		}
	}

	// Without a login on disk, read it from the Keychain item scoped to this profile, never from another one.
	if agent == agentClaude && len(found[claudeCredentialsFile]) == 0 {
		item := profile.ReadScopedClaudeKeychainCredentials(filepath.Join(profDir, ".claude"))
		if data, err := sanitizePayloadFile(claudeCredentialsFile, item); err == nil && len(data) > 0 {
			found[claudeCredentialsFile] = data
			signedIn = true
		}
	}

	if !signedIn {
		return
	}
	for rel, data := range found {
		files[rel] = base64.StdEncoding.EncodeToString(data)
	}
}

// DetectAgentsInFiles names the agents that the files of a payload sign in.
func DetectAgentsInFiles(files map[string]string) []string {
	detected := make([]string, 0, len(lendableAgents))
	for _, agent := range lendableAgents {
		for rel := range files {
			if rule := payloadRules[filepath.ToSlash(rel)]; rule.signsIn && rule.agent == agent {
				detected = append(detected, agent)
				break
			}
		}
	}
	return detected
}

// agentName is what the name of an agent can look like.
var agentName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// validateLeaseAgents refuses agent names with other characters than letters and digits: a name ends up in the
// command that the borrower is told to run. An agent that is merely unknown here does no harm.
func validateLeaseAgents(resp *LeaseResponse) error {
	for _, agent := range append([]string{resp.Agent}, resp.Agents...) {
		if agent != "" && !agentName.MatchString(agent) {
			return fmt.Errorf("the invalid agent name %q", agent)
		}
	}
	return nil
}

// leasedAgents names the agents an incoming lease can run: those the lender listed, then those that the kept
// files sign in. An agent whose files were all filtered out is left out even if the lender listed it.
func leasedAgents(resp *LeaseResponse, kept map[string]string) []string {
	signedIn := DetectAgentsInFiles(kept)
	unusable := make(map[string]bool)
	if resp.Payload != nil {
		for rel := range resp.Payload.Files {
			agent := payloadRules[filepath.ToSlash(filepath.Clean(rel))].agent
			unusable[agent] = !slices.Contains(signedIn, agent)
		}
	}

	agents := make([]string, 0, len(lendableAgents))
	for _, agent := range slices.Concat([]string{resp.Agent}, resp.Agents, signedIn) {
		if agent != "" && !unusable[agent] && !slices.Contains(agents, agent) {
			agents = append(agents, agent)
		}
	}
	return agents
}

// populateProfileAgents fills in which agents a shared profile offers. It looks only at files, because it runs
// for every ping and must not start a Keychain lookup on a peer's behalf.
func (s *Server) populateProfileAgents(p *SharedProfileConfig) {
	if len(p.Agents) > 0 {
		return
	}
	var agents []string
	if p.Agent != "" {
		agents = append(agents, p.Agent)
	}
	if s.profilesDir != "" {
		profDir := filepath.Join(s.profilesDir, p.Name)
		for _, agent := range lendableAgents {
			if !slices.Contains(agents, agent) && hasLendableLogin(profDir, agent) {
				agents = append(agents, agent)
			}
		}
	}
	if len(agents) > 0 {
		p.Agents = agents
		if p.Agent == "" {
			p.Agent = agents[0]
		}
	}
}

// hasLendableLogin reports whether the profile looks signed in to agent. On macOS the Claude login can be in the
// Keychain alone; the account in the Claude config is then the sign of it that a file shows.
func hasLendableLogin(profDir, agent string) bool {
	if agent == agentClaude && profile.UsesClaudeKeychain() && hasClaudeAccount(profDir) {
		return true
	}
	for rel, rule := range payloadRules {
		if rule.agent != agent || !rule.signsIn {
			continue
		}
		if data, err := readLendableFile(profDir, rel); err == nil && len(data) > 0 {
			return true
		}
	}
	return false
}

// hasClaudeAccount reports whether a profile without a credentials file names a Claude account.
func hasClaudeAccount(profDir string) bool {
	if _, err := os.Stat(filepath.Join(profDir, filepath.FromSlash(claudeCredentialsFile))); err == nil {
		return false
	}
	for _, rel := range []string{".claude/.claude.json", ".claude.json"} {
		var config struct {
			Account json.RawMessage `json:"oauthAccount"`
		}
		data, err := readLendableFile(profDir, rel)
		if err == nil && json.Unmarshal(data, &config) == nil && len(config.Account) > 0 && string(config.Account) != "null" {
			return true
		}
	}
	return false
}
