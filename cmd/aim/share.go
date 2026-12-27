package main

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aim-cli/aim/internal/agents"
	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/presenter"
	"github.com/aim-cli/aim/internal/profile"
	"github.com/aim-cli/aim/internal/share"
	"github.com/aim-cli/aim/internal/tui"
	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"
)

func newShareCmd(reg *agents.Registry, pm *profile.ProfileManager) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "share",
		Short: "Share AIM profiles across teammates over internal VPN",
		Long:  "Share AIM profiles across teammates over internal corporate VPN (Pritunl / OpenVPN).",
	}

	cmd.AddCommand(
		newShareEnableCmd(pm),
		newShareDisableCmd(pm),
		newShareModeCmd(pm),
		newShareStatusCmd(pm),
		newShareListCmd(pm),
		newShareRequestCmd(pm),
		newShareRenewCmd(pm),
		newShareReleaseCmd(pm),
		newSharePeerCmd(pm),
		newShareServeCmd(pm),
	)
	return cmd
}

func shareBaseDir(pm *profile.ProfileManager) string {
	if pm != nil && pm.BaseDir != "" {
		return pm.BaseDir
	}
	return config.BaseDir()
}

func isFatalPollError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || share.IsPeerTrustError(err) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "not found or expired") || strings.Contains(msg, "peer returned 4")
}

func newShareModeCmd(pm *profile.ProfileManager) *cobra.Command {
	return &cobra.Command{
		Use:   "mode [off|request|auto]",
		Short: "Get or set global sharing mode",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store := share.NewStore(shareBaseDir(pm))
			defer func() { _ = store.Close() }()
			if len(args) == 0 {
				mode := store.GetEffectiveGlobalMode()
				fmt.Fprintf(cmd.OutOrStdout(), "Global sharing mode: %s\n", mode)
				return nil
			}
			target := strings.ToLower(args[0])
			if target != "off" && target != "request" && target != "auto" {
				return fmt.Errorf("invalid mode %q (must be 'off', 'request', or 'auto')", target)
			}
			if err := store.SetGlobalMode(target); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s Global sharing mode set to %s\n",
				lipgloss.NewStyle().Foreground(tui.StatusGreen).Render("✔"), target)
			return nil
		},
	}
}

func newShareEnableCmd(pm *profile.ProfileManager) *cobra.Command {
	var agent string
	var autoApprove bool
	var ttlStr string

	cmd := &cobra.Command{
		Use:   "enable <profile>",
		Short: "Enable sharing for a profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			profName := args[0]
			if err := profile.ValidateProfileName(profName); err != nil {
				return err
			}
			ttl, err := time.ParseDuration(ttlStr)
			if err != nil || ttl <= 0 {
				ttl = 4 * time.Hour
			}
			store := share.NewStore(shareBaseDir(pm))
			defer func() { _ = store.Close() }()
			enable := store.EnableProfile
			if cmd.Flags().Changed("agent") {
				enable = store.EnableProfileFor
			}
			if err := enable(profName, agent, autoApprove, ttl); err != nil {
				return err
			}
			if store.GetGlobalMode() == "off" {
				_ = store.SetGlobalMode("request")
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s Global sharing mode set to 'request' (required to share profiles)\n",
					lipgloss.NewStyle().Foreground(tui.StatusGreen).Render("✔"))
			}
			for _, p := range store.GetAllSharedProfiles() {
				switch {
				case p.Name != profName || p.Agent == "all":
				case len(p.Agents) == 0:
					agent = "all, " + p.Agent + " by default"
				default:
					agent = strings.Join(p.Agents, ",") + " only"
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s Profile %s is now shared (agent=%s, auto_approve=%v, ttl=%s)\n",
				lipgloss.NewStyle().Foreground(tui.StatusGreen).Render("✔"),
				lipgloss.NewStyle().Foreground(tui.TextBright).Render(profName),
				agent, autoApprove, ttl)
			return nil
		},
	}
	cmd.Flags().StringVarP(&agent, "agent", "a", "claude", "Share this agent alone (claude, codex, gemini, agy), or all to lift that limit; without the flag, a limit set before stays, and else every agent the profile is signed in to is shared")
	cmd.Flags().BoolVar(&autoApprove, "auto-approve", false, "Automatically approve lease requests")
	cmd.Flags().BoolVar(&autoApprove, "auto", false, "Alias for --auto-approve")
	cmd.Flags().StringVar(&ttlStr, "ttl", "4h", "Maximum lease duration")
	return cmd
}

