package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type deleteModalState struct {
	active        bool
	targetProfile string
	isShared      bool
	inConfig      bool
	agents        []string
	focusedIndex  int
	err           string
}

func (m Model) IsDeleteModalActive() bool {
	return m.deleteModal.active
}

func (m Model) DeleteModalTarget() string {
	return m.deleteModal.targetProfile
}

func (m Model) DeleteModalFocusedIndex() int {
	return m.deleteModal.focusedIndex
}

func (m Model) openDeleteModal() (Model, tea.Cmd) {
	target, ok := m.selectedFilteredProfile()
	if !ok {
		return m, nil
	}
	var agentsList []string
	if m.cfg != nil {
		agentsList = m.cfg.GetProfileAgents(target)
	}
	inConfig := slices.Contains(agentsList, m.agent)
	isShared := len(agentsList) > 1 || (len(agentsList) > 0 && !inConfig)
	defaultFocus := 1
	if isShared {
		defaultFocus = 2
	}
	m.deleteModal = deleteModalState{
		active:        true,
		targetProfile: target,
		isShared:      isShared,
		inConfig:      inConfig,
		agents:        agentsList,
		focusedIndex:  defaultFocus,
	}
	return m, nil
}

func (m Model) updateDeleteModal(msg tea.KeyMsg) (Model, tea.Cmd) {
	km := m.keys.DeleteModal

	switch {
	case key.Matches(msg, km.Quit):
		m.cancelStream()
		return m, tea.Quit
	case key.Matches(msg, km.Cancel):
		m.deleteModal = deleteModalState{}
		return m, nil
	case key.Matches(msg, km.Left):
		numOpts := 2
		if m.deleteModal.isShared {
			numOpts = 3
		}
		m.deleteModal.focusedIndex = (m.deleteModal.focusedIndex - 1 + numOpts) % numOpts
		return m, nil
	case key.Matches(msg, km.Right):
		numOpts := 2
		if m.deleteModal.isShared {
			numOpts = 3
		}
		m.deleteModal.focusedIndex = (m.deleteModal.focusedIndex + 1) % numOpts
		return m, nil
	case key.Matches(msg, km.Select1):
		if m.deleteModal.isShared {
			return m.executeDeleteChoice(0)
		}
	case key.Matches(msg, km.Select2):
		if m.deleteModal.isShared {
			return m.executeDeleteChoice(1)
		}
	case key.Matches(msg, km.QuickY):
		if !m.deleteModal.isShared {
			return m.executeDeleteChoice(0)
		}
	case key.Matches(msg, km.Confirm):
		return m.executeDeleteChoice(m.deleteModal.focusedIndex)
	}
	return m, nil
}

func (m Model) executeDeleteChoice(idx int) (Model, tea.Cmd) {
	target := m.deleteModal.targetProfile
	isShared := m.deleteModal.isShared
	open := m.deleteModal
	m.deleteModal = deleteModalState{}

	var err error
	if !isShared {
		if idx == 1 {
			return m, nil
		}
		if m.pm != nil {
			err = m.pm.DeleteProfile(target, m.cfg)
		}
	} else {
		if idx == 2 {
			return m, nil
		}
		if idx == 0 {
			if m.pm != nil {
				_, err = m.pm.RemoveAgent(target, m.agent, m.cfg)
			}
		} else if idx == 1 {
			if m.pm != nil {
				err = m.pm.DeleteProfile(target, m.cfg)
			}
		}
	}
	// A refusal (e.g. a running session) keeps the modal open and says why.
	if err != nil {
		open.err = err.Error()
		m.deleteModal = open
		return m, nil
	}

	if m.cache != nil {
		if !isShared || idx == 1 {
			for _, ag := range open.agents {
				m.cache.Delete(ag, target)
			}
		}
		m.cache.Delete(m.agent, target)
	}
	if !isShared || idx == 1 {
		for _, ag := range open.agents {
			delete(m.reports, fmt.Sprintf("%s:%s", ag, target))
		}
	}
	delete(m.reports, fmt.Sprintf("%s:%s", m.agent, target))
	delete(m.reports, target)

	m = m.refreshProfiles()
	filtered := m.filteredProfiles()
	if m.cursor >= len(filtered) {
		if len(filtered) > 0 {
			m.cursor = len(filtered) - 1
		} else {
			m.cursor = 0
		}
	}

	if len(m.profiles) > 0 {
		return m, m.triggerRefreshCmd()
	}
	return m, nil
}

