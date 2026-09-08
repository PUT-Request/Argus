package tui

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"argus/internal/config"
	"argus/internal/runtime"
	"argus/internal/store"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func testModel(t *testing.T) Model {
	t.Helper()
	root := t.TempDir()
	c := &config.Config{Models: map[string]config.Model{"local": {BaseURL: "http://127.0.0.1:1", ModelID: "test", ContextWindow: 32000, MaxOutputTokens: 1000}}}
	c.Agents.Orchestrator = "local"
	c.Agents.Worker = "local"
	c.Agents.MaxWorkers = 2
	c.Agents.MaxTurns = 10
	c.Context.Model = "local"
	c.Context.Trigger = .8
	c.Context.KeepTurns = 2
	c.Tools.OutputBytes = 4096
	c.Tools.ShellTimeout = time.Second
	s, err := store.Open(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := runtime.New(c, s, root, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close(); s.Close() })
	return New(e)
}

func key(m Model, code rune, mod tea.KeyMod) (Model, tea.Cmd) {
	next, cmd := m.Update(tea.KeyPressMsg{Code: code, Mod: mod})
	return next.(Model), cmd
}

func TestLayoutFitsTerminalWithManyAgentsAndUnicode(t *testing.T) {
	m := testModel(t)
	for i := 0; i < 40; i++ {
		m.agentStates = append(m.agentStates, store.Agent{ID: fmt.Sprintf("worker-%02d", i), Name: strings.Repeat("界worker", 8), Parent: "root", Status: "running", Profile: strings.Repeat("model", 8)})
	}
	m.records = append(m.records, store.Record{Kind: "message", Text: strings.Repeat("Long Unicode reply 界🧠 with enough prose to wrap. ", 40)})
	for _, size := range [][2]int{{1, 1}, {20, 8}, {36, 16}, {45, 24}, {80, 24}, {110, 32}, {160, 40}} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			m.width = size[0]
			m.height = size[1]
			m.resize()
			for _, focus := range []focusTarget{composeFocus, transcriptFocus, agentsFocus} {
				m.focus = focus
				m.selectedAgent = "worker-39"
				v := m.View()
				if got := lipgloss.Height(v.Content); got > size[1] {
					t.Fatalf("height %d exceeds %d", got, size[1])
				}
				for _, line := range strings.Split(v.Content, "\n") {
					if got := lipgloss.Width(line); got > size[0] {
						t.Fatalf("line width %d exceeds %d: %s", got, size[0], line)
					}
				}
				if size[0] >= 36 && size[1] >= 16 && !strings.Contains(v.Content, "MESSAGE") {
					t.Fatal("composer pushed off screen")
				}
			}
		})
	}
	if !m.view.SoftWrap {
		t.Fatal("conversation does not wrap")
	}
}
func TestFocusDoesNotEditHiddenComposer(t *testing.T) {
	for _, focus := range []focusTarget{composeFocus, transcriptFocus, agentsFocus} {
		for _, overlay := range []string{"", "help", "sessions"} {
			t.Run(fmt.Sprint(focus)+overlay, func(t *testing.T) {
				m := testModel(t)
				m.setFocus(focus)
				m.overlay = overlay
				if overlay != "" {
					m.input.Blur()
				}
				m.input.SetValue("draft")
				initial := m.input.Value()
				next, _ := m.Update(tea.PasteMsg{Content: "\n/quit\ntext"})
				m = next.(Model)
				canEdit := focus == composeFocus && overlay == ""
				if canEdit && !strings.Contains(m.input.Value(), "/quit") {
					t.Fatal("composer rejected paste")
				}
				if !canEdit && m.input.Value() != initial {
					t.Fatal("hidden composer accepted paste")
				}
				before := m.input.Value()
				m, _ = key(m, tea.KeyEnter, tea.ModAlt)
				if !canEdit && m.input.Value() != before {
					t.Fatal("hidden composer accepted Alt+Enter")
				}
				m.pending = true
				before = m.input.Value()
				var cmd tea.Cmd
				m, cmd = key(m, tea.KeyEnter, 0)
				if m.input.Value() != before || (canEdit && cmd != nil) {
					t.Fatal("pending Enter changed input or launched work")
				}
			})
		}
	}
}
func TestFailedSubmitRestoresDraftAlongsideNewInput(t *testing.T) {
	m := testModel(t)
	m.input.SetValue("original draft")
	_ = m.submitInput()
	id := m.actionID
	m.input.SetValue("new draft")
	next, _ := m.Update(actionResult{id: id, op: "submit", draft: "original draft", err: errors.New("submit failed")})
	m = next.(Model)
	if m.input.Value() != "original draft\nnew draft" || !m.noticeError {
		t.Fatalf("draft lost: %q", m.input.Value())
	}
	if m.pending {
		t.Fatal("failed action stayed pending")
	}
}

