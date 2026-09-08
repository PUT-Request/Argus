package tui

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"argus/internal/runtime"
	"argus/internal/store"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
)

type focusTarget uint8

const (
	composeFocus focusTarget = iota
	transcriptFocus
	agentsFocus
)

type tick time.Time
type snapshot struct {
	session store.Session
	agents  []store.Agent
	records []store.Record
	busy    bool
	err     error
}
type syncResult struct {
	snapshot
	sessionID           string
	revision, requestID int
}
type actionResult struct {
	id        int
	op, draft string
	err       error
	state     *snapshot
	sessions  []store.Session
}
type Model struct {
	markdown                   markdownRenderer
	engine                     *runtime.Engine
	input                      textarea.Model
	view                       viewport.Model
	helpView                   viewport.Model
	spin                       spinner.Model
	width, height              int
	session                    store.Session
	agentStates                []store.Agent
	busy                       bool
	records                    []store.Record
	recordIDs                  map[int64]bool
	cursor, discardedThrough   int64
	historyLimited             bool
	partial, reasoning         map[string]string
	streamSeq, finishedThrough map[string]int64
	showDetails                bool
	focus, previousFocus       focusTarget
	selectedAgent, filter      string
	notice, usage, activity    string
	noticeError                bool
	pending                    bool
	pendingOp                  string
	actionID                   int
	cancelAfter                bool
	operationCancel            context.CancelFunc
	syncPending                bool
	revision, syncID           int
	ticks                      int
	overlay                    string
	sessions                   []store.Session
	sessionSelection           int
}

