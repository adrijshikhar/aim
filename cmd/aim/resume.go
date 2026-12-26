package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/aim-cli/aim/internal/agents"
	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/profile"
	"github.com/aim-cli/aim/internal/session"
	"github.com/aim-cli/aim/internal/session/catalyst"
	"github.com/aim-cli/aim/internal/share"
	"github.com/aim-cli/aim/internal/telemetry"
	"github.com/aim-cli/aim/internal/tui"
	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"
)

const hostProfileSentinel = "<host>"

func newResumeCmd(reg *agents.Registry, pm *profile.ProfileManager) *cobra.Command {
	var (
		exactFlag    bool
		catalystFlag bool
		forkFlag     bool
		forceFlag    bool
	)

	cmd := &cobra.Command{
		Use:                "resume <agent> <profile> [session-id] [flags] [-- args...]",
		Short:              "Resume an existing session under a specified profile",
		DisableFlagParsing: true,
		Long: `Resume an existing session under a specified profile.

Arguments:
  <agent>       Agent adapter (agy, codex, claude)
  <profile>     Destination profile name
  [session-id]  Full UUID or short prefix (e.g. 8 chars)

Flags:
      --exact     Resume native verbatim conversation thread (default)
  -c, --catalyst  Resume via Catalyst summary handoff with fresh context window
  -s, --summary   Alias for --catalyst
  -b, --fork      Fork session into a new conversation ID
  -f, --force     Force resume even if session is currently active in another process`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var cleanArgs []string
			for _, a := range args {
				switch a {
				case "--exact":
					exactFlag = true
				case "--catalyst", "-c", "--summary", "-s":
					catalystFlag = true
				case "--fork", "-b":
					forkFlag = true
				case "--force", "-f":
					forceFlag = true
				case "-h", "--help":
					return cmd.Help()
				default:
					cleanArgs = append(cleanArgs, a)
				}
			}

			if len(cleanArgs) < 2 {
				return fmt.Errorf("resume requires <agent> and <profile>")
			}
			agentName := cleanArgs[0]
			profileName := cleanArgs[1]

			if profileName != "" {
				if err := profile.ValidateProfileName(profileName); err != nil {
					return err
				}
			}
			if pm != nil {
				leaseMgr := share.NewLeaseManager(pm.ProfilesRoot())
				if leaseMgr.HasLease(profileName) && leaseMgr.IsLeaseExpired(profileName) {
					_ = leaseMgr.RevokeLease(profileName)
					return fmt.Errorf("leased profile %q has expired or was revoked", profileName)
				}
			}

			if reg != nil {
				if ad, err := reg.Get(agentName); err == nil {
					agentName = ad.Name()
				} else {
					return err
				}
			}

			mgr := getSessionManager(cmd.Context())
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}

			var sessionID string
			var extraArgs []string

			// If cleanArgs[1] is not an existing profile, check if it's a session ID or title
			if pm != nil && !pm.ProfileExists(profileName) {
				if matches, err := mgr.FindAllSessionsByID(ctx, agentName, profileName); err == nil && len(matches) > 0 {
					sessionID = profileName
					sort.Slice(matches, func(i, j int) bool {
						return matches[i].LastActiveAt.After(matches[j].LastActiveAt)
					})
					profileName = matches[0].Profile
					if profileName == "" && matches[0].IsHost {
						profileName = hostProfileSentinel
					}
					if len(cleanArgs) > 2 {
						if cleanArgs[2] == "--" {
							extraArgs = cleanArgs[3:]
						} else {
							extraArgs = cleanArgs[2:]
						}
					}
				}
			}

			if sessionID == "" {
				// Parse sessionID and extraArgs normally (cleanArgs[1] is profile, cleanArgs[2] is session ID or flags)
				if len(cleanArgs) > 2 {
					if cleanArgs[2] == "--" {
						extraArgs = cleanArgs[3:]
					} else if strings.HasPrefix(cleanArgs[2], "-") {
						extraArgs = cleanArgs[2:]
					} else {
						sessionID = cleanArgs[2]
						if len(cleanArgs) > 3 {
							if cleanArgs[3] == "--" {
								extraArgs = cleanArgs[4:]
							} else {
								extraArgs = cleanArgs[3:]
							}
						}
					}
				}
			}

			var sess *session.Session
			if sessionID == "" {
				if checkInteractive(cmd, cmd.InOrStdin()) {
					sessions, err := mgr.ListSessions(ctx, agentName, "", false)
					if err != nil {
						return fmt.Errorf("failed to list sessions: %w", err)
					}
					if len(sessions) == 0 {
						fmt.Fprintf(cmd.OutOrStdout(), "No sessions found for %s across profiles.\n", agentName)
						return nil
					}
					selected, err := promptSelectSession(cmd, sessions)
					if err != nil {
						return err
					}
					if selected == nil {
						fmt.Fprintln(cmd.OutOrStdout(), "Resume aborted.")
						return nil
					}
					sess = selected
					sessionID = selected.ID
				} else {
					return fmt.Errorf("missing session ID to resume (use 'aim sessions %s' to browse or run interactively)", agentName)
				}
			} else {
				var err error
				sess, err = mgr.ResolveSession(ctx, agentName, sessionID)
				if err != nil {
					return err
				}
			}

			// Active process check
			if sess.Status == session.StatusActive && !forceFlag {
				if checkInteractive(cmd, cmd.InOrStdin()) {
					fmt.Fprintf(cmd.OutOrStdout(), "Session %s (%q) is currently ACTIVE in PID %d.\nResume anyway? [y/N]: ", sess.ShortID, sess.Title, sess.PID)
					reader := bufio.NewReader(cmd.InOrStdin())
					ans, _ := reader.ReadString('\n')
					ans = strings.TrimSpace(strings.ToLower(ans))
					if ans != "y" && ans != "yes" {
						fmt.Fprintln(cmd.OutOrStdout(), "Aborted resume.")
						return nil
					}
				} else {
					return fmt.Errorf("session %s is currently ACTIVE in PID %d; use --force to resume anyway", sess.ShortID, sess.PID)
				}
			}

			if profileName == "" || profileName == hostProfileSentinel {
				if cfg, cfgErr := config.LoadConfig(); cfgErr == nil && cfg != nil && cfg.DefaultProfile != "" && pm != nil && pm.ProfileExists(cfg.DefaultProfile) {
					profileName = cfg.DefaultProfile
				} else {
					dispID := sess.ShortID
					if dispID == "" {
						dispID = sess.ID
					}
					return fmt.Errorf("session %s originates from host (<host>); specify a target profile: aim resume %s <profile> %s", dispID, agentName, dispID)
				}
			}

			if strings.Contains(profileName, ":") && pm != nil && !pm.ProfileExists(profileName) {
				parts := strings.SplitN(profileName, ":", 2)
				return fmt.Errorf("leased profile %q is not installed locally; request it first with: aim share request %s %s", profileName, parts[0], parts[1])
			}

			ok, err := confirmProfileExists(cmd, pm, profileName, fmt.Sprintf("resume %s", agentName), false)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}

			pDir, err := pm.EnsureProfile(profileName)
			if err != nil {
				return fmt.Errorf("failed to ensure destination profile %q: %w", profileName, err)
			}

			if catalystFlag {
				return executeCatalystResume(cmd, reg, pm, agentName, profileName, sess, extraArgs)
			}

			return executeExactResume(cmd, reg, pm, mgr, agentName, profileName, pDir, sess, forkFlag, extraArgs)
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			return completeAgentProfileAndSession(cmd.Context(), reg, pm, args, toComplete)
		},
	}

	cmd.Flags().BoolVar(&exactFlag, "exact", false, "Resume native verbatim conversation thread")
	cmd.Flags().BoolVarP(&catalystFlag, "catalyst", "c", false, "Resume via Catalyst summary handoff")
	cmd.Flags().BoolVarP(&catalystFlag, "summary", "s", false, "Alias for --catalyst")
	cmd.Flags().BoolVarP(&forkFlag, "fork", "b", false, "Fork session into a new conversation ID")
	cmd.Flags().BoolVarP(&forceFlag, "force", "f", false, "Force resume even if session is currently active")

	return cmd
}