func (m Model) renderDeleteModal() string {
	var b strings.Builder
	pName := m.deleteModal.targetProfile

	title := ModalTitleStyle.Render("[!] Confirm Deletion: " + pName)
	b.WriteString(title + "\n\n")

	if m.deleteModal.isShared {
		agentsStr := strings.Join(m.deleteModal.agents, ", ")
		if m.deleteModal.inConfig {
			b.WriteString(lipgloss.NewStyle().Foreground(TextSecondary).Render(
				fmt.Sprintf("Profile %q is shared across: %s", pName, agentsStr),
			) + "\n")
			b.WriteString(lipgloss.NewStyle().Foreground(TextMuted).Render(
				fmt.Sprintf("Do you want to unlink '%s' or delete the entire profile?", m.agent),
			) + "\n\n")
		} else {
			b.WriteString(lipgloss.NewStyle().Foreground(TextSecondary).Render(
				fmt.Sprintf("Profile %q is configured for: %s", pName, agentsStr),
			) + "\n")
			b.WriteString(lipgloss.NewStyle().Foreground(TextMuted).Render(
				fmt.Sprintf("Detected unlinked '%s' credentials. Remove '%s' only or delete the entire profile?", m.agent, m.agent),
			) + "\n\n")
		}

		btn0Style := ModalBtnInactiveStyle
		btn1Style := ModalBtnInactiveStyle
		btn2Style := ModalBtnInactiveStyle

		if m.deleteModal.focusedIndex == 0 {
			btn0Style = ModalBtnActiveStyle
		} else if m.deleteModal.focusedIndex == 1 {
			btn1Style = ModalBtnActiveStyle
		} else if m.deleteModal.focusedIndex == 2 {
			btn2Style = ModalBtnCancelActiveStyle
		}

		btn0 := btn0Style.Render(fmt.Sprintf("[1] Remove '%s' Only", m.agent))
		btn1 := btn1Style.Render("[2] Delete Entire Profile")
		btn2 := btn2Style.Render("[Cancel]")

		b.WriteString(fmt.Sprintf("  %s    %s    %s\n\n", btn0, btn1, btn2))
		km := m.keys.DeleteModal
		b.WriteString("  " + m.help.ShortHelpView(km.ShortHelpShared()))
	} else {
		b.WriteString(lipgloss.NewStyle().Foreground(TextSecondary).Render(
			fmt.Sprintf("Are you sure you want to permanently delete profile %q?", pName),
		) + "\n")
		b.WriteString(lipgloss.NewStyle().Foreground(TextMuted).Render(
			"This will permanently delete all stored credentials and isolated state.",
		) + "\n\n")

		btn0Style := ModalBtnInactiveStyle
		btn1Style := ModalBtnInactiveStyle

		if m.deleteModal.focusedIndex == 0 {
			btn0Style = ModalBtnActiveStyle
		} else if m.deleteModal.focusedIndex == 1 {
			btn1Style = ModalBtnCancelActiveStyle
		}

		btn0 := btn0Style.Render("[ Delete Profile ]")
		btn1 := btn1Style.Render("[ Cancel ]")

		b.WriteString(fmt.Sprintf("      %s      %s\n\n", btn0, btn1))
		km := m.keys.DeleteModal
		b.WriteString("  " + m.help.ShortHelpView(km.ShortHelpSingle()))
	}

	if m.deleteModal.err != "" {
		b.WriteString("\n\n" + lipgloss.NewStyle().Foreground(StatusRed).Bold(true).Render("  ✕ "+m.deleteModal.err))
	}

	box := ModalBoxStyle.Render(b.String())
	return "\n" + box + "\n"
}
