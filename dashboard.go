package main

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// spinnerFrames cycles through 10 dots-pattern braille glyphs.
var spinnerFrames = []rune{'⠋', '⠙', '⠹', '⠸', '⠼', '⠴', '⠦', '⠧', '⠇', '⠏'}

func spinnerGlyph(frame int) string {
	if frame < 0 {
		frame = -frame
	}
	return string(spinnerFrames[frame%len(spinnerFrames)])
}

const (
	// minDashboardWidth is the narrowest terminal that gets the bordered dashboard.
	minDashboardWidth = 60
	// minLogPanelHeight is a top border, one log line, and a bottom border.
	minLogPanelHeight = 3

	listGutter        = 2
	pidColumnWidth    = 7
	ageColumnWidth    = 8  // fits "1m 35s" / "2d 4h"
	statusColumnWidth = 10 // fits the longest chip: "⠋ starting"
)

// frame is one laid-out screen. It is the only source of screen geometry:
// View draws its lines and mouse hit testing reads its service rows, so the
// drawn list and the clickable list cannot drift apart.
type frame struct {
	lines []string
	// rows maps a screen row to the model.order index drawn on it.
	rows map[int]int
	// rowX0 and rowX1 bound the clickable cells of a service row.
	rowX0, rowX1 int
}

func (m model) View() string {
	return strings.Join(m.frame().lines, "\n")
}

// frame lays out the current screen and clips it to the terminal. Every
// section already fits its budget; the clip is the final guarantee that a
// frame never wraps or scrolls, which would corrupt Bubble Tea's line diffing
// and shift rows away from the coordinates mouse hit testing expects.
func (m model) frame() frame {
	f := m.layoutFrame()
	if m.height > 0 && len(f.lines) > m.height {
		f.lines = f.lines[:m.height]
	}
	if m.width > 0 {
		for i, line := range f.lines {
			f.lines[i] = ansi.Truncate(line, m.width, "")
		}
	}
	return f
}

// layoutFrame renders the current screen without the final clip.
func (m model) layoutFrame() frame {
	switch {
	case m.showingInfo:
		return frame{lines: strings.Split(m.renderInfoScreen(), "\n")}
	case m.selectingText && m.selectionView != "":
		return frame{lines: strings.Split(m.selectionView, "\n")}
	default:
		return m.renderDashboard()
	}
}

// renderDashboard fills the terminal exactly. When the full layout does not
// fit, it gives up the bordered hero, then the second footer line, before
// falling back to the compact view; it never lets the frame overflow.
func (m model) renderDashboard() frame {
	if m.width < minDashboardWidth {
		return m.renderCompactFallback()
	}
	width := m.width - m.styles.app.GetHorizontalFrameSize()
	selected := m.selectedState()
	list, indices := m.serviceListRows(width)
	focus := m.renderFocusLine(selected, width)
	for _, variant := range []struct{ fullHero, fullFooter bool }{{true, true}, {false, true}, {false, false}} {
		hero := m.renderHero(width, variant.fullHero)
		footer := m.renderFooter(width, variant.fullFooter)
		logHeight := m.height - lipgloss.Height(hero) - len(list) - lipgloss.Height(focus) - lipgloss.Height(footer)
		if logHeight < minLogPanelHeight {
			continue
		}
		logs := m.renderLogPanel(selected, width, logHeight)
		layout := lipgloss.JoinVertical(lipgloss.Left, hero, strings.Join(list, "\n"), focus, logs, footer)
		left := m.styles.app.GetPaddingLeft()
		f := frame{
			lines: strings.Split(m.styles.app.Render(layout), "\n"),
			rows:  make(map[int]int, len(indices)),
			rowX0: left,
			rowX1: left + width,
		}
		top := lipgloss.Height(hero) + 1 // the list header
		for i, index := range indices {
			f.rows[top+i] = index
		}
		return f
	}
	return m.renderCompactFallback()
}