func executeCatalystResume(cmd *cobra.Command, reg *agents.Registry, pm *profile.ProfileManager, agent, profileName string, sess *session.Session, extraArgs []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	if pm == nil {
		return errors.New("profile manager not initialized")
	}
	mgr := getSessionManager(ctx)
	workingDir := resolveSessionWorkingDir(ctx, mgr, sess)

	repoRoot := getGitRepoRootWithContext(ctx, workingDir)
	branch := getGitBranch(ctx, repoRoot)

	bridge := catalyst.NewBridge()
	handoffPath, err := bridge.WriteHandoffBrief(repoRoot, branch, sess)
	if err != nil {
		return fmt.Errorf("failed to write Catalyst handoff brief: %w", err)
	}

	cyanStyle := lipgloss.NewStyle().Foreground(tui.AccentCyan)
	greenStyle := lipgloss.NewStyle().Foreground(tui.StatusGreen)
	fmt.Fprintf(cmd.OutOrStdout(), "%s Catalyst handoff brief written to %s\n",
		greenStyle.Render("✔"),
		cyanStyle.Render(handoffPath),
	)

	sessID := sess.ShortID
	if sessID == "" {
		sessID = sess.ID
	}
	// Launch agent primed with Catalyst handoff resume
	launchArgs := append([]string{"handoff resume"}, extraArgs...)

	code := executeRunWithOptions(ctx, reg, pm, RunOptions{
		AgentName:   agent,
		ProfileName: profileName,
		SessionID:   sessID,
		WorkingDir:  workingDir,
		ExtraArgs:   launchArgs,
	})
	if code != 0 {
		return &ExitError{Code: code}
	}
	telemetry.CaptureAccountEvent(agent, profile.GetProfileAccountInfoForAgent(pm.ProfileDir(profileName), agent), "session_resumed", map[string]any{
		"resume_mode": "catalyst",
		"forked":      false,
	})
	return nil
}