func New(e *runtime.Engine) Model {
	input := textarea.New()
	input.Placeholder = "Describe a task, or type /help"
	input.SetHeight(2)
	input.CharLimit = 0
	input.ShowLineNumbers = false
	input.Prompt = "› "
	input.Focus()
	styles := textarea.DefaultStyles(true)
	styles.Focused.Prompt = accent
	styles.Blurred.Prompt = dim
	styles.Focused.Placeholder = muted
	styles.Blurred.Placeholder = muted
	input.SetStyles(styles)
	view := viewport.New()
	view.SoftWrap = true
	view.FillHeight = true
	helpView := viewport.New()
	helpView.SoftWrap = true
	helpView.FillHeight = true
	m := Model{engine: e, input: input, view: view, helpView: helpView, spin: spinner.New(spinner.WithSpinner(spinner.Dot), spinner.WithStyle(accent)), width: 100, height: 30, recordIDs: map[int64]bool{}, partial: map[string]string{}, reasoning: map[string]string{}}
	state := readSnapshot(e, "", 0, true)
	m.install(state)
	m.resize()
	return m
}
func readSnapshot(e *runtime.Engine, sessionID string, after int64, full bool) snapshot {
	s := e.Session()
	v := snapshot{session: s, agents: e.Agents(), busy: e.Busy()}
	if full || sessionID != s.ID {
		v.records, v.err = e.Store.Events(s.ID)
	} else {
		v.records, v.err = e.Store.EventsAfter(s.ID, after, 2000)
	}
	return v
}
func pulse() tea.Cmd {
	return tea.Tick(50*time.Millisecond, func(t time.Time) tea.Msg { return tick(t) })
}
func (m Model) Init() tea.Cmd { return tea.Batch(textarea.Blink, m.spin.Tick, pulse()) }
func (m *Model) refresh() tea.Cmd {
	if m.syncPending {
		return nil
	}
	m.syncPending = true
	m.syncID++
	revision, requestID := m.revision, m.syncID
	e, id, after := m.engine, m.session.ID, m.cursor
	return func() tea.Msg {
		return syncResult{snapshot: readSnapshot(e, id, after, false), sessionID: id, revision: revision, requestID: requestID}
	}
}
func (m *Model) install(v snapshot) {
	m.session = v.session
	m.agentStates = v.agents
	m.busy = v.busy
	m.records = nil
	m.recordIDs = map[int64]bool{}
	m.cursor = 0
	m.discardedThrough = 0
	m.historyLimited = len(v.records) >= 2000
	m.partial = map[string]string{}
	m.reasoning = map[string]string{}
	m.streamSeq = map[string]int64{}
	m.finishedThrough = map[string]int64{}
	m.filter = ""
	m.selectedAgent = ""
	m.usage = ""
	m.activity = ""
	m.notice = ""
	m.noticeError = false
	m.overlay = ""
	m.focus = composeFocus
	m.revision++
	m.syncPending = false
	for _, r := range v.records {
		m.merge(r)
		m.reconcileStream(r)
		m.cursor = max(m.cursor, r.Seq)
	}
	m.renderContent()
	m.view.GotoBottom()
	if v.err != nil {
		m.notice = "Could not load history: " + v.err.Error()
		m.noticeError = true
	}
}
func (m *Model) merge(r store.Record) {
	if r.Seq > 0 {
		if r.Seq <= m.discardedThrough || m.recordIDs[r.Seq] {
			return
		}
		m.recordIDs[r.Seq] = true
	}
	index := len(m.records)
	if r.Seq > 0 {
		index = sort.Search(len(m.records), func(i int) bool { return m.records[i].Seq == 0 || m.records[i].Seq > r.Seq })
	}
	m.records = append(m.records, store.Record{})
	copy(m.records[index+1:], m.records[index:])
	m.records[index] = r
	if len(m.records) > 2000 {
		removed := m.records[:len(m.records)-2000]
		for _, old := range removed {
			m.discardedThrough = max(m.discardedThrough, old.Seq)
			delete(m.recordIDs, old.Seq)
		}
		m.records = m.records[len(m.records)-2000:]
		m.historyLimited = true
	}
}
func (m Model) agents() []store.Agent {
	a := append([]store.Agent(nil), m.agentStates...)
	sort.Slice(a, func(i, j int) bool {
		if (a[i].Parent == "") != (a[j].Parent == "") {
			return a[i].Parent == ""
		}
		if a[i].Name != a[j].Name {
			return a[i].Name < a[j].Name
		}
		return a[i].ID < a[j].ID
	})
	return a
}
func (m *Model) resize() {
	m.width = max(1, m.width)
	m.height = max(1, m.height)
	m.input.SetWidth(max(1, m.width-6))
	m.input.SetHeight(2)
	mainWidth := m.width - 2
	if m.width >= 100 {
		mainWidth -= 31
	}
	m.view.SetWidth(max(1, mainWidth-4))
	m.view.SetHeight(max(1, m.height-13))
	m.helpView.SetWidth(max(1, m.width-6))
	m.helpView.SetHeight(max(1, m.height-13))
	m.helpView.SetContent(helpText())
	m.renderContent()
}
func (m *Model) setFocus(f focusTarget) tea.Cmd {
	m.focus = f
	if f == composeFocus && m.overlay == "" {
		return m.input.Focus()
	}
	m.input.Blur()
	return nil
}
func (m *Model) renderContent() {
	atBottom := m.view.AtBottom()
	names := map[string]string{}
	for _, a := range m.agentStates {
		names[a.ID] = a.Name
	}
	var b strings.Builder
	if m.historyLimited {
		b.WriteString(muted.Render("Showing the latest 2,000 events. Earlier history remains in SQLite.") + "\n\n")
	}
	for _, r := range m.records {
		if m.filter != "" && r.Agent != "" && r.Agent != m.filter {
			continue
		}
		if r.Text == "" {
			continue
		}
		switch r.Kind {
		case "status", "thinking", "idle", "usage":
			continue
		case "reasoning", "incomplete_reasoning", "tool_result", "summary":
			if !m.showDetails {
				continue
			}
		case "tool":
			if !m.showDetails {
				tool := strings.SplitN(clean(r.Text), " ", 2)[0]
				fmt.Fprintf(&b, "%s %s  %s\n\n", muted.Render("↳"), accent.Render(tool), muted.Render(clean(names[r.Agent])))
				continue
			}
		}
		name := names[r.Agent]
		if name == "" {
			name = "Argus"
		}
		label := r.Kind
		style := accent
		switch r.Kind {
		case "user":
			name = "You"
			label = ""
			style = bright
		case "message":
			label = ""
		case "error":
			label = "error"
			style = danger
		case "reasoning":
			label = "reasoning"
			style = muted
		case "agent_message":
			label = "team message"
		case "access_request":
			label = "access requested"
			style = warning
		case "access_approved":
			label = "access approved"
			style = accent
		case "access_denied":
			label = "access denied"
			style = warning
		case "scope_assignment":
			label = "files assigned"
		case "mode":
			name = "Mode"
			label = ""
		case "incomplete":
			label = "interrupted"
			style = warning
		}
		title := style.Bold(true).Render(clean(name))
		if label != "" {
			title += "  " + muted.Render(label)
		}
		fmt.Fprintf(&b, "%s\n%s\n\n", title, m.renderRecord(r.Kind, r.Text))
	}
	for _, a := range m.agents() {
		if m.filter != "" && m.filter != a.ID {
			continue
		}
		if s := m.partial[a.ID]; s != "" {
			fmt.Fprintf(&b, "%s  %s\n%s\n\n", accent.Bold(true).Render(clean(a.Name)), muted.Render("streaming"), m.renderMarkdown(s))
		}
		if m.showDetails && m.reasoning[a.ID] != "" {
			fmt.Fprintf(&b, "%s  reasoning\n%s\n\n", muted.Render(clean(a.Name)), m.renderMarkdown(m.reasoning[a.ID]))
		}
	}
	if b.Len() == 0 {
		if m.filter != "" {
			b.WriteString(muted.Render("No messages from this agent yet."))
		} else {
			b.WriteString(welcome(m.view.Width()))
		}
	}
	m.view.SetContent(strings.TrimRight(b.String(), "\n"))
	if atBottom {
		m.view.GotoBottom()
	}
}
func (m *Model) acceptEvent(ev runtime.Event) {
	if ev.Session != "" && ev.Session != m.session.ID {
		return
	}
	if ev.Seq > 0 && (ev.Seq <= m.discardedThrough || m.recordIDs[ev.Seq]) {
		return
	}
	switch ev.Kind {
	case "delta":
		if !m.acceptStream(ev) {
			return
		}
		m.partial[ev.Agent] += ev.Text
	case "reasoning_delta":
		if !m.acceptStream(ev) {
			return
		}
		m.reasoning[ev.Agent] += ev.Text
	case "usage":
		m.usage = ev.Text
	case "output":
		m.activity = oneLine(ev.Text)
	default:
		if ev.Kind == "thinking" {
			if ev.Seq > m.streamSeq[ev.Agent] {
				m.streamSeq[ev.Agent] = ev.Seq
				delete(m.partial, ev.Agent)
				delete(m.reasoning, ev.Agent)
			}
			m.busy = true
		}
		m.reconcileStream(store.Record{Seq: ev.Seq, Agent: ev.Agent, Kind: ev.Kind})
		if ev.Kind == "tool_result" || ev.Kind == "idle" {
			m.activity = ""
		}
		if ev.Kind == "idle" {
			m.busy = false
		}
		if ev.Kind == "error" {
			m.notice = ev.Text
			m.noticeError = true
		}
		if ev.Kind == "mode" {
			m.session.Mode = ev.Text
		}
		if ev.Kind == "mode" || ev.Kind == "thinking" || ev.Kind == "idle" {
			m.revision++
			m.syncPending = false
		}
		m.merge(store.Record{Seq: ev.Seq, Agent: ev.Agent, Kind: ev.Kind, Text: ev.Text})
	}
}
func (m *Model) acceptStream(ev runtime.Event) bool {
	if ev.StreamSeq > 0 {
		if ev.StreamSeq <= m.finishedThrough[ev.Agent] || ev.StreamSeq < m.streamSeq[ev.Agent] {
			return false
		}
		if ev.StreamSeq > m.streamSeq[ev.Agent] {
			m.streamSeq[ev.Agent] = ev.StreamSeq
			delete(m.partial, ev.Agent)
			delete(m.reasoning, ev.Agent)
		}
	}
	return true
}
func (m *Model) reconcileStream(r store.Record) {
	switch r.Kind {
	case "message", "incomplete", "reasoning", "incomplete_reasoning":
		m.finishedThrough[r.Agent] = max(m.finishedThrough[r.Agent], r.Seq)
		if r.Seq == 0 || r.Seq >= m.streamSeq[r.Agent] {
			if r.Kind == "message" || r.Kind == "incomplete" {
				delete(m.partial, r.Agent)
			} else {
				delete(m.reasoning, r.Agent)
			}
		}
	}
}
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch v := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = v.Width
		m.height = v.Height
		m.resize()
		return m, nil
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd
	case syncResult:
		if v.requestID != m.syncID || v.revision != m.revision {
			return m, nil
		}
		m.syncPending = false
		if v.sessionID != m.session.ID || v.session.ID != m.session.ID || (m.pending && (m.pendingOp == "new" || m.pendingOp == "resume")) {
			return m, nil
		}
		if v.err != nil {
			m.notice = "Could not refresh session: " + v.err.Error()
			m.noticeError = true
			return m, nil
		}
		m.session = v.session
		m.agentStates = v.agents
		m.busy = v.busy
		for _, r := range v.records {
			m.merge(r)
			m.reconcileStream(r)
			m.cursor = max(m.cursor, r.Seq)
		}
		for _, a := range v.agents {
			if a.Status != "running" && a.Status != "queued" {
				delete(m.partial, a.ID)
				delete(m.reasoning, a.ID)
			}
		}
		if !m.busy {
			m.activity = ""
		}
		m.renderContent()
		if len(v.records) == 2000 {
			return m, m.refresh()
		}
		return m, nil
	case actionResult:
		if v.err != nil && v.op == "submit" && v.draft != "" {
			draft := v.draft
			if current := m.input.Value(); current != "" {
				draft += "\n" + current
			}
			m.input.SetValue(draft)
			m.input.CursorEnd()
		}
		if v.id != m.actionID {
			return m, nil
		}
		m.pending = false
		m.pendingOp = ""
		m.operationCancel = nil
		m.revision++
		m.syncPending = false
		if v.state != nil {
			m.install(*v.state)
			if m.cancelAfter {
				m.cancelAfter = false
				return m, tea.Batch(m.input.Focus(), m.action("cancel", "", ""))
			}
			return m, tea.Batch(m.input.Focus(), m.refresh())
		}
		if m.cancelAfter {
			m.cancelAfter = false
			return m, m.action("cancel", "", "")
		}
		if v.err != nil {
			m.notice = v.err.Error()
			m.noticeError = true
			if errors.Is(v.err, context.Canceled) {
				m.notice = "Cancelled."
				m.noticeError = false
			}
			return m, nil
		}
		m.notice = ""
		m.noticeError = false
		if v.op == "sessions" {
			m.sessions = v.sessions
			m.sessionSelection = 0
			m.overlay = "sessions"
			m.input.Blur()
			return m, nil
		}
		return m, m.refresh()
	case tick:
		changed, urgent := false, false
		for i := 0; i < 500; i++ {
			select {
			case ev := <-m.engine.Events:
				if ev.Session != "" && ev.Session != m.session.ID {
					continue
				}
				m.acceptEvent(ev)
				changed = true
				if ev.Kind == "idle" {
					urgent = true
				}
			default:
				i = 500
			}
		}
		if changed {
			m.renderContent()
		}
		m.ticks++
		var cmd tea.Cmd
		if urgent || m.ticks%20 == 0 {
			cmd = m.refresh()
		}
		return m, tea.Batch(pulse(), cmd)
	case tea.KeyPressMsg:
		key := v.Keystroke()
		if key == "tab" {
			if !m.pending {
				return m, m.action("mode", "", "")
			}
			return m, nil
		}
		if key == "ctrl+c" {
			if m.pending {
				if m.pendingOp == "compact" && m.operationCancel != nil {
					m.operationCancel()
				} else if m.pendingOp != "cancel" {
					m.cancelAfter = true
				}
				m.notice = "Cancelling active work…"
				return m, nil
			}
			if m.busy {
				return m, m.action("cancel", "", "")
			}
			return m, tea.Quit
		}
		if key == "f1" {
			if m.overlay == "help" {
				m.overlay = ""
				return m, m.setFocus(m.focus)
			}
			m.overlay = "help"
			m.helpView.GotoTop()
			m.input.Blur()
			return m, nil
		}
		if key == "esc" {
			if m.overlay != "" {
				m.overlay = ""
				return m, m.setFocus(m.focus)
			}
			if m.focus == agentsFocus {
				return m, m.setFocus(m.previousFocus)
			}
			m.filter = ""
			m.notice = ""
			m.noticeError = false
			m.renderContent()
			return m, nil
		}
		if m.overlay != "" {
			return m, m.overlayKey(key)
		}
		switch key {
		case "f2":
			if !m.pending {
				return m, m.action("sessions", "", "")
			}
			return m, nil
		case "ctrl+d":
			m.showDetails = !m.showDetails
			m.renderContent()
			return m, nil
		case "ctrl+o":
			if m.focus == transcriptFocus {
				return m, m.setFocus(composeFocus)
			}
			return m, m.setFocus(transcriptFocus)
		case "ctrl+a":
			if m.focus == agentsFocus {
				return m, m.setFocus(m.previousFocus)
			}
			m.previousFocus = m.focus
			return m, m.setFocus(agentsFocus)
		case "pgup", "pgdown":
			var cmd tea.Cmd
			m.view, cmd = m.view.Update(msg)
			return m, cmd
		case "ctrl+end":
			m.view.GotoBottom()
			return m, nil
		}
		if m.focus == agentsFocus {
			return m, m.agentKey(key)
		}
		if key == "enter" {
			if m.focus == composeFocus && !m.pending {
				return m, m.submitInput()
			}
			return m, nil
		}
		if key == "alt+enter" || key == "shift+enter" {
			if m.focus == composeFocus {
				m.input.InsertString("\n")
			}
			return m, nil
		}
	}
	if m.overlay != "" || m.focus == agentsFocus {
		return m, nil
	}
	var cmd tea.Cmd
	if m.focus == transcriptFocus {
		m.view, cmd = m.view.Update(msg)
	} else {
		m.input, cmd = m.input.Update(msg)
	}
	return m, cmd
}
func (m *Model) action(op, arg, draft string) tea.Cmd {
	m.pending = true
	m.pendingOp = op
	m.actionID++
	m.revision++
	m.syncPending = false
	ctx, cancel := context.WithCancel(context.Background())
	m.operationCancel = cancel
	id, e := m.actionID, m.engine
	switch op {
	case "mode":
		m.notice = "Switching execution mode…"
	case "cancel":
		m.notice = "Cancelling active work…"
	case "compact":
		m.notice = "Generating a context summary…"
	default:
		m.notice = ""
	}
	m.noticeError = false
	return func() tea.Msg {
		defer cancel()
		v := actionResult{id: id, op: op, draft: draft}
		switch op {
		case "submit":
			v.err = e.Submit(arg)
		case "mode":
			v.err = e.SwitchMode()
		case "cancel":
			e.Cancel()
		case "compact":
			v.err = e.CompactContext(ctx)
		case "new", "resume":
			v.err = e.ChangeSession(arg)
			if v.err == nil {
				state := readSnapshot(e, "", 0, true)
				v.err = state.err
				v.state = &state
			}
		case "sessions":
			v.sessions, v.err = e.Store.Sessions(e.Session().Workspace)
		}
		return v
	}
}
func (m *Model) submitInput() tea.Cmd {
	draft := m.input.Value()
	text := strings.TrimSpace(draft)
	if text == "" {
		return nil
	}
	parts := strings.Fields(text)
	op, arg := "submit", text
	switch parts[0] {
	case "/quit":
		return tea.Quit
	case "/help":
		m.overlay = "help"
		m.input.Reset()
		m.input.Blur()
		return nil
	case "/sessions":
		op = "sessions"
	case "/new":
		op = "new"
		arg = ""
	case "/compact":
		op = "compact"
	case "/cancel":
		op = "cancel"
	case "/resume":
		if len(parts) != 2 {
			m.notice = "Usage: /resume <session-id>"
			m.noticeError = true
			return nil
		}
		op = "resume"
		arg = parts[1]
	default:
		if strings.HasPrefix(parts[0], "/") {
			m.notice = "Unknown command. Use /help for available commands."
			m.noticeError = true
			return nil
		}
	}
	m.input.Reset()
	m.view.GotoBottom()
	return m.action(op, arg, draft)
}
func (m *Model) agentKey(key string) tea.Cmd {
	agents := m.agents()
	index := 0
	for i, a := range agents {
		if a.ID == m.selectedAgent {
			index = i + 1
		}
	}
	switch key {
	case "up", "k":
		index = max(0, index-1)
	case "down", "j":
		index = min(len(agents), index+1)
	case "home":
		index = 0
	case "end":
		index = len(agents)
	case "enter":
		m.filter = m.selectedAgent
		m.renderContent()
		m.view.GotoBottom()
		return m.setFocus(m.previousFocus)
	default:
		return nil
	}
	m.selectedAgent = ""
	if index > 0 {
		m.selectedAgent = agents[index-1].ID
	}
	return nil
}
func (m *Model) overlayKey(key string) tea.Cmd {
	if m.overlay == "help" {
		switch key {
		case "down", "j":
			m.helpView.ScrollDown(1)
		case "up", "k":
			m.helpView.ScrollUp(1)
		case "pgdown", "space":
			m.helpView.PageDown()
		case "pgup":
			m.helpView.PageUp()
		case "home":
			m.helpView.GotoTop()
		case "end":
			m.helpView.GotoBottom()
		}
		return nil
	}
	if m.overlay != "sessions" {
		return nil
	}
	switch key {
	case "up", "k":
		m.sessionSelection = max(0, m.sessionSelection-1)
	case "down", "j":
		m.sessionSelection = min(max(0, len(m.sessions)-1), m.sessionSelection+1)
	case "enter":
		if len(m.sessions) > 0 && !m.pending {
			return m.action("resume", m.sessions[m.sessionSelection].ID, "")
		}
	}
	return nil
}