// renderInfoScreen is a small, service-independent view for build and runtime
// details. It deliberately keeps a stable shape so more information can be
// added without changing the dashboard's supervision layout.
func (m model) renderInfoScreen() string {
	s := m.styles
	box := s.heroHealthy.UnsetMarginBottom()
	width := max(24, m.width-s.app.GetHorizontalFrameSize())
	inner := width - box.GetHorizontalFrameSize()
	indent := s.heroFill.Render("  ")
	content := strings.Join([]string{
		s.heroTitle.Render(truncateText(m.title+" · INFO", inner)),
		"",
		indent + s.heroMuted.Render("version") + indent + s.heroValue.Render(truncateText(version, max(1, inner-11))),
		"",
		indent + s.heroMuted.Render(truncateText("i / esc return · q quit", max(1, inner-2))),
	}, "\n")
	return s.app.Render(box.Width(width - box.GetHorizontalBorderSize()).Render(content))
}

// renderCompactFallback is the small-terminal view: plain text whose service
// list scrolls to keep the selection visible, with the log tail in the rows
// that remain. Rows may exceed the width and, below about six rows, the
// footer may exceed the height; frame's final clip handles both by design.
func (m model) renderCompactFallback() frame {
	selected := m.selectedState()
	upCount, activeCount := m.liveCounts()
	summary := fmt.Sprintf("%d/%d live", upCount, activeCount)
	if m.shuttingDown {
		summary = "shutting down"
	}
	lines := []string{m.title + "  " + summary, "resize terminal for dashboard mode"}
	var footer []string
	switch {
	case m.selectingText:
		footer = []string{textSelectionHint}
	case m.shuttingDown:
		footer = []string{m.shutdownPhase}
	default:
		footer = []string{"i info · " + m.actionHint() + " · q quit", linkHint}
		if m.linkError != "" {
			footer = append(footer, m.linkError)
		}
	}

	budget := len(m.order) + logTailLines
	if m.height > 0 {
		budget = max(1, m.height-len(lines)-len(footer))
	}
	// Keep the selected log path and one log line when there is room for them.
	shown := min(len(m.order), max(1, budget-2))
	start := max(0, min(m.selected-shown/2, len(m.order)-shown))
	nameW := 0
	for _, key := range m.order {
		if state := m.services[key]; state != nil {
			nameW = max(nameW, ansi.StringWidth(state.config.Name))
		}
	}
	nameW = min(nameW, 16)

	f := frame{rows: make(map[int]int, shown), rowX1: m.width}
	for i := start; i < start+shown; i++ {
		state := m.services[m.order[i]]
		if state == nil {
			continue
		}
		cursor := " "
		if i == m.selected {
			cursor = "▌"
		}
		row := cursor + " " + padCell(state.config.Name, nameW) + " " + padCell(compactStatus(state, m.spinnerFrame), 10) + " ports=" + strings.Join(state.config.Ports, ",")
		if state.pid > 0 {
			row += " pid=" + strconv.Itoa(state.pid)
		}
		f.rows[len(lines)] = i
		lines = append(lines, row)
	}

	if logRows := budget - shown; logRows > 0 {
		logRel := selected.config.LogFile
		if rel, err := filepath.Rel(m.rootDir, logRel); err == nil {
			logRel = rel
		}
		lines = append(lines, "selected: "+logRel)
		var tail []string
		switch {
		case selected.inactive:
			tail = []string{"Optional service. Press s to start."}
		case strings.TrimSpace(selected.lastLogTail) == "":
			tail = []string{"no log output yet"}
		default:
			tail = sanitizeLogText(selected.lastLogTail)
		}
		if keep := logRows - 1; len(tail) > keep {
			tail = tail[len(tail)-keep:]
		}
		lines = append(lines, tail...)
	}
	f.lines = append(lines, footer...)
	return f
}

// compactStatus is the plain-text form of statusChip for the compact view.
func compactStatus(state *serviceState, spinnerFrame int) string {
	switch {
	case state.stopping:
		return spinnerGlyph(spinnerFrame) + " stopping"
	case state.shutdownErr != nil:
		return "✕ failed"
	case state.keptRunning:
		return "● kept"
	case state.shutdownDone:
		return "◯ stopped"
	case state.inactive:
		return "◯ inactive"
	case state.startPending:
		return spinnerGlyph(spinnerFrame) + " waiting"
	case state.starting:
		return spinnerGlyph(spinnerFrame) + " starting"
	case state.restarting:
		return spinnerGlyph(spinnerFrame) + " restart"
	case state.running:
		return "● live"
	case state.exitErr != nil:
		return "✕ exit"
	}
	return "◯ down"
}