func TestPersistedEventsDeduplicateQueuedBursts(t *testing.T) {
	m := testModel(t)
	id := m.session.ID
	var records []store.Record
	for i := 1; i <= 700; i++ {
		r := store.Record{Seq: int64(i), Agent: "root", Kind: "message", Text: fmt.Sprintf("message %d", i)}
		records = append(records, r)
		m.engine.Events <- runtime.Event{Seq: r.Seq, Session: id, Agent: r.Agent, Kind: r.Kind, Text: r.Text}
	}
	// A completed run can be reloaded before the UI drains the queued notifications.
	m.install(snapshot{session: m.session, agents: m.agentStates, records: records})
	for i := 0; i < 2; i++ {
		next, _ := m.Update(tick(time.Now()))
		m = next.(Model)
	}
	if len(m.records) != 700 {
		t.Fatalf("duplicate event replay: %d records", len(m.records))
	}
	for _, r := range records {
		m.merge(r)
	}
	if len(m.records) != 700 {
		t.Fatal("duplicate snapshot")
	}
	for i := 701; i <= 2200; i++ {
		m.merge(store.Record{Seq: int64(i), Kind: "status", Text: "running"})
	}
	if len(m.records) != 2000 || !m.historyLimited {
		t.Fatal("history limit not explicit")
	}
}
func TestRefreshRestoresMissedFastCompletion(t *testing.T) {
	m := testModel(t)
	seq, err := m.engine.Store.AppendEvent(m.session.ID, "root", "message", "final answer")
	if err != nil {
		t.Fatal(err)
	}
	cmd := m.refresh()
	next, _ := m.Update(cmd())
	m = next.(Model)
	if !m.recordIDs[seq] || !strings.Contains(m.view.View(), "final answer") {
		t.Fatal("missed completion not recovered")
	}
}

func TestStreamRecoveryDoesNotEraseNewerResponse(t *testing.T) {
	m := testModel(t)
	m.acceptEvent(runtime.Event{Agent: "a", Kind: "thinking", Seq: 10, StreamSeq: 10})
	m.acceptEvent(runtime.Event{Agent: "a", Kind: "delta", StreamSeq: 10, Text: "old partial"})
	m.reconcileStream(store.Record{Agent: "a", Kind: "message", Seq: 11})
	if m.partial["a"] != "" {
		t.Fatal("dropped completion left a stale partial")
	}
	m.acceptEvent(runtime.Event{Agent: "a", Kind: "delta", StreamSeq: 12, Text: "new response"})
	m.reconcileStream(store.Record{Agent: "a", Kind: "message", Seq: 11})
	m.acceptEvent(runtime.Event{Agent: "a", Kind: "delta", StreamSeq: 10, Text: "late old fragment"})
	if m.partial["a"] != "new response" {
		t.Fatal("new stream was erased or contaminated")
	}
}
func TestCancelDuringSessionChangeKeepsSessionInSync(t *testing.T) {
	m := testModel(t)
	old := m.session.ID
	change := m.action("new", "", "")
	id := m.actionID
	m, cmd := key(m, 'c', tea.ModCtrl)
	if cmd != nil || m.actionID != id || !m.cancelAfter {
		t.Fatal("cancel invalidated pending session change")
	}
	result := change()
	next, _ := m.Update(result)
	m = next.(Model)
	if m.session.ID == old || m.session.ID != m.engine.Session().ID {
		t.Fatal("UI and engine disagree on session")
	}
}
func TestSessionIdentitySurvivesHistoryFailure(t *testing.T) {
	m := testModel(t)
	m.usage = "old usage"
	m.activity = "old activity"
	m.pending = true
	m.actionID = 1
	state := snapshot{session: store.Session{ID: "new-session", Workspace: "/new", Mode: "plan"}, err: errors.New("history unavailable")}
	next, _ := m.Update(actionResult{id: 1, op: "resume", state: &state, err: state.err})
	m = next.(Model)
	if m.session.ID != "new-session" || m.usage != "" || m.activity != "" || !m.noticeError {
		t.Fatal("failed history load retained old session state")
	}
}
func TestStaleRefreshCannotOverwriteNewMode(t *testing.T) {
	m := testModel(t)
	refresh := m.refresh()
	old := refresh()
	mode := m.action("mode", "", "")
	next, _ := m.Update(mode())
	m = next.(Model)
	m.acceptEvent(runtime.Event{Kind: "mode", Text: "plan", Seq: 99, Session: m.session.ID})
	next, _ = m.Update(old)
	m = next.(Model)
	if m.session.Mode != "plan" {
		t.Fatal("stale snapshot overwrote mode")
	}
}
func TestHelpScrollAndTerminalEscapeRemoval(t *testing.T) {
	m := testModel(t)
	m.width = 80
	m.height = 24
	m.resize()
	m.overlay = "help"
	m.input.Blur()
	m.overlayKey("end")
	if !strings.Contains(ansi.Strip(m.View().Content), "shell/MCP trusted") {
		t.Fatal("bottom of help is unreachable")
	}
	if got := clean("before\x1b]52;c;secret\aafter"); got != "beforeafter" {
		t.Fatalf("terminal escape payload displayed: %q", got)
	}
}

