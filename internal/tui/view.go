package tui

import (
	"fmt"
	"path/filepath"
	"strings"

	"argus/internal/store"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

var (
	accent  = lipgloss.NewStyle().Foreground(lipgloss.Color("#74D7CB"))
	bright  = lipgloss.NewStyle().Bold(true)
	muted   = lipgloss.NewStyle().Foreground(lipgloss.Color("#909AAA"))
	dim     = lipgloss.NewStyle().Foreground(lipgloss.Color("#586476"))
	warning = lipgloss.NewStyle().Foreground(lipgloss.Color("#E9C46A"))
	danger  = lipgloss.NewStyle().Foreground(lipgloss.Color("#F08D94"))
)

func clean(s string) string {
	s = ansi.Strip(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r >= 32 && r != 127 && !(r >= 128 && r <= 159) && !(r >= 0x202a && r <= 0x202e) && !(r >= 0x2066 && r <= 0x2069) {
			return r
		}
		return -1
	}, s)
}
func oneLine(s string) string {
	lines := strings.Split(strings.TrimSpace(clean(s)), "\n")
	return strings.ReplaceAll(lines[len(lines)-1], "\t", "  ")
}
func clipped(s string, width int) string { return ansi.Truncate(s, max(0, width), "…") }
func line(s string, width int) string {
	s = clipped(strings.ReplaceAll(s, "\n", " "), width)
	return s + strings.Repeat(" ", max(0, width-lipgloss.Width(s)))
}
func fit(s string, width, height int) string {
	lines := strings.Split(s, "\n")
	out := make([]string, max(0, height))
	for i := range out {
		if i < len(lines) {
			out[i] = line(lines[i], width)
		} else {
			out[i] = strings.Repeat(" ", max(0, width))
		}
	}
	return strings.Join(out, "\n")
}
func welcome(width int) string {
	text := []string{"", accent.Bold(true).Render("Build something worth shipping."), "", "Describe the change you want to make.", "Your orchestrator will inspect the project, delegate", "focused tasks, and validate the result.", "", muted.Render("TRY A TASK"), "  Find the cause of a failing test", "  Implement a feature and add tests", "  Review this project for bugs", "", muted.Render("Tab changes mode · F1 opens help")}
	return ansi.Hardwrap(strings.Join(text, "\n"), max(1, width), true)
}
func panel(title, body string, width, height int, focused bool) string {
	if width < 4 || height < 4 {
		return fit(body, width, height)
	}
	color := lipgloss.Color("#394351")
	if focused {
		color = lipgloss.Color("#74D7CB")
	}
	inner := line(title, width-4) + "\n" + fit(body, width-4, height-3)
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(color).Padding(0, 1).Render(inner)
}
func modeBadge(mode string) string {
	label, color := "UNRESTRICTED", "#C4B5FD"
	if mode == "plan" {
		label = "PLAN"
		color = "#E9C46A"
	}
	if mode == "restricted" {
		label = "DIRECTORY"
		color = "#74D7CB"
	}
	return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#111722")).Background(lipgloss.Color(color)).Padding(0, 1).Render(label)
}
func (m Model) agentBody(width, height int) string {
	agents := m.agents()
	selected := 0
	for i, a := range agents {
		if a.ID == m.selectedAgent {
			selected = i + 1
		}
	}
	type item struct{ title, detail string }
	items := []item{{"All agents", fmt.Sprintf("%d participants", len(agents))}}
	for _, a := range agents {
		status := a.Status
		if status == "" {
			status = "idle"
		}
		items = append(items, item{clean(a.Name), status + " · " + clean(a.Profile)})
	}
	visible := max(1, height/3)
	start := max(0, selected-visible+1)
	if m.focus != agentsFocus {
		start = 0
	}
	end := min(len(items), start+visible)
	var lines []string
	for i := start; i < end; i++ {
		marker := "  "
		style := bright
		if i == selected && m.focus == agentsFocus {
			marker = "› "
			style = accent
		}
		lines = append(lines, clipped(style.Render(marker+items[i].title), width), clipped(muted.Render("  "+items[i].detail), width), "")
	}
	if end < len(items) && height > 0 {
		if len(lines) >= height {
			lines = lines[:height-1]
		}
		lines = append(lines, muted.Render(fmt.Sprintf("  ↓ %d more · Ctrl+A to browse", len(items)-end)))
	}
	return fit(strings.Join(lines, "\n"), width, height)
}
func (m Model) overlayBody(width, height int) string {
	if m.overlay == "help" {
		return fit(m.helpView.View(), width, height)
	}
	if len(m.sessions) == 0 {
		return fit("No saved sessions for this workspace.", width, height)
	}
	visible := max(1, height/3)
	start := max(0, m.sessionSelection-visible+1)
	var lines []string
	for i := start; i < min(len(m.sessions), start+visible); i++ {
		s := m.sessions[i]
		marker := "  "
		style := bright
		if i == m.sessionSelection {
			marker = "› "
			style = accent
		}
		title := clean(s.Title)
		if s.ID == m.session.ID {
			title += " (current)"
		}
		lines = append(lines, clipped(style.Render(marker+title), width), clipped(muted.Render("  "+s.ID+" · "+s.Mode), width), "")
	}
	return fit(strings.Join(lines, "\n"), width, height)
}
func (m Model) View() tea.View {
	if m.width < 36 || m.height < 16 {
		text := accent.Bold(true).Render("ARGUS") + "\nResize to at least 36 × 16.\nCtrl+C cancels or exits."
		v := tea.NewView(fit(text, m.width, m.height))
		v.AltScreen = true
		return v
	}
	width := m.width - 2
	bodyHeight := m.height - 10
	badge := modeBadge(m.session.Mode)
	name := accent.Bold(true).Render("ARGUS") + muted.Render(" / ") + bright.Render(clean(filepath.Base(m.session.Workspace)))
	top := line(clipped(name, max(0, width-lipgloss.Width(badge)-2)), max(0, width-lipgloss.Width(badge))) + badge
	state := "● ready"
	if m.busy || m.pending {
		state = m.spin.View() + " working"
	}
	active := 0
	var root store.Agent
	for _, a := range m.agentStates {
		if a.Parent == "" {
			root = a
		}
		if a.Parent != "" && (a.Status == "running" || a.Status == "queued") {
			active++
		}
	}
	sub := muted.Render(shortID(m.session.ID)+" · "+clean(root.Profile)) + "  " + accent.Render(state) + muted.Render(fmt.Sprintf(" · %d workers", active))
	title := bright.Render("CONVERSATION")
	filter := "all agents"
	if m.filter != "" {
		for _, a := range m.agentStates {
			if a.ID == m.filter {
				filter = clean(a.Name)
			}
		}
	}
	title += "  " + muted.Render(filter)
	if !m.view.AtBottom() {
		title += "  " + warning.Render("↑ scrolled")
	}
	var body string
	if m.overlay != "" {
		label := "HELP · ↑/↓ scroll"
		if m.overlay == "sessions" {
			label = "SESSIONS · ↑/↓ select · Enter resume"
		}
		body = panel(bright.Render(label)+"  "+muted.Render("Esc close"), m.overlayBody(width-4, bodyHeight-3), width, bodyHeight, true)
	} else if m.width >= 100 {
		mainWidth := width - 31
		body = lipgloss.JoinHorizontal(lipgloss.Top, panel(title, m.view.View(), mainWidth, bodyHeight, m.focus == transcriptFocus), " ", panel(bright.Render("AGENTS"), m.agentBody(26, bodyHeight-3), 30, bodyHeight, m.focus == agentsFocus))
	} else if m.focus == agentsFocus {
		body = panel(bright.Render("AGENTS")+"  "+muted.Render("Enter filters · Esc back"), m.agentBody(width-4, bodyHeight-3), width, bodyHeight, true)
	} else {
		body = panel(title, m.view.View(), width, bodyHeight, m.focus == transcriptFocus)
	}
	hint := "Enter send · Alt+Enter newline"
	if m.busy {
		hint = "Send a follow-up to steer the orchestrator"
	}
	if m.focus != composeFocus || m.overlay != "" {
		hint = "Ctrl+O returns to the composer"
	}
	if m.overlay != "" {
		hint = "Esc closes the panel"
	}
	input := panel(bright.Render("MESSAGE")+"  "+muted.Render(hint), m.input.View(), width, 5, m.focus == composeFocus && m.overlay == "")
	footer := muted.Render("Tab mode · Ctrl+A agents · Ctrl+D details · F1 help · F2 sessions")
	if m.usage != "" {
		footer = muted.Render(m.usage)
	}
	if m.activity != "" {
		footer = muted.Render("Shell · " + m.activity)
	}
	if m.notice != "" {
		style := muted
		if m.noticeError {
			style = danger
		}
		footer = style.Render(oneLine(m.notice))
	}
	content := top + "\n" + line(sub, width) + "\n\n" + body + "\n" + input + "\n" + line(footer, width)
	lines := strings.Split(fit(content, width, m.height), "\n")
	for i := range lines {
		lines[i] = " " + lines[i] + " "
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	return v
}
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func helpText() string {
	return strings.Join([]string{bright.Render("KEYBOARD"), "", "Enter        Send a prompt", "Alt+Enter    New line (or Shift+Enter)", "Tab          Cycle execution mode", "Ctrl+O       Conversation / composer focus", "PgUp/PgDn    Scroll conversation", "Ctrl+End     Follow latest message", "Ctrl+A       Browse agents; Enter filters", "Ctrl+D       Reasoning and tool details", "F2           Browse saved sessions", "Ctrl+C       Cancel; quit when idle", "Escape       Close panel / clear filter", "", bright.Render("COMMANDS"), "/new  /sessions  /resume ID  /compact", "/cancel  /quit  /help", "", muted.Render("Unrestricted: tools run without approval."), muted.Render("Plan: built-in reads and search only."), muted.Render("Directory: path checks; shell/MCP trusted.")}, "\n")
}