// liveCounts reports running services out of those not deliberately inactive.
func (m model) liveCounts() (up, active int) {
	for _, key := range m.order {
		state := m.services[key]
		if state != nil && state.inactive {
			continue
		}
		active++
		if state != nil && state.running {
			up++
		}
	}
	return up, active
}

// renderHero draws the title bar: bordered when full, otherwise a single
// tinted band. Every segment carries the bar background explicitly, because
// an inner style's reset would otherwise punch a hole in the outer one.
func (m model) renderHero(width int, full bool) string {
	s := m.styles
	upCount, activeCount := m.liveCounts()

	// Healthy: solid green pill. Degraded: alternate danger/warn each 500ms
	// (5 spinner frames) so the eye is drawn to the count without it being
	// a frenetic flash.
	badgeText := fmt.Sprintf(" %d/%d live ", upCount, activeCount)
	if activeCount == 0 {
		badgeText = " all inactive "
	}
	badgeStyle := s.badgeHealthy
	switch {
	case m.shuttingDown:
		badgeText = " shutting down "
		badgeStyle = s.badgeWarn
	case m.anyExited && (m.spinnerFrame/5)%2 == 0:
		badgeStyle = s.badgeDanger
	case m.anyExited:
		badgeStyle = s.badgeWarn
	}
	badge := badgeStyle.Render(badgeText)

	// Middle: show the currently selected service so the eye has a target.
	var middle string
	if m.shuttingDown {
		middle = s.heroValue.Render(truncateText(m.shutdownPhase, 24))
	} else if sel := m.selectedState(); sel != nil && sel.config.Name != "" {
		middle = s.heroMuted.Render("focus ") + s.heroValue.Render(sel.config.Name)
	}

	metaText := fmt.Sprintf("log cap %s", humanBytes(m.maxLogBytes))
	if m.shuttingDown {
		metaText = "compose stays up"
	}
	meta := s.heroMuted.Render(metaText)

	style := s.heroBand
	if full {
		style = s.heroHealthy
		if m.anyExited {
			style = s.heroDegraded
		}
	}
	inner := width - style.GetHorizontalFrameSize()
	gap := s.heroFill.Render("  ")
	title := s.heroTitle.Render(truncateText(m.title, max(1, inner-lipgloss.Width(badge)-2)))
	content := m.heroLine(inner, title+gap+badge, middle, meta)
	return style.Width(width - style.GetHorizontalBorderSize()).Render(content)
}

// heroLine places left, middle, and meta on one line of exactly inner cells,
// dropping meta and then middle when they do not fit with a gap on each side.
func (m model) heroLine(inner int, left, middle, meta string) string {
	fill := func(n int) string {
		return m.styles.heroFill.Render(strings.Repeat(" ", max(0, n)))
	}
	leftW, middleW, metaW := lipgloss.Width(left), lipgloss.Width(middle), lipgloss.Width(meta)
	if leftW+middleW+metaW+2 > inner {
		meta, metaW = "", 0
	}
	if middleW > 0 && leftW+middleW+2 > inner {
		middle, middleW = "", 0
	}
	left = ansi.Truncate(left, inner, "")
	leftW = lipgloss.Width(left)
	remaining := inner - leftW - middleW - metaW
	if middle == "" && meta == "" {
		return left + fill(remaining)
	}
	leftGap := remaining / 2
	return left + fill(leftGap) + middle + fill(remaining-leftGap) + meta
}

