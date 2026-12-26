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
	codexCredentialsFile  = ".codex/auth.json"          //nolint:gosec // G101: a path, not a credential
	codexAPIKey           = "OPENAI_API_KEY"            //nolint:gosec // G101: the name of a key, not a key
)

// lendableAgents lists every agent a profile can lend, in the order they are reported.
var lendableAgents = []string{agentClaude, agentCodex, agentAgy, agentGemini}

// payloadRule says how much of one file a lease may carry.
type payloadRule struct {
	agent string
	// signsIn is set for a file that can sign the agent in, and reports whether its lendable part does. A file that
	// does not is left out, and an agent without one that does has nothing to lend.
	signsIn func(data []byte) bool
	// keys, when set, are the only top-level JSON keys kept; without them the file passes unchanged.
	keys []string
	// nested is a key among keys whose value is an object to which keys apply again.
	nested string
	// tail allows garbage after the JSON object, which is cut off.
	tail bool
	// plain allows content that is no JSON object or list, which passes unchanged.
	plain bool
	// withheld marks a file that older versions lent whole. It is neither lent nor installed now.
	withheld bool
}

// claudeConfigKeys are what a leased profile needs from .claude.json: who the account is, and that first-run
// onboarding is done, because a leased profile is not seeded from the borrower's own ~/.claude.json. Everything
// else there belongs to the lender: MCP servers with their secrets and commands, projects, prompt history.
var claudeConfigKeys = []string{"oauthAccount", "hasCompletedOnboarding", "lastOnboardingVersion"}

// oauthTokenKeys are the fields of a Google OAuth token file that sign an agent in. A client secret is not among them.
var oauthTokenKeys = []string{
	"token", "auth_method", "access_token", "refresh_token", "token_type", "expiry", "expiry_date", "scope", "id_token", "id_token_email",
}

// maxLendableFile is far more than any login file, and than the Claude config of a heavy user.
const maxLendableFile = 64 << 20

// payloadRules is the closed list of files a lease payload may name. Both sides apply it: the lender so that
// nothing but sign-in data leaves the machine, the borrower so that a hostile lender cannot plant a command.
var payloadRules = map[string]payloadRule{
	// Next to the Claude login this file can hold mcpOAuth, the lender's tokens for MCP servers.
	claudeCredentialsFile: {agent: agentClaude, signsIn: profile.HasClaudeCredentials, keys: []string{"claudeAiOauth"}},
	// Claude Code does not read this file, so it signs nobody in.
	".claude/auth.json":    {agent: agentClaude, withheld: true},
	".claude.json":         {agent: agentClaude, keys: claudeConfigKeys},
	".claude/.claude.json": {agent: agentClaude, keys: claudeConfigKeys},

	// Amazon Bedrock keys and personal access tokens, which this file can hold too, reach beyond the agent.
	codexCredentialsFile: {agent: agentCodex, signsIn: hasCodexLogin, keys: []string{"auth_mode", codexAPIKey, "tokens", "last_refresh"}},
	// No adapter reads this file, and .config is usually a link to the user's own home: lending it would send
	// the lender's personal login, and installing it would overwrite the borrower's.
	".config/codex/auth.json": {agent: agentCodex, withheld: true},
	// The Codex adapter gives a leased profile the borrower's own config.toml.
	".codex/config.toml": {agent: agentCodex, withheld: true},

	// The agy adapter repairs a file with garbage at its end, so such a file is a login too.
	".gemini/antigravity-cli/antigravity-oauth-token": {agent: agentAgy, signsIn: hasOAuthToken, tail: true, keys: oauthTokenKeys, nested: "token"},
	// Nothing in aim reads this file.
	".gemini/antigravity-cli/config.json": {agent: agentAgy, withheld: true},
	// A Google Cloud login reaches far beyond an agent's quota.
	".config/gcloud/application_default_credentials.json": {agent: agentAgy, withheld: true},

	// Not necessarily JSON: the adapter takes any content for a login.
	".gemini/gemini-oauth-token": {agent: agentGemini, signsIn: hasGeminiLogin, plain: true, keys: oauthTokenKeys, nested: "token"},
	// Nothing in aim reads this file.
	".gemini/oauth.json": {agent: agentGemini, withheld: true},
}

// sanitizePayloadFile returns the part of a payload file that may be lent or installed, or nothing when the
// whole file is to be left out. rel must be a key of payloadRules. Errors never quote the file's content.
func sanitizePayloadFile(rel string, data []byte) ([]byte, error) {
	rule, known := payloadRules[rel]
	if !known {
		return nil, fmt.Errorf("%s is not a file that can be lent", rel)
	}
	data = bytes.TrimPrefix(data, []byte("\ufeff")) // a byte order mark would make an object look like a plain token
	if rule.withheld || len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	out := data
	if len(rule.keys) > 0 && (!rule.plain || startsJSON(data)) {
		kept, err := keepKeys(data, rule)
		if err != nil {
			// The parser's own message is left out because it quotes the file.
			return nil, fmt.Errorf("%s is not a valid JSON object", rel)
		}
		if out = kept; len(out) == 0 {
			return nil, nil
		}
	}
	if rule.signsIn != nil && !rule.signsIn(out) {
		return nil, nil
	}
	return out, nil
}