func newShareDisableCmd(pm *profile.ProfileManager) *cobra.Command {
	return &cobra.Command{
		Use:   "disable <profile>",
		Short: "Disable sharing for a profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			profName := args[0]
			store := share.NewStore(shareBaseDir(pm))
			defer func() { _ = store.Close() }()
			if err := store.DisableProfile(profName); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s Profile %s is no longer shared\n",
				lipgloss.NewStyle().Foreground(tui.StatusYellow).Render("✔"),
				profName)
			return nil
		},
	}
}

func newShareStatusCmd(pm *profile.ProfileManager) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show sharing status and active VPN interface",
		RunE: func(cmd *cobra.Command, args []string) error {
			vpn, _ := share.DetectVPN()
			if vpn != nil && vpn.Connected {
				fmt.Fprintf(cmd.OutOrStdout(), "%s VPN: %s (%s, broadcast: %s)\n",
					lipgloss.NewStyle().Foreground(tui.StatusGreen).Render("✔"),
					vpn.InterfaceName, vpn.IP, vpn.BroadcastIP)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "%s VPN: Disconnected (Pritunl not active)\n",
					lipgloss.NewStyle().Foreground(tui.StatusYellow).Render("!"))
			}

			printOwnFingerprint(cmd.OutOrStdout(), shareBaseDir(pm))

			store := share.NewStore(shareBaseDir(pm))
			defer func() { _ = store.Close() }()
			profs := store.GetSharedProfiles()
			if len(profs) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No profiles currently shared.")
				return nil
			}
			fmt.Fprintln(cmd.OutOrStdout(), presenter.RenderSharedProfilesTable(cmd.OutOrStdout(), profs))
			return nil
		},
	}
}

func newShareListCmd(pm *profile.ProfileManager) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List saved peers and the profiles they share",
		RunE: func(cmd *cobra.Command, args []string) error {
			store := share.NewStore(shareBaseDir(pm))
			defer func() { _ = store.Close() }()
			peers := store.GetPeers()
			if len(peers) == 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No peers added yet. Use 'aim share peer add <ip-or-host>'.")
				return nil
			}
			fmt.Fprintln(cmd.OutOrStdout(), presenter.RenderPeersTable(cmd.OutOrStdout(), peers))
			return nil
		},
	}
}