// columnWidths derives the name and ports widths shared by the header and rows.
// Ports shrink first, then names, so a row never exceeds width.
func (m model) columnWidths(width int) (nameW, portsW int) {
	nameW, portsW = len("service"), len("ports")
	for _, key := range m.order {
		state := m.services[key]
		if state == nil {
			continue
		}
		nameW = max(nameW, ansi.StringWidth(state.config.Name))
		portsW = max(portsW, ansi.StringWidth(strings.Join(state.config.Ports, ",")))
	}
	// One gutter holds the cursor; four separate the five columns.
	available := width - 5*listGutter - pidColumnWidth - ageColumnWidth - statusColumnWidth
	if nameW+portsW <= available {
		return nameW, portsW
	}
	portsW = max(len("ports"), min(portsW, available-nameW))
	nameW = max(4, available-portsW)
	return nameW, portsW
}

// serviceListRows renders the header and one row per service, each exactly
// width cells wide, and reports the model.order index of every service row.
func (m model) serviceListRows(width int) ([]string, []int) {
	s := m.styles
	nameW, portsW := m.columnWidths(width)
	gutter := strings.Repeat(" ", listGutter)
	cells := func(name, ports, pid, age string) string {
		return padCell(name, nameW) + gutter + padCell(ports, portsW) + gutter + padCell(pid, pidColumnWidth) + gutter + padCell(age, ageColumnWidth) + gutter
	}

	rows := []string{s.listHeader.Width(width).Render(gutter + cells("service", "ports", "pid", "uptime") + "status")}
	indices := make([]int, 0, len(m.order))
	for i, key := range m.order {
		state := m.services[key]
		if state == nil {
			continue
		}
		body := cells(state.config.Name, strings.Join(state.config.Ports, ","), pidLabel(state.pid), m.uptimeText(state))
		selected := i == m.selected
		var row string
		if selected {
			// The selected tint is applied per segment so chip resets do not clear it.
			row = s.selectedAccent.Render("▌ ") + s.listSelected.Render(body) + m.statusChip(state, statusColumnWidth, true)
			row = s.listSelected.Width(width).Render(row)
		} else {
			row = gutter + body + m.statusChip(state, statusColumnWidth, false)
			row += strings.Repeat(" ", max(0, width-lipgloss.Width(row)))
		}
		rows = append(rows, row)
		indices = append(indices, i)
	}
	return rows, indices
}

// serviceAt returns the service drawn under a terminal cell, excluding other panels.
func (m model) serviceAt(x, y int) (int, bool) {
	if x < 0 || x >= m.width || y < 0 || y >= m.height {
		return 0, false
	}
	f := m.frame()
	index, ok := f.rows[y]
	if !ok || x < f.rowX0 || x >= f.rowX1 {
		return 0, false
	}
	return index, true
}

const wheelStepInterval = 100 * time.Millisecond

func (m *model) handleMouse(msg tea.MouseMsg, now time.Time) {
	if m.showingInfo || m.selectingText || m.shuttingDown || len(m.order) == 0 || msg.Action != tea.MouseActionPress {
		return
	}
	switch msg.Button {
	case tea.MouseButtonLeft:
		if index, ok := m.serviceAt(msg.X, msg.Y); ok {
			m.selected = index
			m.lastWheelAt = time.Time{}
			m.refreshSelectedLog()
		}
	case tea.MouseButtonWheelUp, tea.MouseButtonWheelDown:
		// Terminals and trackpads can emit a burst for one wheel gesture.
		// Limit same-direction repeats, but let a reversal take effect immediately.
		if msg.Button == m.lastWheel && now.Sub(m.lastWheelAt) < wheelStepInterval {
			return
		}
		m.lastWheelAt, m.lastWheel = now, msg.Button
		delta := 1
		if msg.Button == tea.MouseButtonWheelUp {
			delta = -1
		}
		m.selected = max(0, min(len(m.order)-1, m.selected+delta))
		m.refreshSelectedLog()
	}
}