// keepKeys rewrites a JSON object with only the keys that rule allows, and returns nothing when none is there.
func keepKeys(data []byte, rule payloadRule) ([]byte, error) {
	var all map[string]json.RawMessage
	var err error
	if rule.tail {
		err = json.NewDecoder(bytes.NewReader(data)).Decode(&all)
	} else {
		err = json.Unmarshal(data, &all)
	}
	if err != nil {
		return nil, err
	}
	kept := pickKeys(all, rule.keys)
	if value, ok := kept[rule.nested]; ok {
		var inner map[string]json.RawMessage
		if json.Unmarshal(value, &inner) != nil || inner == nil {
			delete(kept, rule.nested)
		} else if kept[rule.nested], err = json.Marshal(pickKeys(inner, rule.keys)); err != nil {
			return nil, err
		}
		// Where both levels set a field, the adapter uses the inner one, so the outer one can be another login.
		for key := range inner {
			if key != rule.nested && jsonString(inner[key]) != "" {
				delete(kept, key)
			}
		}
	}
	if rule.agent == agentCodex {
		keepOneCodexLogin(kept)
	}
	if len(kept) == 0 {
		return nil, nil
	}
	return json.Marshal(kept)
}

func pickKeys(all map[string]json.RawMessage, keys []string) map[string]json.RawMessage {
	kept := make(map[string]json.RawMessage, len(keys))
	for _, key := range keys {
		if value, ok := all[key]; ok {
			kept[key] = value
		}
	}
	return kept
}

// keepOneCodexLogin drops the logins that Codex does not use: its file can hold an API key and a ChatGPT login side by
// side, and either next to Bedrock keys. Codex goes by auth_mode, and without one an API key wins.
func keepOneCodexLogin(auth map[string]json.RawMessage) {
	mode := jsonString(auth["auth_mode"])
	if raw := bytes.TrimSpace(auth["auth_mode"]); mode == "" && len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		mode = "invalid" // no text, so not the same as absent
	}
	usesKey := mode == "apikey" || mode == "" && jsonString(auth[codexAPIKey]) != ""
	usesTokens := mode == "chatgpt" || mode == "chatgptAuthTokens" || mode == "" && !usesKey
	if !usesKey && mode != "" {
		delete(auth, codexAPIKey)
	}
	if !usesTokens {
		delete(auth, "tokens")
		delete(auth, "last_refresh")
	}
}

// hasCodexLogin reports whether a Codex auth.json holds ChatGPT tokens or an API key.
func hasCodexLogin(data []byte) bool {
	var auth struct {
		APIKey json.RawMessage            `json:"OPENAI_API_KEY"`
		Tokens map[string]json.RawMessage `json:"tokens"`
	}
	return json.Unmarshal(data, &auth) == nil && (jsonString(auth.APIKey) != "" || holdsToken(auth.Tokens))
}

// hasOAuthToken reports whether an OAuth token file holds a token, at its top or under "token".
func hasOAuthToken(data []byte) bool {
	var file, nested map[string]json.RawMessage
	if json.Unmarshal(data, &file) != nil {
		return false
	}
	return holdsToken(file) || json.Unmarshal(file["token"], &nested) == nil && holdsToken(nested)
}

func hasGeminiLogin(data []byte) bool {
	return len(bytes.TrimSpace(data)) > 0 && (!startsJSON(data) || hasOAuthToken(data))
}

// canBeLent reports whether a lease can hold a login of agent.
func canBeLent(agent string) bool {
	for _, rule := range payloadRules {
		if rule.agent == agent && rule.signsIn != nil {
			return true
		}
	}
	return false
}

// startsJSON reports whether data looks like a JSON object or list, and so like no plain token.
func startsJSON(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	return len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
}

func holdsToken(m map[string]json.RawMessage) bool {
	return jsonString(m["access_token"]) != "" || jsonString(m["refresh_token"]) != ""
}

// jsonString returns the trimmed JSON string in raw, or nothing for any other value.
func jsonString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// readLendableFile reads the lendable part of one profile file; a missing file yields nothing. A link that leads out
// of the profile, or a profile that is itself a link, is an error: what is behind it, such as the user's own login,
// was not shared.
func readLendableFile(profDir, rel string) ([]byte, error) {
	if payloadRules[rel].withheld {
		return nil, nil
	}
	data, err := readProfileFile(profDir, filepath.FromSlash(rel))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sanitizePayloadFile(rel, data)
}

