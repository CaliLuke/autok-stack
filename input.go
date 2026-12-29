package main

import (
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func (m *model) handleKey(key string) tea.Cmd {
	if key == "q" || key == "ctrl+c" {
		return m.requestShutdown(false)
	}
	if m.shuttingDown {
		return nil
	}
	if m.showingInfo {
		if key == "i" || key == "esc" {
			m.showingInfo = false
		}
		return nil
	}
	if key == "m" {
		m.selectingText = !m.selectingText
		m.selectionView = ""
		m.lastWheelAt = time.Time{}
		if m.selectingText {
			// Keep the displayed text still while terminal-native selection is active.
			// Supervision continues through Update in the background.
			m.selectionView = m.View()
			return tea.DisableMouse
		}
		return tea.EnableMouseCellMotion
	}
	if m.selectingText {
		return nil
	}
	switch key {
	case "i":
		m.showingInfo = true
	case "o":
		if m.width <= 0 || m.height <= 0 {
			return nil
		}
		if links := m.frame().visibleLinks(); len(links) > 0 {
			m.linkError = ""
			return openLinkCmd(links[0].url)
		}
		m.linkError = "No complete HTTP(S) link visible in these logs."
	case "up", "k":
		m.selected = max(0, m.selected-1)
		m.refreshSelectedLog()
	case "down", "j":
		m.selected = min(len(m.order)-1, m.selected+1)
		m.refreshSelectedLog()
	case "g", "home":
		m.selected = 0
		m.refreshSelectedLog()
	case "G", "end":
		if len(m.order) > 0 {
			m.selected = len(m.order) - 1
		}
		m.refreshSelectedLog()
	case "s":
		if state := m.selectedState(); state != nil && !state.running {
			m.requestStart(state.config.Key)
		}
	case "r":
		state := m.selectedState()
		if state == nil || state.startPending || state.starting || state.restarting {
			break
		}
		if state.inactive {
			m.requestStart(state.config.Key)
			break
		}
		if err := m.dependenciesReady(state.config); err != nil {
			state.exitErr = err
			state.lastLogTail = err.Error()
			break
		}
		return m.restart(state)
	}
	return nil
}

const wheelStepInterval = 100 * time.Millisecond

func (m *model) handleMouse(msg tea.MouseMsg, now time.Time) tea.Cmd {
	if m.showingInfo || m.selectingText || m.shuttingDown || len(m.order) == 0 || msg.Action != tea.MouseActionPress {
		return nil
	}
	switch msg.Button {
	case tea.MouseButtonLeft:
		if msg.X < 0 || msg.X >= m.width || msg.Y < 0 || msg.Y >= m.height {
			return nil
		}
		f := m.frame()
		if index, ok := f.serviceAt(msg.X, msg.Y); ok {
			m.selected = index
			m.lastWheelAt = time.Time{}
			m.refreshSelectedLog()
			return nil
		}
		for _, link := range f.visibleLinks() {
			if msg.Y == link.y && msg.X >= link.x && msg.X < link.endX {
				m.linkError = ""
				return openLinkCmd(link.url)
			}
		}
	case tea.MouseButtonWheelUp, tea.MouseButtonWheelDown:
		// Terminals and trackpads can emit a burst for one wheel gesture.
		// Limit same-direction repeats, but let a reversal take effect immediately.
		if msg.Button == m.lastWheel && now.Sub(m.lastWheelAt) < wheelStepInterval {
			return nil
		}
		m.lastWheelAt, m.lastWheel = now, msg.Button
		delta := 1
		if msg.Button == tea.MouseButtonWheelUp {
			delta = -1
		}
		m.selected = max(0, min(len(m.order)-1, m.selected+delta))
		m.refreshSelectedLog()
	}
	return nil
}