func executeExactResume(cmd *cobra.Command, reg *agents.Registry, pm *profile.ProfileManager, mgr *session.Manager, agent, profileName, pDir string, sess *session.Session, fork bool, extraArgs []string) error {
	if mgr == nil {
		mgr = getSessionManager(cmd.Context())
	}

	resumeID := sess.ID

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	// Check if another profile has a newer or more complete version of this session
	if latest, err := findLatestSessionAcrossProfiles(ctx, mgr, agent, sess.ID); err == nil && latest != nil {
		isNewer := latest.LastActiveAt.After(sess.LastActiveAt)
		isLarger := false
		if latest.StoragePath != "" && sess.StoragePath != "" {
			if fiL, err1 := os.Stat(latest.StoragePath); err1 == nil {
				if fiS, err2 := os.Stat(sess.StoragePath); err2 == nil && fiL.Size() > fiS.Size()+1024 {
					isLarger = true
				}
			}
		}
		if (isNewer || isLarger || latest.Profile != profileName) && latest.Profile != profileName {
			if !latest.IsHost {
				fmt.Fprintf(cmd.OutOrStdout(), "%s Syncing newer session updates from profile %q into %q...\n",
					lipgloss.NewStyle().Foreground(tui.AccentCyan).Render("⚡"),
					latest.Profile,
					profileName,
				)
			}
			sess = latest
		}
	}

	// If session belongs to host or a different profile, or fork requested, hydrate into dest profile
	if sess.IsHost || sess.Profile != profileName || fork {
		prov := mgr.Provider(agent)
		if prov != nil {
			hydratedID, err := prov.Hydrate(ctx, sess, pDir, fork)
			if err != nil {
				return fmt.Errorf("failed to hydrate session into profile %q: %w", profileName, err)
			}
			resumeID = hydratedID
		}
	}

	// Sanitize provider session state if applicable (e.g. prune conflicting SQLite projections in Codex)
	if prov := mgr.Provider(agent); prov != nil {
		if sanitizable, ok := prov.(interface {
			SanitizeSession(context.Context, string, string) error
		}); ok {
			_ = sanitizable.SanitizeSession(ctx, resumeID, pDir)
		}
	}

	adapter, err := reg.Get(agent)
	if err != nil {
		return fmt.Errorf("failed to get adapter for agent %q: %w", agent, err)
	}

	var resumeArgs []string
	if resumer, ok := adapter.(agents.SessionResumer); ok {
		resumeArgs = resumer.ResumeArgs(resumeID, extraArgs)
	} else {
		resumeArgs = append([]string{resumeID}, extraArgs...)
	}

	arrowStyle := lipgloss.NewStyle().Foreground(tui.AccentBlue).Bold(true)
	cyanStyle := lipgloss.NewStyle().Foreground(tui.AccentCyan)
	boldStyle := lipgloss.NewStyle().Bold(true).Foreground(tui.TextBright)

	displayID := sess.ShortID
	forkInfo := ""
	if fork {
		displayID = session.ComputeShortID(resumeID)
		if displayID == "" {
			displayID = resumeID
		}
		if sess.ShortID != "" {
			forkInfo = fmt.Sprintf(" (forked from %s)", sess.ShortID)
		}
	}

	fmt.Fprintf(cmd.OutOrStdout(), "%s Resuming %s session %s%s under profile %q...\n",
		arrowStyle.Render("➜"),
		boldStyle.Render(agent),
		cyanStyle.Render(displayID),
		forkInfo,
		profileName,
	)

	workingDir := resolveSessionWorkingDir(ctx, mgr, sess)

	sessID := displayID
	code := executeRunWithOptions(ctx, reg, pm, RunOptions{
		AgentName:   agent,
		ProfileName: profileName,
		SessionID:   sessID,
		WorkingDir:  workingDir,
		ExtraArgs:   resumeArgs,
	})
	if code != 0 {
		return &ExitError{Code: code}
	}
	telemetry.CaptureAccountEvent(agent, profile.GetProfileAccountInfoForAgent(pDir, agent), "session_resumed", map[string]any{
		"resume_mode": "exact",
		"forked":      fork,
	})
	return nil
}