func TestCancelCompactionBeforeCommandStarts(t *testing.T) {
	m := testModel(t)
	cmd := m.action("compact", "", "")
	m, _ = key(m, 'c', tea.ModCtrl)
	result := cmd().(actionResult)
	if result.err == nil {
		t.Fatal("cancelled compaction started")
	}
	next, _ := m.Update(result)
	m = next.(Model)
	if m.pending || m.engine.Busy() || m.notice != "Cancelled." {
		t.Fatal("cancellation did not finish cleanly")
	}
}
func TestTabModesAndResize(t *testing.T) {
	m := testModel(t)
	for _, mode := range []string{"plan", "restricted", "unrestricted"} {
		next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
		m = next.(Model)
		if cmd == nil {
			t.Fatal("Tab did not schedule mode switch")
		}
		next, _ = m.Update(cmd())
		m = next.(Model)
		if m.engine.Session().Mode != mode {
			t.Fatalf("got %s", m.engine.Session().Mode)
		}
	}
	for _, width := range []int{45, 80, 120} {
		next, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 24})
		m = next.(Model)
		v := m.View()
		if !v.AltScreen || !strings.Contains(v.Content, "ARGUS") {
			t.Fatal("missing UI")
		}
		if m.view.Width() < 1 || m.view.Height() < 1 {
			t.Fatal("invalid viewport")
		}
	}
}
func TestStreamingDetailsAndSessionFilter(t *testing.T) {
	m := testModel(t)
	id := m.engine.Agents()[0].ID
	m.engine.Events <- runtime.Event{Agent: id, Kind: "delta", Text: "hello", Session: m.engine.Session().ID}
	m.engine.Events <- runtime.Event{Agent: id, Kind: "delta", Text: "wrong-session", Session: "old"}
	next, _ := m.Update(tick(time.Now()))
	m = next.(Model)
	if m.partial[id] != "hello" {
		t.Fatal(m.partial)
	}
	m.records = append(m.records, store.Record{Agent: id, Kind: "reasoning", Text: "detailed reasoning"})
	m.renderContent()
	if strings.Contains(m.view.View(), "detailed reasoning") {
		t.Fatal("details unexpectedly expanded")
	}
	m.showDetails = true
	m.renderContent()
	if !strings.Contains(m.view.View(), "detailed reasoning") {
		t.Fatal("details missing")
	}
	if strings.Contains(clean("hello\x1b]52;payload\a"), "\x1b") {
		t.Fatal("terminal escape not removed")
	}
}