func readProfileFile(profDir, name string) ([]byte, error) {
	root, err := openRealRoot(profDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	// Every ping reads these files. A pipe would block it, and a huge file would fill the memory.
	if !info.Mode().IsRegular() || info.Size() > maxLendableFile {
		return nil, errors.New("it is no regular file, or too large for a login")
	}
	return root.ReadFile(name)
}

// PackageProfileCredentials collects what a borrower needs to sign in as the profile: for one agent, or for
// every agent the profile is signed in to when agent is empty or "all".
func PackageProfileCredentials(profilesDir, profileName, agent string) (*SharePayload, error) {
	if agent == "" || agent == "all" {
		return packageAgents(profilesDir, profileName, lendableAgents)
	}
	return packageAgents(profilesDir, profileName, []string{agent})
}

// PackageSharedProfile is PackageProfileCredentials within the limits of what the user shared: a profile that is no
// longer shared lends nothing, one that is shared for certain agents lends no other login, and no agent at all is no
// request for every login.
func PackageSharedProfile(store *ShareStore, profilesDir, profileName, agent string) (*SharePayload, error) {
	if agent == "" {
		return nil, fmt.Errorf("profile %q is not signed in to an agent it is shared for", profileName)
	}
	shared := store.GetAllSharedProfiles()
	index := slices.IndexFunc(shared, func(p SharedProfileConfig) bool { return p.Name == profileName })
	if index < 0 {
		return nil, fmt.Errorf("profile %q is not shared", profileName)
	}
	sharedFor := shared[index].Agents
	switch {
	case len(sharedFor) == 0:
		return PackageProfileCredentials(profilesDir, profileName, agent)
	case agent == "all":
		return packageAgents(profilesDir, profileName, sharedFor)
	case slices.Contains(sharedFor, agent):
		return packageAgents(profilesDir, profileName, []string{agent})
	default:
		return nil, fmt.Errorf("profile %q is not shared for %s", profileName, agent)
	}
}

func packageAgents(profilesDir, profileName string, agents []string) (*SharePayload, error) {
	if err := profile.ValidateProfileName(profileName); err != nil {
		return nil, err
	}
	profDir := filepath.Join(profilesDir, profileName)
	// Checked once more for every file, but the Keychain would answer for a linked or deleted profile too.
	root, err := openRealRoot(profDir)
	if err != nil {
		return nil, fmt.Errorf("profile %q is not lent: %w", profileName, err)
	}
	_ = root.Close()

	files := make(map[string]string)
	for _, agent := range agents {
		packageAgentFiles(profDir, agent, files)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no credentials found for profile %q (agent %s)", profileName, strings.Join(agents, ", "))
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
			signedIn = signedIn || rule.signsIn != nil
		}
	}

	// Without a login on disk, read it from the Keychain item scoped to this profile, never from another one. A logout
	// that could not reach the Keychain leaves the item there.
	if agent == agentClaude && len(found[claudeCredentialsFile]) == 0 && !profile.IsAgentLoggedOut(profDir, agentClaude) {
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
			if rule := payloadRules[filepath.ToSlash(rel)]; rule.signsIn != nil && rule.agent == agent {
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
		if agent != "" && agent != "all" && !unusable[agent] && !slices.Contains(agents, agent) {
			agents = append(agents, agent)
		}
	}
	return agents
}

// populateProfileAgents fills in which agents a shared profile offers: those it is signed in to, the configured one
// first. A configured agent stays even without a login: the user chose it, so no other login goes out in its place. It
// looks only at files, because it runs for every ping and must not start a Keychain lookup on a peer's behalf.
func (s *Server) populateProfileAgents(p *SharedProfileConfig) {
	if s.profilesDir == "" {
		return
	}
	if profile.ValidateProfileName(p.Name) != nil {
		p.Agents = nil
		return
	}
	offered := p.Agents
	if len(offered) == 0 {
		offered = lendableAgents
	}
	profDir := filepath.Join(s.profilesDir, p.Name)
	var agents []string
	for _, agent := range slices.Concat([]string{p.Agent}, offered) {
		if agent != "" && !slices.Contains(agents, agent) && hasLendableLogin(profDir, agent) {
			agents = append(agents, agent)
		}
	}
	p.Agents = agents
	if len(agents) > 0 && p.Agent == "" {
		p.Agent = agents[0]
	}
}

// advertise is populateProfileAgents for telling peers: it does not name a configured agent that has no login.
func (s *Server) advertise(p *SharedProfileConfig) {
	s.populateProfileAgents(p)
	if s.profilesDir != "" && p.Agent != "all" && !slices.Contains(p.Agents, p.Agent) {
		p.Agent = ""
	}
}

// hasLendableLogin reports whether the profile looks signed in to agent. On macOS the Claude login can be in the
// Keychain alone; the account in the Claude config is then the sign of it that a file shows.
func hasLendableLogin(profDir, agent string) bool {
	if agent == agentClaude && profile.UsesClaudeKeychain() && !profile.IsAgentLoggedOut(profDir, agentClaude) && hasClaudeAccount(profDir) {
		return true
	}
	for rel, rule := range payloadRules {
		if rule.agent != agent || rule.signsIn == nil {
			continue
		}
		if data, err := readLendableFile(profDir, rel); err == nil && len(data) > 0 {
			return true
		}
	}
	return false
}

// hasClaudeAccount reports whether the profile names a Claude account.
func hasClaudeAccount(profDir string) bool {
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
