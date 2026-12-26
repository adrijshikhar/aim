package main

import (
	"context"
	"fmt"
	"os"

	"strings"

	"github.com/aim-cli/aim/internal/agents"
	"github.com/aim-cli/aim/internal/config"
	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/profile"
	"github.com/aim-cli/aim/internal/share"
	"github.com/aim-cli/aim/internal/telemetry"
	"github.com/aim-cli/aim/internal/tui"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type profileInputModel struct {
	textInput textinput.Model
	cancelled bool
}

func initialProfileInputModel(agent, defaultProfile string) profileInputModel {
	ti := textinput.New()
	ti.Placeholder = "profile-name"
	if defaultProfile != "" {
		ti.SetValue(defaultProfile)
	}
	ti.Focus()
	ti.CharLimit = 64
	ti.Width = 32
	if defaultProfile != "" {
		ti.Prompt = fmt.Sprintf("Enter profile name for %s (default: %s): ", agent, defaultProfile)
	} else {
		ti.Prompt = fmt.Sprintf("Enter new profile name for %s: ", agent)
	}
	ti.PromptStyle = lipgloss.NewStyle().Bold(true).Foreground(tui.AccentBlue)

	return profileInputModel{
		textInput: ti,
	}
}

func (m profileInputModel) Init() tea.Cmd {
	return textinput.Blink
}

func (m profileInputModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd

	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.Type {
		case tea.KeyEnter:
			return m, tea.Quit
		case tea.KeyCtrlC, tea.KeyEsc:
			m.cancelled = true
			return m, tea.Quit
		}
	}

	m.textInput, cmd = m.textInput.Update(msg)
	return m, cmd
}

func (m profileInputModel) View() string {
	return fmt.Sprintf("\n%s\n\n%s\n",
		m.textInput.View(),
		lipgloss.NewStyle().Foreground(tui.TextMuted).Render("(enter to confirm, esc to cancel)"),
	)
}

func promptProfileName(agent, defaultProfile string) string {
	p := tea.NewProgram(initialProfileInputModel(agent, defaultProfile))
	finalModel, err := p.Run()
	if err != nil {
		if defaultProfile != "" {
			fmt.Printf("Enter profile name for %s (default: %s): ", agent, defaultProfile)
		} else {
			fmt.Printf("Enter new profile name for %s: ", agent)
		}
		var name string
		fmt.Scanln(&name)
		name = strings.TrimSpace(name)
		if name == "" && defaultProfile != "" {
			return defaultProfile
		}
		return name
	}
	res, ok := finalModel.(profileInputModel)
	if !ok || res.cancelled {
		return ""
	}
	val := strings.TrimSpace(res.textInput.Value())
	if val == "" && defaultProfile != "" {
		return defaultProfile
	}
	return val
}

func resolveUITargetProfile(pm *profile.ProfileManager, resTarget, sessProfile, agentName, sessID string) (string, error) {
	targetProfile := resTarget
	if targetProfile == "" || targetProfile == hostProfileSentinel {
		targetProfile = sessProfile
	}
	if targetProfile == "" || targetProfile == hostProfileSentinel {
		if cfg, cfgErr := config.LoadConfig(); cfgErr == nil && cfg != nil && cfg.DefaultProfile != "" && pm != nil && pm.ProfileExists(cfg.DefaultProfile) {
			return cfg.DefaultProfile, nil
		}
		return "", fmt.Errorf("session %s originates from host (<host>); specify a target profile: aim resume %s <profile> %s", sessID, agentName, sessID)
	}
	return targetProfile, nil
}

func handleTUIOutcome(ctx context.Context, res tui.Model, reg *agents.Registry, pm *profile.ProfileManager) int {
	if ctx == nil {
		ctx = context.Background()
	}
	agent := res.SelectedAgent()
	switch res.Outcome() {
	case tui.ActionRun:
		return executeRunWithOptions(ctx, reg, pm, RunOptions{
			AgentName:   agent,
			ProfileName: res.SelectedProfile(),
		})
	case tui.ActionLogin:
		name := promptProfileName(agent, res.SelectedProfile())
		if name != "" {
			return executeLoginWithContext(ctx, reg, pm, agent, name)
		}
	case tui.ActionResumeExact:
		return handleTUIResume(ctx, res, reg, pm, false)
	case tui.ActionResumeCatalyst:
		return handleTUIResume(ctx, res, reg, pm, true)
	}
	return 0
}

