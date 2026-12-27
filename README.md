# aim — AI Multiplexer

`aim` is a lightweight CLI and TUI for running multiple AI coding assistants (Antigravity, Gemini, Claude Code, Codex) under fully isolated profiles with real-time quota telemetry.

Each profile gets its own sandboxed virtual home directory — separate credentials, history, and state — so you can switch between `work` and `personal` accounts seamlessly.

<p align="center">
  <img src="assets/tui-dashboard.png" alt="aim TUI Dashboard" width="850" />
</p>

```bash
aim                      # open the interactive TUI dashboard
aim run agy work         # run Antigravity under the "work" profile
aim run codex personal   # run Codex under the "personal" profile
aim usage agy            # check quota capacity and reset timers across accounts
aim doctor               # diagnose binaries, tokens, and dotfile health
```

---

## Features

- **Profile isolation** — a virtual `~` per profile with its own config, tokens, and history; dotfiles like `.gitconfig` and `.ssh` are bridged from the host ([details](wiki.md#what-is-isolated-vs-bridged)).
- **Four agents** — Antigravity (`agy`), Gemini (`gemini`), Claude Code (`claude`), and Codex (`codex`).
- **Interactive TUI** — profile list, agent tabs, fuzzy filter, live quota gauges, in-tool feedback (`F`), one-key launch.
- **Quota telemetry** — 5h and weekly limits, reset countdowns, and credits across every account.
- **Background daemon** — native OS service integration (`launchd` on macOS, `systemd` on Linux) to keep quota caches continuously refreshed every 15 minutes without memory overhead.
- **Diagnostics & crash recovery** — `aim doctor` diagnoses environment health; `aim doctor --report` generates an anonymized Markdown bundle for issue filing; panic boundaries prevent unhandled crashes.
- **In-tool feedback** — `aim feedback` or `F` in the TUI submits friction, bug reports, and suggestions directly to maintainers.
- **Sessions & handoffs** — browse history across profiles, resume verbatim, or hand off context with [Catalyst](https://github.com/adrijshikhar/catalyst).
- **Shared host MCP servers & plugins** — your normal agent config is available in every profile.

---

## Installation

**Homebrew** (macOS & Linux):
```bash
brew install --cask adrijshikhar/tap/aim     # upgrade: brew upgrade adrijshikhar/tap/aim
```

**Script** (pin a release with `AIM_VERSION=v0.10.0`):
```bash
curl -fsSL https://raw.githubusercontent.com/adrijshikhar/aim/main/install.sh | sh
```

**From source** (Go 1.27.1+), or grab an archive from [GitHub Releases](https://github.com/adrijshikhar/aim/releases/latest):
```bash
git clone https://github.com/adrijshikhar/aim.git && cd aim && make install
```

> [!TIP]
> Homebrew clears the macOS quarantine flag for you. For browser-downloaded archives, run `xattr -d com.apple.quarantine $(which aim)`.

---

## Usage

| Command | Description |
|---|---|
| `aim` | Open the interactive TUI dashboard |
| `aim run <agent> <profile> [-- args...]` | Run an agent under an isolated profile |
| `aim login <agent> <profile>` | Authenticate an account via OAuth PKCE |
| `aim list [agent]` | List profiles with inline quota badges |
| `aim usage [agent] [profile] [-r] [--json]` | Remaining quota, reset timers, and credits |
| `aim sessions [agent] [--active] [--json]` | Active and past sessions across profiles and host |
| `aim resume <agent> <profile> [id] [-- args...]` | Resume verbatim (`--exact`) or via Catalyst (`--catalyst`) |
| `aim whoami` | Active profile, agent, session, and quota |
| `aim doctor [agent] [--report]` | Check binaries, tokens, ADC status, and keychain (`--report` for sanitized Markdown bundle) |
| `aim daemon [install\|status\|uninstall]` | Manage background service for automatic 15-minute quota pre-warming |
| `aim feedback [message]` | Submit feedback, bug reports, or feature requests directly |
| `aim mv` | Move an agent account and credentials to another profile |
| `aim remove [agent] <profile>` | Delete profile credentials and state |
| `aim completion <shell>` | Shell completions (`zsh`, `bash`, `fish`) |
| `aim version` | Show the aim version |

Add `--debug` to any command for verbose tracing.

**`aim sessions`** — active and recent conversations across profiles and host:

<p align="center">
  <img src="assets/cli-sessions.png" alt="aim sessions CLI Output" width="850" />
</p>

**`aim usage`** — quota limits, capacity gauges, and reset countdowns across accounts:

<p align="center">
  <img src="assets/cli-usage.png" alt="aim usage Telemetry Table" width="850" />
</p>

### Background Daemon
Keep quota caches continuously refreshed so the TUI, `aim whoami`, `aim list`, and statusline scripts always display fresh quota instantly (<1ms):
```bash
aim daemon install      # install and start the background service (launchd on macOS, systemd on Linux)
aim daemon status       # view operational status, service label, and last run timestamp
aim daemon uninstall    # stop and remove the background service
```

### P2P Profile Sharing & Quota Pooling
Pool AI assistant quotas across teammates over an internal VPN (Pritunl / OpenVPN) or local Wi-Fi mesh. Borrowed credentials run in an isolated local virtual environment as `host:<profile_name>`:

```bash
# 1. Start the P2P sharing server listener (port 4319)
aim share serve

# 2. Expose a local profile for teammates
aim share enable work --agent claude --auto-approve --ttl 4h    # auto-approve mode
aim share enable bby --agent agy --ttl 2h                       # manual request mode
aim share enable work --agent all                               # lend every agent the profile is signed in to
aim share disable work                                          # stop sharing a profile

# 3. Connect to a teammate machine (by hostname or VPN IP) and compare key fingerprints (see below)
aim share peer add 10.8.19.251
aim share peer add teammate-mac.local

# 4. List your teammates and the profiles they share
aim share list

# 5. Borrow a profile lease from a teammate
aim share request teammate-mac.local/work --agent claude --hours 4

# 6. Run coding assistant under the isolated borrowed profile
aim run claude teammate-mac:work

# 7. Check lease status, release early, or inspect active leases
aim share status
aim share release teammate-mac:work
```

**Encrypted transport.** Between machines, credentials travel only over TLS 1.3, and only from the machine whose identity key you saved. Plain HTTP is left for connections within one machine (loopback) and for the first contact with a new teammate, which carries no credentials: `aim share peer add` asks the address who it is, saves the key it gets and refuses a different one for that peer later. Check that first contact once: it prints the peer's key fingerprint (the dashboard shows it too when you connect a teammate), and `aim share status` on your teammate's machine must show the same `SHA256:...` value as its own. Compare them in person or by phone. If they differ, or if aim later warns about a possible interception, remove the peer with `aim share peer rm` and sort it out before you add it again.

**What a lease carries.** `--agent` limits a shared profile to that one agent, whatever a teammate asks for; without it, or shared from the dashboard, a profile lends any agent it is signed in to. The limit stays until you change it with `--agent` or stop sharing the profile. Profiles shared with an older version have none. A lease holds only the login of the agent you ask for, including its refresh token, and for Claude also the account details and the onboarding state. If the profile is not signed in to that agent, the request fails. MCP servers, hooks, project paths, Codex `config.toml` and Google Cloud credentials are not lent, and the borrower's aim drops them if a lender sends them anyway.

Lender and borrower both need a version of aim newer than 0.22.3. If either side is older, no credentials are sent. A teammate you added while they ran an older version has no key saved: once both sides are updated, run `aim share peer add` for them again and compare fingerprints. Leases that you already borrowed need it too: the lease check is encrypted as well, so while the lender still runs an older version, Claude, Codex and Antigravity sessions on a lease pause about five minutes after you update. Gemini CLI has no such check, so a Gemini lease goes on until it expires.

**Auto-approve lends to the whole network.** The lender does not verify who asks: with `--auto-approve`, any device on your LAN or VPN can borrow the profile, and the name shown in a manual request is only what the requester claims. Use manual approval on networks you do not fully trust, and check with your teammate before you approve.

You can also manage network mesh policies, saved teammates, active borrower leases, and audit logs graphically via the Web Dashboard at `http://localhost:18480/network`.

### TUI

Press `?` in the dashboard for every shortcut. The essentials: `↑`/`↓` select, `Enter` launch, `Tab` switch agent, `/` filter, `s` sessions, `q` quit. Full list in the [wiki](wiki.md#4-interactive-tui-dashboard).

---

## Host servers and plugins

MCP servers and enabled plugins from your normal agent config (the host) are merged into a profile while its sessions run, and removed when the last one exits.

| Agent | MCP servers | Plugins |
|---|---|---|
| Claude | `mcpServers` in `~/.claude.json` | `enabledPlugins`, `extraKnownMarketplaces` in `~/.claude/settings.json` |
| Codex | `[mcp_servers.*]` in `~/.codex/config.toml` | `[plugins."<id>"]` in the same file |
| agy | `mcpServers` in the shared `mcp_config.json` | — (already shared) |

If a session changes a server or plugin, aim asks at exit whether to promote it to the host or keep it in the profile. Turn the merge off per profile in `~/.aim/config.json` with `"mcp_global": false` or `"plugins_global": false`.

Prompts, overrides, backups, and edge cases: see the [wiki](wiki.md#8-host-servers--plugins).

---

## Session Resumption & Catalyst Handoffs

`aim sessions` (or `s` in the TUI) lists sessions across profiles and the host.

<p align="center">
  <img src="assets/tui-sessions.png" alt="aim Sessions Explorer Drawer" width="850" />
</p>

- **Exact resume** (`Enter` / `--exact`) — reopens the session with its full history.
- **Catalyst handoff** (`c` / `--catalyst`) — distills goal, decisions, and notes into a brief (`.catalyst/handoffs/<branch>.json`) so another profile or agent continues with a fresh context window.

Thanks to **[Catalyst](https://github.com/adrijshikhar/catalyst)** for the handoff protocol.

---

## Documentation

- 📖 **[Wiki](wiki.md)** — isolation model, directory layout, config schema, TUI, host merge.
- 🩺 **[Troubleshooting](TROUBLESHOOTING.md)** — OAuth, session resumption, SQLite, macOS signing.
- 🎨 **[Design System](design.md)** — palette, tokens, Lipgloss standards.
- 🛠️ **[Contributing](CONTRIBUTING.md)** — dev setup, tests, builds, new agent adapters.

---

## Privacy & Anonymous Telemetry

To prioritize performance optimizations, agent integrations, and reliability improvements, `aim` collects lightweight, privacy-preserving anonymous usage metrics.

### What is collected
- **Sanitized command names** (`run`, `list`, `sessions`, `doctor`, `feedback`) and recognized agent names (`agy`, `claude`, `codex`, `gemini`).
- **Coarse duration buckets** (`<500ms`, `500ms-2s`, `2s-10s`, `>10s`).
- **Exit status codes** to monitor stability and failure rates.
- **Pseudonymous machine ID** generated once via random cryptographic SHA-256 hash and stored at `~/.aim/telemetry_id` with `0600` owner-only permissions. Contains no usernames, hostnames, or hardware serials.

### What is NEVER collected
- ❌ **No prompts, inputs, or code contents** — prompt contents, code snippets, and custom flags are completely stripped.
- ❌ **No profile or project names** — profile identifiers and repository names are discarded.
- ❌ **No filesystem paths or usernames** — home directory paths are sanitized to `~`.
- ❌ **No credentials or tokens** — API keys, OAuth tokens, and auth headers are automatically redacted.

### Strict Opt-Out
Telemetry is strictly opt-out and honors standard privacy conventions in order of precedence:
1. Universal standard: `export DO_NOT_TRACK=1`
2. Dedicated environment variable: `export AIM_TELEMETRY_DISABLED=1`
3. Configuration file: `"telemetry": false` in `~/.aim/config.json`

When opted out, zero bytes of telemetry are ever spooled to disk or sent over the network.

---

## License

[MIT](LICENSE)
