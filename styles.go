package main

import (
	"github.com/charmbracelet/lipgloss"
)

type palette struct {
	bg       lipgloss.Color
	panelAlt lipgloss.Color
	border   lipgloss.Color
	muted    lipgloss.Color
	text     lipgloss.Color
	accent   lipgloss.Color
	success  lipgloss.Color
	warn     lipgloss.Color
	danger   lipgloss.Color
}

type styles struct {
	app          lipgloss.Style
	heroHealthy  lipgloss.Style
	heroDegraded lipgloss.Style
	// heroBand is the borderless one-line hero used when rows are scarce.
	heroBand lipgloss.Style
	// Hero segments carry the hero background so their resets leave no gaps.
	heroTitle      lipgloss.Style
	heroValue      lipgloss.Style
	heroMuted      lipgloss.Style
	heroFill       lipgloss.Style
	listHeader     lipgloss.Style
	listSelected   lipgloss.Style
	selectedAccent lipgloss.Style
	muted          lipgloss.Style
	// Row chips: fg-colored glyph + label, no background pill.
	chipUp     lipgloss.Style
	chipWarn   lipgloss.Style
	chipDown   lipgloss.Style
	chipDanger lipgloss.Style
	// Hero badge: solid bg pill; flashes between danger/warn when degraded.
	badgeHealthy lipgloss.Style
	badgeWarn    lipgloss.Style
	badgeDanger  lipgloss.Style
	// Used for focus-line error banner and other inline-warning surfaces.
	statusDanger lipgloss.Style
	logBox       lipgloss.Style
}

func newStyles() styles {
	p := palette{
		bg:       lipgloss.Color("#0C0F14"),
		panelAlt: lipgloss.Color("#10161F"),
		border:   lipgloss.Color("#2D3A4F"),
		muted:    lipgloss.Color("#8A95A5"),
		text:     lipgloss.Color("#E7EDF7"),
		accent:   lipgloss.Color("#79E0B3"),
		success:  lipgloss.Color("#83E377"),
		warn:     lipgloss.Color("#FFB86C"),
		danger:   lipgloss.Color("#FF7A90"),
	}

	selectedBg := lipgloss.Color("#1B2638")

	heroBase := lipgloss.NewStyle().
		Background(p.panelAlt).
		Foreground(p.text).
		Border(lipgloss.RoundedBorder()).
		Padding(0, 2).
		MarginBottom(1)

	return styles{
		// The app and log panel use the terminal's own background. Tinted
		// surfaces (hero, list header, selected row) are painted segment by
		// segment, because an inner style's reset clears an outer background.
		app:          lipgloss.NewStyle().Padding(0, 1),
		heroHealthy:  heroBase.BorderForeground(p.accent),
		heroDegraded: heroBase.BorderForeground(p.danger),
		heroBand: lipgloss.NewStyle().
			Background(p.panelAlt).
			Padding(0, 1),
		heroTitle: lipgloss.NewStyle().
			Foreground(p.accent).
			Background(p.panelAlt).
			Bold(true),
		heroValue: lipgloss.NewStyle().
			Foreground(p.text).
			Background(p.panelAlt).
			Bold(true),
		heroMuted: lipgloss.NewStyle().
			Foreground(p.muted).
			Background(p.panelAlt),
		heroFill: lipgloss.NewStyle().
			Background(p.panelAlt),
		listHeader: lipgloss.NewStyle().
			Foreground(p.muted).
			Background(p.panelAlt),
		listSelected: lipgloss.NewStyle().
			Background(selectedBg).
			Foreground(p.text).
			Bold(true),
		selectedAccent: lipgloss.NewStyle().
			Foreground(p.accent).
			Background(selectedBg).
			Bold(true),
		muted: lipgloss.NewStyle().
			Foreground(p.muted),
		chipUp: lipgloss.NewStyle().
			Foreground(p.success).
			Bold(true),
		chipWarn: lipgloss.NewStyle().
			Foreground(p.warn).
			Bold(true),
		chipDown: lipgloss.NewStyle().
			Foreground(p.muted),
		chipDanger: lipgloss.NewStyle().
			Foreground(p.danger).
			Bold(true),
		badgeHealthy: lipgloss.NewStyle().
			Foreground(p.bg).
			Background(p.success).
			Bold(true).
			Padding(0, 1),
		badgeWarn: lipgloss.NewStyle().
			Foreground(p.bg).
			Background(p.warn).
			Bold(true).
			Padding(0, 1),
		badgeDanger: lipgloss.NewStyle().
			Foreground(p.text).
			Background(p.danger).
			Bold(true).
			Padding(0, 1),
		statusDanger: lipgloss.NewStyle().
			Foreground(p.text).
			Background(p.danger).
			Bold(true).
			Padding(0, 1),
		logBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(p.border).
			Padding(0, 1),
	}
}