// statusChip renders the row status padded to width. On the selected row the
// chip and its padding carry the row tint so the highlight stays continuous.
func (m model) statusChip(state *serviceState, width int, selected bool) string {
	glyph := "◯"
	label := "down"
	style := m.styles.chipDown
	switch {
	case state.stopping:
		glyph = spinnerGlyph(m.spinnerFrame)
		label = "stopping"
		style = m.styles.chipWarn
	case state.shutdownErr != nil:
		glyph = "✕"
		label = "failed"
		style = m.styles.chipDanger
	case state.keptRunning:
		glyph = "●"
		label = "kept"
		style = m.styles.chipUp
	case state.shutdownDone:
		glyph = "◯"
		label = "stopped"
		style = m.styles.chipDown
	case state.inactive:
		label = "inactive"
	case state.startPending:
		glyph = spinnerGlyph(m.spinnerFrame)
		label = "waiting"
		style = m.styles.chipWarn
	case state.starting:
		glyph = spinnerGlyph(m.spinnerFrame)
		label = "starting"
		style = m.styles.chipWarn
	case state.restarting:
		glyph = spinnerGlyph(m.spinnerFrame)
		label = "restart"
		style = m.styles.chipWarn
	case state.running:
		glyph = "●"
		label = "live"
		style = m.styles.chipUp
	case state.exitErr != nil:
		glyph = "✕"
		label = "exit"
		style = m.styles.chipDanger
	case state.composeDown:
		glyph = "◯"
		label = "down"
		style = m.styles.chipDanger
	}
	text := truncateText(glyph+" "+label, width)
	pad := strings.Repeat(" ", max(0, width-ansi.StringWidth(text)))
	if selected {
		return style.Background(m.styles.listSelected.GetBackground()).Render(text) + m.styles.listSelected.Render(pad)
	}
	return style.Render(text) + pad
}

// renderFocusLine renders exactly one line summarizing the selected service's
// command and log file, or its last-exit message if it has one. Indented to
// match the service list's cursor gutter.
func (m model) renderFocusLine(state *serviceState, width int) string {
	return ansi.Truncate(m.focusLineContent(state, width), width, "…")
}

func (m model) focusLineContent(state *serviceState, width int) string {
	if state == nil {
		return ""
	}
	if m.shuttingDown {
		var message string
		switch {
		case state.inactive:
			message = state.config.Name + " remains inactive."
		case state.stopping:
			message = "Stopping " + state.config.Name + " gracefully…"
		case state.shutdownErr != nil:
			message = "Failed to stop " + state.config.Name + ": " + singleLine(state.shutdownErr.Error())
		case state.keptRunning:
			message = state.config.Name + " is managed by Compose and will remain running."
		case state.shutdownDone:
			message = state.config.Name + " stopped cleanly."
		default:
			message = "Waiting to stop " + state.config.Name + "…"
		}
		return "  " + message
	}

	if state.inactive {
		return "  Inactive · press s to start"
	}
	if state.startPending {
		return "  Waiting for dependencies: " + strings.Join(state.config.DependsOn, ", ")
	}
	if state.exitErr != nil {
		// Two leading spaces, two padding cells, and two spaces around the message.
		message := truncateText(singleLine(state.exitErr.Error()), max(1, width-6))
		return "  " + m.styles.statusDanger.Render(" "+message+" ")
	}

	logRel := state.config.LogFile
	if rel, err := filepath.Rel(m.rootDir, logRel); err == nil {
		logRel = rel
	}
	logPart := m.styles.muted.Render("  ·  log") + " " + logRel
	cmdPart := m.styles.muted.Render("cmd") + " "
	// Prefer the whole log path; the command absorbs the truncation.
	cmdMax := max(12, width-2-lipgloss.Width(cmdPart)-lipgloss.Width(logPart))
	return "  " + cmdPart + truncateText(singleLine(state.config.commandText()), cmdMax) + logPart
}