func handleTUIResume(ctx context.Context, res tui.Model, reg *agents.Registry, pm *profile.ProfileManager, catalyst bool) int {
	sess := res.SelectedSession()
	if sess == nil {
		return 0
	}
	if pm == nil {
		fmt.Fprintln(os.Stderr, "Error: profile manager not initialized")
		return 1
	}
	dispID := sess.ShortID
	if dispID == "" {
		dispID = sess.ID
	}
	targetProfile, err := resolveUITargetProfile(pm, res.SelectedProfile(), sess.Profile, sess.Agent, dispID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	leaseMgr := share.NewLeaseManager(pm.ProfilesRoot())
	if leaseMgr.HasLease(targetProfile) && leaseMgr.IsLeaseExpired(targetProfile) {
		_ = leaseMgr.RevokeLease(targetProfile)
		fmt.Fprintf(os.Stderr, "Error: leased profile %q has expired or was revoked\n", targetProfile)
		return 1
	}
	if strings.Contains(targetProfile, ":") && !pm.ProfileExists(targetProfile) {
		parts := strings.SplitN(targetProfile, ":", 2)
		fmt.Fprintf(os.Stderr, "Error: leased profile %q is not installed locally; request it first with: aim share request %s %s\n", targetProfile, parts[0], parts[1])
		return 1
	}
	resumeCmd := newResumeCmd(reg, pm)
	resumeCmd.SetContext(ctx)
	extraArgs := res.SelectedArgs()
	if catalyst {
		if err := executeCatalystResume(resumeCmd, reg, pm, sess.Agent, targetProfile, sess, extraArgs); err != nil {
			fmt.Fprintf(os.Stderr, "Catalyst resume error: %v\n", err)
			return 1
		}
		return 0
	}
	mgr := getSessionManager(ctx)
	pDir, err := pm.EnsureProfile(targetProfile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error ensuring profile: %v\n", err)
		return 1
	}
	if err := executeExactResume(resumeCmd, reg, pm, mgr, sess.Agent, targetProfile, pDir, sess, res.IsForkResume(), extraArgs); err != nil {
		fmt.Fprintf(os.Stderr, "Resume error: %v\n", err)
		return 1
	}
	return 0
}

func defaultTUIRunner(ctx context.Context, reg *agents.Registry, pm *profile.ProfileManager) int {
	cfg, _ := config.LoadConfig()
	baseDir := config.BaseDir()
	if pm != nil && pm.BaseDir != "" {
		baseDir = pm.BaseDir
	}
	telClient := telemetry.NewClient(baseDir, config.CacheDir(), GetVersion(), cfg)
	telClient.Track(telemetry.EventTUIOpened, map[string]any{})
	_ = telClient.Close()

	m := tui.NewModel(reg, pm, cfg).WithVersion(GetVersion())
	p := tea.NewProgram(m)
	// Console logging would draw over the TUI; the session it launches below
	// runs after the TUI has closed and must show its warnings.
	logger.SetConsoleOutput(false)
	finalModel, err := p.Run()
	logger.SetConsoleOutput(true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "TUI error: %v\n", err)
		return 1
	}

	res, ok := finalModel.(tui.Model)
	if !ok {
		return 0
	}
	return handleTUIOutcome(ctx, res, reg, pm)
}

func defaultTUISessionsRunner(ctx context.Context, reg *agents.Registry, pm *profile.ProfileManager, initialAgent, profileFilter string, activeOnly bool) int {
	cfg, _ := config.LoadConfig()
	m := tui.NewModel(reg, pm, cfg).
		WithVersion(GetVersion()).
		WithSessionsDrawerConfig(initialAgent, profileFilter, activeOnly, true)
	p := tea.NewProgram(m)
	logger.SetConsoleOutput(false)
	finalModel, err := p.Run()
	logger.SetConsoleOutput(true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "TUI error: %v\n", err)
		return 1
	}

	res, ok := finalModel.(tui.Model)
	if !ok {
		return 0
	}
	return handleTUIOutcome(ctx, res, reg, pm)
}

func runTUIWithContext(ctx context.Context, reg *agents.Registry, pm *profile.ProfileManager) int {
	logger.Debug("[tui] Launching interactive TUI dashboard")
	if ctx != nil {
		if fn := TUIRunnerFromContext(ctx); fn != nil {
			return fn(reg, pm)
		}
	}
	code := defaultTUIRunner(ctx, reg, pm)
	logger.Debug("[tui] TUI exited with code %d", code)
	return code
}

func runTUI(reg *agents.Registry, pm *profile.ProfileManager) int {
	return runTUIWithContext(context.Background(), reg, pm)
}

func runTUISessionsWithContext(ctx context.Context, reg *agents.Registry, pm *profile.ProfileManager, initialAgent, profileFilter string, activeOnly bool) int {
	logger.Debug("[tui] Launching interactive sessions drawer")
	if pm == nil {
		pm = profile.NewProfileManager(config.BaseDir())
	}
	if ctx != nil {
		if fn := TUISessionsRunnerFromContext(ctx); fn != nil {
			return fn(reg, pm, initialAgent, profileFilter, activeOnly)
		}
	}
	code := defaultTUISessionsRunner(ctx, reg, pm, initialAgent, profileFilter, activeOnly)
	logger.Debug("[tui] Sessions drawer exited with code %d", code)
	return code
}

func runTUISessions(reg *agents.Registry, pm *profile.ProfileManager, initialAgent, profileFilter string, activeOnly bool) int {
	return runTUISessionsWithContext(context.Background(), reg, pm, initialAgent, profileFilter, activeOnly)
}