func newShareRequestCmd(pm *profile.ProfileManager) *cobra.Command {
	var hours int
	var agent string

	cmd := &cobra.Command{
		Use:   "request <peer> <profile> (or <peer>:<profile> / <peer>/<profile>)",
		Short: "Request a lease for a peer's profile",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if pm == nil {
				return errors.New("profile manager not initialized")
			}
			var peer, profileName string
			if len(args) == 2 {
				peer = args[0]
				profileName = args[1]
			} else if strings.Contains(args[0], "/") {
				parts := strings.SplitN(args[0], "/", 2)
				peer, profileName = parts[0], parts[1]
			} else if strings.Contains(args[0], ":") {
				parts := strings.SplitN(args[0], ":", 2)
				peer, profileName = parts[0], parts[1]
			} else {
				return fmt.Errorf("format must be <peer> <profile>, <peer>/<profile>, or <peer>:<profile>")
			}

			if hours <= 0 || hours > 72 {
				return fmt.Errorf("requested hours must be between 1 and 72 (got %d)", hours)
			}

			store := share.NewStore(shareBaseDir(pm))
			defer func() { _ = store.Close() }()
			peers := share.PeersNow(store) // for the lookup and the connection alike
			client := share.NewClient(4319, peers)
			resp, targetHost, err := share.AskPeer(cmd.Context(), peers, peer, 5*time.Second, func(ctx context.Context, address string) (*share.LeaseResponse, error) {
				return client.RequestLease(ctx, address, profileName, agent, hours)
			})
			if err != nil {
				return fmt.Errorf("lease request failed: %w", err)
			}
			if resp.Status == "pending" {
				fmt.Fprintf(cmd.OutOrStdout(), "%s Request submitted (id: %s). Waiting for teammate approval (press Ctrl+C to cancel)...\n",
					lipgloss.NewStyle().Foreground(tui.StatusYellow).Render("⏳"),
					resp.RequestID)
				pollTicker := time.NewTicker(2 * time.Second)
				defer pollTicker.Stop()
				pollCtx, pollCancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
				defer pollCancel()

				approved := false
				for !approved {
					select {
					case <-pollCtx.Done():
						return fmt.Errorf("approval timed out after 2 minutes")
					case <-pollTicker.C:
						pResp, pErr := client.PollLease(pollCtx, targetHost, resp.RequestID)
						if pErr != nil {
							if isFatalPollError(pErr) {
								return fmt.Errorf("polling lease status failed: %w", pErr)
							}
							continue
						}
						if pResp != nil {
							if pResp.Status == "approved" {
								resp = pResp
								approved = true
								break
							} else if pResp.Status == "denied" {
								return fmt.Errorf("teammate denied lease request: %s", pResp.Message)
							}
						}
					}
				}
			} else if resp.Status != "approved" {
				fmt.Fprintf(cmd.OutOrStdout(), "%s Request status: %s (%s)\n",
					lipgloss.NewStyle().Foreground(tui.StatusYellow).Render("!"),
					resp.Status, resp.Message)
				return nil
			}

			mgr := share.NewLeaseManager(pm.ProfilesRoot())
			localName, err := mgr.InstallLease(peer, profileName, resp)
			if err != nil {
				return fmt.Errorf("failed to install credentials: %w", err)
			}

			runAgent := cmp.Or(resp.Agent, agent)
			if meta, err := mgr.GetLeaseMeta(localName); err == nil {
				runAgent = meta.RunAgent()
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s Lease granted until %s\n",
				lipgloss.NewStyle().Foreground(tui.StatusGreen).Render("✔"),
				resp.ExpiresAt.Format(time.RFC1123))
			fmt.Fprintf(cmd.OutOrStdout(), "Run natively with: %s\n",
				lipgloss.NewStyle().Foreground(tui.AccentCyan).Render(fmt.Sprintf("aim run %s %s", runAgent, share.ShellWord(localName))))
			return nil
		},
	}
	cmd.Flags().IntVar(&hours, "hours", 4, "Requested lease duration in hours")
	cmd.Flags().StringVarP(&agent, "agent", "a", "", "Agent type (default: the agent the profile is shared for)")
	return cmd
}

