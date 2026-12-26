//go:build linux

package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

type linuxLauncher struct {
	lookPath func(file string) (string, error)
	getenv   func(key string) string
	startCmd func(ctx context.Context, name string, args ...string) error
}

func newPlatformLauncher() LauncherService {
	return NewLinuxLauncher(nil, nil, nil)
}

// NewLinuxLauncher creates a LauncherService configured for Linux.
func NewLinuxLauncher(
	lookPath func(file string) (string, error),
	getenv func(key string) string,
	startCmd func(ctx context.Context, name string, args ...string) error,
) LauncherService {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if startCmd == nil {
		startCmd = func(ctx context.Context, name string, args ...string) error {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			cmd := exec.Command(name, args...) //nolint:noctx // detached GUI terminal outlives the short launch timeout context
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				return err
			}
			go func() { _ = cmd.Wait() }()
			return nil
		}
	}
	return &linuxLauncher{
		lookPath: lookPath,
		getenv:   getenv,
		startCmd: startCmd,
	}
}

// AvailableTerminals probes and returns installed Linux terminal emulators in order of preference.
func (l *linuxLauncher) AvailableTerminals() []string {
	seen := make(map[string]bool)
	var available []string

	// 1. Check $TERMINAL
	if termEnv := strings.TrimSpace(l.getenv("TERMINAL")); termEnv != "" {
		if _, err := l.lookPath(termEnv); err == nil {
			available = append(available, termEnv)
			seen[termEnv] = true
		}
	}

	// 2. Check known candidates
	for _, term := range LinuxCandidateTerminals {
		if seen[term] {
			continue
		}
		if _, err := l.lookPath(term); err == nil {
			available = append(available, term)
			seen[term] = true
		}
	}

	return available
}

// LaunchTerminal launches the interactive command in the highest-priority available terminal.
func (l *linuxLauncher) LaunchTerminal(ctx context.Context, cmdStr string) error {
	cmdStr = strings.TrimSpace(cmdStr)
	if cmdStr == "" {
		return ErrEmptyCommand
	}

	terms := l.AvailableTerminals()
	if len(terms) == 0 {
		return ErrNoTerminalAvailable
	}

	var lastErr error
	for _, term := range terms {
		args := FormatLinuxArgs(term, cmdStr)
		if err := l.startCmd(ctx, args[0], args[1:]...); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}

	if lastErr != nil {
		return lastErr
	}
	return ErrNoTerminalAvailable
}

// LaunchInTerminal attempts to launch specifically in the requested terminal emulator.
func (l *linuxLauncher) LaunchInTerminal(ctx context.Context, term, cmdStr string) error {
	cmdStr = strings.TrimSpace(cmdStr)
	if cmdStr == "" {
		return ErrEmptyCommand
	}

	term = strings.TrimSpace(term)
	if term == "" || strings.EqualFold(term, "default") {
		return l.LaunchTerminal(ctx, cmdStr)
	}
	if !isAllowedLinuxTerminal(term) {
		return fmt.Errorf("terminal %q is not in allowlist", term)
	}

	bin, err := l.lookPath(term)
	if err != nil {
		return fmt.Errorf("terminal %q not found: %w", term, err)
	}

	args := FormatLinuxArgs(bin, cmdStr)
	return l.startCmd(ctx, args[0], args[1:]...)
}

func isAllowedLinuxTerminal(term string) bool {
	base := strings.ToLower(term)
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		return false
	}
	for _, allowed := range LinuxCandidateTerminals {
		if base == allowed {
			return true
		}
	}
	return false
}