func getGitRepoRoot(dir ...string) string {
	return getGitRepoRootWithContext(context.Background(), dir...)
}

func getGitRepoRootWithContext(ctx context.Context, dir ...string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel")
	if len(dir) > 0 && dir[0] != "" {
		cmd.Dir = dir[0]
	}
	out, err := cmd.Output()
	if err == nil && len(out) > 0 {
		return strings.TrimSpace(string(out))
	}
	if len(dir) > 0 && dir[0] != "" {
		return dir[0]
	}
	cwd, err := os.Getwd()
	if err == nil {
		return cwd
	}
	return "."
}

func getGitBranch(ctx context.Context, repoRoot string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", "branch", "--show-current")
	if repoRoot != "" {
		cmd.Dir = repoRoot
	}
	out, err := cmd.Output()
	if err == nil && len(strings.TrimSpace(string(out))) > 0 {
		return strings.TrimSpace(string(out))
	}
	return "main"
}

func findLatestSessionAcrossProfiles(ctx context.Context, mgr *session.Manager, agent, sessionID string) (*session.Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if mgr == nil {
		return nil, fmt.Errorf("session manager cannot be nil")
	}
	sess, err := mgr.LatestSession(ctx, agent, sessionID)
	if err != nil {
		return nil, fmt.Errorf("failed to query sessions across profiles: %w", err)
	}
	return sess, nil
}

func resolveSessionWorkingDir(ctx context.Context, mgr *session.Manager, sess *session.Session) string {
	if sess == nil {
		return ""
	}
	var targetCwd string
	if mgr != nil {
		if resolved, err := mgr.ResolveCwd(ctx, sess); err == nil && resolved != "" {
			targetCwd = resolved
		}
	}
	if targetCwd == "" && sess.Cwd != "" {
		targetCwd = sess.Cwd
	}
	if targetCwd != "" {
		if fi, err := os.Stat(targetCwd); err == nil && fi.IsDir() {
			return targetCwd
		}
		logger.Debug("[resume] session target cwd %q does not exist or is not a directory", targetCwd)
	}
	return ""
}