func newShareRenewCmd(pm *profile.ProfileManager) *cobra.Command {
	var hours int

	cmd := &cobra.Command{
		Use:   "renew <peer>:<profile> (or <profile>)",
		Short: "Renew an existing leased profile in-place",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if pm == nil {
				return errors.New("profile manager not initialized")
			}
			profArg := args[0]
			var peer, profileName string

			mgr := share.NewLeaseManager(pm.ProfilesRoot())
			meta, err := mgr.GetLeaseMeta(profArg)
			if err != nil || meta == nil {
				// Fallback: check if any directory in profiles root matches *:<profArg>
				if entries, readErr := os.ReadDir(pm.ProfilesRoot()); readErr == nil {
					for _, e := range entries {
						if e.IsDir() && (strings.HasSuffix(e.Name(), ":"+profArg) || e.Name() == profArg) {
							if m, mErr := mgr.GetLeaseMeta(e.Name()); mErr == nil && m != nil {
								meta = m
								break
							}
						}
					}
				}
			}

			if strings.Contains(profArg, "/") {
				parts := strings.SplitN(profArg, "/", 2)
				peer, profileName = parts[0], parts[1]
			} else if strings.Contains(profArg, ":") {
				lastIdx := strings.LastIndex(profArg, ":")
				peer, profileName = profArg[:lastIdx], profArg[lastIdx+1:]
			}
			if meta == nil && peer != "" && profileName != "" {
				// The user can spell the peer as it was added, but the lease is installed under a simpler name.
				meta, _ = mgr.GetLeaseMeta(share.LocalLeaseName(peer, profileName))
			}
			if meta != nil && meta.SourcePeer != "" && meta.SourceProfile != "" {
				peer, profileName = meta.SourcePeer, meta.SourceProfile
			}

			if peer == "" || profileName == "" {
				return fmt.Errorf("could not resolve lease peer for profile %q: please specify <peer>:<profile>", profArg)
			}

			if hours <= 0 || hours > 72 {
				return fmt.Errorf("requested hours must be between 1 and 72 (got %d)", hours)
			}

			store := share.NewStore(shareBaseDir(pm))
			defer func() {
				_ = store.Close()
			}()
			peers := share.PeersNow(store) // for the lookup and the connection alike
			client := share.NewClient(4319, peers)
			// The renewal asks for the agent that was lent, so that no other login comes in its place.
			lease := cmp.Or(meta, &share.LeaseMeta{SourcePeer: peer, SourceProfile: profileName})
			agent := cmp.Or(lease.Agent, lease.RunAgent(), "all")
			resp, targetHost, err := share.AskLender(cmd.Context(), peers, lease, 5*time.Second, func(ctx context.Context, address string) (*share.LeaseResponse, error) {
				return client.RequestLease(ctx, address, profileName, agent, hours)
			})
			if err != nil {
				return fmt.Errorf("renewal request failed: %w", err)
			}

			if resp.Status == "pending" {
				fmt.Fprintf(cmd.OutOrStdout(), "%s Renewal request submitted (id: %s). Waiting for teammate approval (press Ctrl+C to cancel)...\n",
					lipgloss.NewStyle().Foreground(tui.StatusYellow).Render("⏳"),
					resp.RequestID)
				pollTicker := time.NewTicker(2 * time.Second)
				defer pollTicker.Stop()
				pollCtx, pollCancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
				defer pollCancel()

				approved := false
				for !approved {
					select {
					case <-pollCtx.Done():
						return fmt.Errorf("approval timed out after 2 minutes")
					case <-pollTicker.C:
						pResp, pErr := client.PollLease(pollCtx, targetHost, resp.RequestID)
						if pErr != nil {
							if isFatalPollError(pErr) {
								return fmt.Errorf("polling lease renewal status failed: %w", pErr)
							}
							continue
						}
						if pResp != nil {
							if pResp.Status == "approved" {
								resp = pResp
								approved = true
								break
							} else if pResp.Status == "denied" {
								return fmt.Errorf("teammate denied lease renewal request: %s", pResp.Message)
							}
						}
					}
				}
			} else if resp.Status != "approved" {
				return fmt.Errorf("renewal request status: %s (%s)", resp.Status, resp.Message)
			}

			installedName, err := mgr.InstallLease(peer, profileName, resp)
			if err != nil {
				return fmt.Errorf("failed to install renewed lease: %w", err)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s Successfully renewed lease for %s (valid until %s)\n",
				lipgloss.NewStyle().Foreground(tui.StatusGreen).Render("✔"),
				installedName, resp.ExpiresAt.Format("15:04:05"))
			fmt.Fprintf(cmd.OutOrStdout(), "%s Paused sessions have been automatically unfrozen.\n",
				lipgloss.NewStyle().Foreground(tui.AccentCyan).Render("[aim]"))
			return nil
		},
	}

	cmd.Flags().IntVar(&hours, "hours", 2, "Requested renewal duration in hours")
	return cmd
}

func newShareReleaseCmd(pm *profile.ProfileManager) *cobra.Command {
	return &cobra.Command{
		Use:   "release <ephemeral-profile>",
		Short: "Release and remove a leased ephemeral profile early",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if pm == nil {
				return errors.New("profile manager not initialized")
			}
			mgr := share.NewLeaseManager(pm.ProfilesRoot())
			if err := mgr.ReleaseLease(args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s Leased profile %s released\n",
				lipgloss.NewStyle().Foreground(tui.StatusGreen).Render("✔"),
				args[0])
			mgr.WaitForNotices()
			return nil
		},
	}
}

// printKeyFingerprint shows a node key for two people to compare: the first
// contact with a peer trusts whatever key it presents.
func printKeyFingerprint(out io.Writer, label string, key ed25519.PublicKey) {
	_, _ = fmt.Fprintf(out, "  %s %s\n",
		lipgloss.NewStyle().Foreground(tui.TextMuted).Render(label),
		lipgloss.NewStyle().Foreground(tui.TextBright).Render(share.KeyFingerprint(key)))
}

// printOwnFingerprint shows this node's key, which a teammate needs to check their first contact.
func printOwnFingerprint(out io.Writer, aimDir string) {
	key, _, err := share.EnsureNodeKeypair(aimDir)
	if err != nil {
		logger.Debug("[share] no node key to show: %v", err)
		return
	}
	printKeyFingerprint(out, "Own key fingerprint:", key)
}