// renderLogPanel draws the selected log tail in a bordered box exactly
// width × height cells. Output is sanitized so terminal control sequences in
// the log cannot move the cursor or overrun the border.
func (m model) renderLogPanel(state *serviceState, width, height int) string {
	box := m.styles.logBox
	innerW := width - box.GetHorizontalFrameSize()
	innerH := height - box.GetVerticalFrameSize()
	var lines []string
	switch {
	case state.inactive:
		lines = []string{"Optional service. Press s to start it and its dependencies."}
	case strings.TrimSpace(state.lastLogTail) == "":
		lines = []string{"No output yet. Waiting for the process to write to its log file."}
	default:
		lines = sanitizeLogText(state.lastLogTail)
	}
	if len(lines) > innerH {
		lines = lines[len(lines)-innerH:]
	}
	for i := range lines {
		lines[i] = truncateText(lines[i], innerW)
	}
	return box.Width(width - box.GetHorizontalBorderSize()).Height(innerH).Render(strings.Join(lines, "\n"))
}

func (m model) actionHint() string {
	if state := m.selectedState(); state != nil && !state.running {
		if state.exitErr != nil {
			return "s retry start · r restart"
		}
		return "s start · r restart"
	}
	return "r restart"
}

// renderFooter draws key hints. The full footer wraps onto as many rows as it
// needs; the reduced one is a single row for short terminals.
func (m model) renderFooter(width int, full bool) string {
	keysText := "j/k move · i info · " + m.actionHint() + " · q quit"
	if m.shuttingDown {
		keysText = "shutting down · q again hides progress"
	}
	if m.selectingText {
		keysText = textSelectionHint
	}
	if !full {
		if m.linkError != "" && !m.shuttingDown && !m.selectingText {
			keysText = m.linkError
		}
		return m.styles.muted.Render(truncateText(keysText, width))
	}
	if !m.shuttingDown && !m.selectingText {
		keysText += "\n" + linkHint
		if m.linkError != "" {
			keysText += "\n" + truncateText(m.linkError, width)
		}
	}
	// Wrap the hints before measuring so narrow terminals reserve enough rows.
	keysText = ansi.Wrap(keysText, width, "")
	keys := m.styles.muted.Render(keysText)
	rightText := m.logDir
	if m.shuttingDown {
		rightText = "please wait"
	}
	if lipgloss.Width(keys)+lipgloss.Width(rightText)+3 > width {
		return keys
	}
	right := m.styles.muted.Render(rightText)
	gap := width - lipgloss.Width(keys) - lipgloss.Width(right)
	return lipgloss.JoinHorizontal(lipgloss.Top, keys, strings.Repeat(" ", gap)+right)
}

func (m model) uptimeText(state *serviceState) string {
	if state == nil {
		return "-"
	}
	if state.running {
		return formatDuration(time.Since(state.startedAt))
	}
	if !state.stoppedAt.IsZero() && !state.startedAt.IsZero() {
		return formatDuration(state.stoppedAt.Sub(state.startedAt))
	}
	return "-"
}

// formatDuration renders a duration compactly with a space between units:
//
//	<1m         → "12s"
//	<1h         → "3m" or "3m 12s" (skip seconds once > 5 minutes)
//	<24h        → "1h" or "1h 47m" (skip minutes once > 6 hours)
//	otherwise   → "2d" or "2d 4h"
func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		m := int(d.Minutes())
		s := int(d.Seconds()) - m*60
		if m >= 5 || s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm %ds", m, s)
	}
	if d < 24*time.Hour {
		h := int(d.Hours())
		mins := int(d.Minutes()) - h*60
		if h >= 6 || mins == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh %dm", h, mins)
	}
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) - days*24
	if hours == 0 {
		return fmt.Sprintf("%dd", days)
	}
	return fmt.Sprintf("%dd %dh", days, hours)
}

func pidLabel(pid int) string {
	if pid <= 0 {
		return "-"
	}
	return strconv.Itoa(pid)
}

// truncateText fits value into maxWidth terminal cells, measuring display
// width rather than runes so wide characters and escapes are counted correctly.
func truncateText(value string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	return ansi.Truncate(value, maxWidth, "…")
}

// padCell truncates or right-pads value to exactly width terminal cells.
func padCell(value string, width int) string {
	value = truncateText(value, width)
	return value + strings.Repeat(" ", max(0, width-ansi.StringWidth(value)))
}

func humanBytes(size int64) string {
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d B", size)
	}
	div, exp := int64(unit), 0
	for n := size / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(size)/float64(div), "KMGTPE"[exp])
}