func printPeerFingerprint(out io.Writer, name string, key ed25519.PublicKey) {
	if share.KeyFingerprint(key) == "" {
		_, _ = fmt.Fprintf(out, "%s This peer sent no identity key, so you cannot borrow from it. Once your teammate has updated aim, run 'aim share peer add %s' again.\n",
			lipgloss.NewStyle().Foreground(tui.StatusYellow).Render("!"), share.ShellWord(name))
		return
	}
	printKeyFingerprint(out, "Peer key fingerprint:", key)
	_, _ = fmt.Fprintf(out, "  Compare it with what 'aim share status' shows on your teammate's machine.\n"+
		"  If they differ, run 'aim share peer rm %s'.\n", share.ShellWord(name))
}

func newSharePeerCmd(pm *profile.ProfileManager) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "peer",
		Short: "Manage network peers",
	}

	cmd.AddCommand(&cobra.Command{
		Use:   "add <ip-or-host>",
		Short: "Add a teammate's VPN IP or hostname",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ip := args[0]
			store := share.NewStore(shareBaseDir(pm))
			defer func() { _ = store.Close() }()
			disc := share.NewDiscovery(store, 4319)

			ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Second)
			defer cancel()

			peer, err := disc.PingPeer(ctx, ip)
			if err != nil {
				return fmt.Errorf("could not reach peer at %s: %w", ip, err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s Added peer %s (%s, profiles: %v)\n",
				lipgloss.NewStyle().Foreground(tui.StatusGreen).Render("✔"),
				peer.HostName, peer.VPNIP, peer.Profiles)
			printPeerFingerprint(cmd.OutOrStdout(), ip, peer.PublicKey)
			return nil
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List discovered and manually added peers",
		RunE: func(cmd *cobra.Command, args []string) error {
			store := share.NewStore(shareBaseDir(pm))
			defer func() { _ = store.Close() }()
			peers := store.GetPeers()
			if len(peers) == 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No peers added yet.")
				return nil
			}
			fmt.Fprintln(cmd.OutOrStdout(), presenter.RenderPeersTable(cmd.OutOrStdout(), peers))
			return nil
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:     "rm <ip-or-host>",
		Aliases: []string{"remove"},
		Short:   "Remove a teammate's peer from known peers",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store := share.NewStore(shareBaseDir(pm))
			defer func() { _ = store.Close() }()
			if err := store.DeletePeer(args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s Removed peer %s\n",
				lipgloss.NewStyle().Foreground(tui.StatusYellow).Render("✔"),
				args[0])
			return nil
		},
	})

	return cmd
}

func newShareServeCmd(pm *profile.ProfileManager) *cobra.Command {
	var port int
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the P2P sharing server listener",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if pm == nil {
				return errors.New("profile manager not initialized")
			}
			store := share.NewStore(shareBaseDir(pm))
			defer func() { _ = store.Close() }()
			host, _ := os.Hostname()
			server := share.NewServer(store, pm.ProfilesRoot(), host, port)

			addr := fmt.Sprintf("0.0.0.0:%d", port)
			var lc net.ListenConfig
			ln, err := lc.Listen(cmd.Context(), "tcp", addr)
			if err != nil {
				return fmt.Errorf("failed to bind %s: %w", addr, err)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s AIM P2P Share Server listening on %s (press Ctrl+C to stop)\n",
				lipgloss.NewStyle().Foreground(tui.StatusGreen).Render("✔"),
				addr)
			printKeyFingerprint(cmd.OutOrStdout(), "Own key fingerprint:", server.PublicKey())

			errCh := make(chan error, 1)
			go func() {
				if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
					errCh <- err
				}
			}()

			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
			defer signal.Stop(sigCh)
			select {
			case <-cmd.Context().Done():
				_ = server.Close()
				return nil
			case sig := <-sigCh:
				_ = server.Close()
				fmt.Fprintf(cmd.OutOrStdout(), "\nShare server stopped (%s).\n", sig)
				return nil
			case err := <-errCh:
				_ = server.Close()
				return fmt.Errorf("share server error: %w", err)
			}
		},
	}
	cmd.Flags().IntVarP(&port, "port", "p", 4319, "Port to listen on")
	return cmd
}
