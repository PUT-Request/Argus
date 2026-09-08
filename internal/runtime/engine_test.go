package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"argus/internal/config"
	"argus/internal/model"
	"argus/internal/store"
	"argus/internal/tools"
)

func testEngine(t *testing.T, url string) *Engine {
	t.Helper()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	c := &config.Config{Models: map[string]config.Model{"test": {BaseURL: url, ModelID: "test-model", APIKey: "secret", ContextWindow: 128000, MaxOutputTokens: 4096}}}
	c.Agents.Orchestrator = "test"
	c.Agents.Worker = "test"
	c.Agents.MaxWorkers = 2
	c.Agents.MaxTurns = 12
	c.Context.Model = "test"
	c.Context.Trigger = .8
	c.Context.KeepTurns = 2
	c.Context.SummaryTokens = 1000
	c.Tools.ShellTimeout = 5 * time.Second
	c.Tools.OutputBytes = 10000
	c.Storage.Path = filepath.Join(root, ".argus/state.db")
	s, err := store.Open(c.Storage.Path)
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(c, s, root, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close(); s.Close() })
	return e
}

type request struct {
	Messages []model.Message `json:"messages"`
	Tools    []model.Tool    `json:"tools"`
}

func response(w http.ResponseWriter, m model.Message) {
	finish := "stop"
	if len(m.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": m, "finish_reason": finish}}})
}
func toolResponse(id, name string, args any) model.Message {
	b, _ := json.Marshal(args)
	return model.Message{Role: "assistant", Reasoning: json.RawMessage(`"reasoning to preserve"`), ToolCalls: []model.ToolCall{{ID: id, Type: "function", Function: model.Function{Name: name, Arguments: string(b)}}}}
}
func awaitIdle(t *testing.T, e *Engine) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for e.Busy() {
		select {
		case <-deadline:
			t.Fatal("engine did not become idle")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestMultiAgentDevelopmentAndResume(t *testing.T) {
	var mu sync.Mutex
	workerIDs := map[string]string{}
	seenReasoning := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		system := req.Messages[0].Text()
		isWorker := strings.Contains(system, "You are a worker.")
		for _, m := range req.Messages {
			if len(m.ToolCalls) > 0 && len(m.Reasoning) == 0 {
				t.Error("reasoning dropped from replay")
			}
			if len(m.Reasoning) > 0 {
				mu.Lock()
				seenReasoning = true
				mu.Unlock()
			}
		}
		if isWorker {
			filename := "alpha.txt"
			if strings.Contains(system, "beta.txt") {
				filename = "beta.txt"
			}
			last := req.Messages[len(req.Messages)-1]
			if last.Role != "tool" {
				response(w, toolResponse("write-"+filename, "write_file", map[string]any{"path": filename, "content": "implemented\n", "expected_sha256": "new"}))
				return
			}
			response(w, model.Text("assistant", "Implemented "+filename))
			return
		}
		toolResults := 0
		for _, m := range req.Messages {
			if m.Role == "tool" {
				toolResults++
				if toolResults <= 2 {
					mu.Lock()
					workerIDs[fmt.Sprint(toolResults)] = m.Text()
					mu.Unlock()
				}
			}
		}
		switch toolResults {
		case 0:
			response(w, toolResponse("spawn-a", "spawn_agent", map[string]any{"name": "alpha", "task": "Implement alpha.txt", "files": []string{"alpha.txt"}}))
		case 1:
			response(w, toolResponse("spawn-b", "spawn_agent", map[string]any{"name": "beta", "task": "Implement beta.txt", "files": []string{"beta.txt"}}))
		case 2:
			response(w, toolResponse("wait", "wait_agents", map[string]any{}))
		case 3:
			response(w, toolResponse("validate", "shell", map[string]any{"command": "test -f alpha.txt && test -f beta.txt && echo validated"}))
		default:
			response(w, model.Text("assistant", "Both worker changes implemented and validated."))
		}
	}))
	defer server.Close()
	e := testEngine(t, server.URL)
	if err := e.Submit("Build alpha and beta"); err != nil {
		t.Fatal(err)
	}
	awaitIdle(t, e)
	for _, name := range []string{"alpha.txt", "beta.txt"} {
		b, err := os.ReadFile(filepath.Join(e.Tools.Root, name))
		if err != nil || string(b) != "implemented\n" {
			t.Fatalf("%s: %q %v", name, b, err)
		}
	}
	a := e.snapshot(e.root)
	if a.Status != "completed" || !strings.Contains(a.Result, "validated") {
		t.Fatalf("root: %+v", a)
	}
	if len(e.Agents()) != 3 {
		t.Fatal("workers not created")
	}
	mu.Lock()
	reason := seenReasoning
	mu.Unlock()
	if !reason {
		t.Fatal("no reasoning replay observed")
	}
	session := e.Session()
	if err := e.ChangeSession(session.ID); err != nil {
		t.Fatal(err)
	}
	if len(e.Agents()) != 3 || e.snapshot(e.root).Result != a.Result {
		t.Fatal("resume lost state")
	}
}
func TestModeSwitchCancelsStreamAndDeniesWrites(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var req request
		_ = json.NewDecoder(r.Body).Decode(&req)
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"working\"}}]}\n\n")
			w.(http.Flusher).Flush()
			once.Do(func() { close(started) })
			<-r.Context().Done()
			return
		}
		for _, d := range req.Tools {
			if d.Function.Name == "shell" || d.Function.Name == "write_file" {
				t.Error("Plan advertised mutation")
			}
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "tool" {
			if !strings.Contains(last.Text(), "disabled in Plan") {
				t.Error(last.Text())
			}
			response(w, model.Text("assistant", "Read-only plan."))
			return
		}
		response(w, toolResponse("forbidden", "write_file", map[string]any{"path": "bad", "content": "bad", "expected_sha256": "new"}))
	}))
	defer server.Close()
	e := testEngine(t, server.URL)
	if err := e.Submit("Implement something"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not start")
	}
	if err := e.SwitchMode(); err != nil {
		t.Fatal(err)
	}
	awaitIdle(t, e)
	if e.Tools.Mode() != tools.Plan {
		t.Fatal(e.Tools.Mode())
	}
	if _, err := os.Stat(filepath.Join(e.Tools.Root, "bad")); !os.IsNotExist(err) {
		t.Fatal("Plan wrote file")
	}
	if err := e.ChangeSession(e.Session().ID); err != nil {
		t.Fatal(err)
	}
	if e.Tools.Mode() != tools.Plan {
		t.Fatal("mode not restored")
	}
}
func TestModelGeneratedCompactionRetainsArchive(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var req request
		_ = json.NewDecoder(r.Body).Decode(&req)
		if !strings.Contains(req.Messages[0].Text(), "Summarize") {
			t.Error("not a model summary request")
		}
		response(w, model.Text("assistant", "Goal: implement feature. Completed older work; retain tests and remaining task."))
	}))
	defer server.Close()
	e := testEngine(t, server.URL)
	for i := 0; i < 6; i++ {
		if err := e.append(e.root, model.Text("user", fmt.Sprintf("task %d", i))); err != nil {
			t.Fatal(err)
		}
		m := model.Text("assistant", strings.Repeat("completed details ", 100))
		m.Reasoning = json.RawMessage(`"original reasoning"`)
		if err := e.append(e.root, m); err != nil {
			t.Fatal(err)
		}
	}
	before, err := e.Store.Messages(e.root)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.Compact(); err != nil {
		t.Fatal(err)
	}
	after, err := e.Store.Messages(e.root)
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := json.Marshal(before)
	b2, _ := json.Marshal(after)
	if string(b1) != string(b2) {
		t.Fatal("archive was trimmed")
	}
	state := e.snapshot(e.root)
	if !strings.Contains(state.Context[1].Text(), "Goal: implement feature") || len(state.Context) >= len(before) {
		t.Fatal("summary not installed")
	}
	if string(state.Context[len(state.Context)-1].Reasoning) != `"original reasoning"` {
		t.Fatal("recent reasoning changed")
	}
	if requests.Load() == 0 {
		t.Fatal("model was not called")
	}
}
func TestCompactionFailureKeepsContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "bad request", 400) }))
	defer server.Close()
	e := testEngine(t, server.URL)
	for i := 0; i < 4; i++ {
		_ = e.append(e.root, model.Text("user", "task"))
		_ = e.append(e.root, model.Text("assistant", "done"))
	}
	before, _ := json.Marshal(e.snapshot(e.root).Context)
	if err := e.Compact(); err == nil {
		t.Fatal("expected summary error")
	}
	after, _ := json.Marshal(e.snapshot(e.root).Context)
	if string(before) != string(after) {
		t.Fatal("failure discarded context")
	}
}
func TestRepairDoesNotRepeatUncertainTools(t *testing.T) {
	e := testEngine(t, "http://unused.invalid")
	m := toolResponse("interrupted", "shell", map[string]any{"command": "touch dangerous"})
	if err := e.append(e.root, m); err != nil {
		t.Fatal(err)
	}
	id := e.root + ":interrupted"
	if err := e.Store.StartTool(store.ToolRun{ID: id, Session: e.Session().ID, Agent: e.root, Name: "shell"}); err != nil {
		t.Fatal(err)
	}
	session := e.Session().ID
	// Model crash recovery directly, before graceful stop has a chance to repair.
	if err := e.Store.Recover(session); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	err := e.repair(e.agents[e.root])
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	a := e.snapshot(e.root)
	last := a.Context[len(a.Context)-1]
	if last.Role != "tool" || last.ToolCallID != "interrupted" || !strings.Contains(last.Text(), "UNCERTAIN") {
		t.Fatal(last)
	}
	if _, err := os.Stat(filepath.Join(e.Tools.Root, "dangerous")); !os.IsNotExist(err) {
		t.Fatal("tool was replayed")
	}
}
func TestDependencyValidationAndWorkerFollowup(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { response(w, model.Text("assistant", "worker complete")) }))
	defer server.Close()
	e := testEngine(t, server.URL)
	if _, err := e.coordinate(context.Background(), "spawn_agent", `{"name":"bad","task":"x","depends_on":["future"]}`); err == nil {
		t.Fatal("future dependency allowed")
	}
	id, err := e.coordinate(context.Background(), "spawn_agent", `{"name":"ok","task":"inspect","files":[]}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.waitWorkers(context.Background(), []string{id}); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]string{"id": id, "message": "review again"})
	if _, err = e.coordinate(context.Background(), "message_agent", string(args)); err != nil {
		t.Fatal(err)
	}
	if _, err = e.waitWorkers(context.Background(), []string{id}); err != nil {
		t.Fatal(err)
	}
	a := e.snapshot(id)
	if a.Turns != 2 {
		t.Fatalf("worker did not restart: %d", a.Turns)
	}
}

func TestOversizedActiveChainIsNeverTrimmed(t *testing.T) {
	e := testEngine(t, "http://unused.invalid")
	p := e.Config.Models["test"]
	p.ContextWindow = 10000
	p.MaxOutputTokens = 1000
	e.Config.Models["test"] = p
	_ = e.append(e.root, model.Text("user", "current task"))
	_ = e.append(e.root, toolResponse("active", "read_file", map[string]string{"path": "large"}))
	reply := model.Text("tool", strings.Repeat("x", 12000))
	reply.ToolCallID = "active"
	_ = e.append(e.root, reply)
	before, _ := json.Marshal(e.snapshot(e.root).Context)
	if err := e.compact(context.Background(), e.root, e.Tools.Definitions(), false); err == nil {
		t.Fatal("oversized active chain accepted")
	}
	after, _ := json.Marshal(e.snapshot(e.root).Context)
	if string(before) != string(after) {
		t.Fatal("active chain trimmed")
	}
}
func TestProgressiveSummaries(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		response(w, model.Text("assistant", "Cumulative summary preserves progress."))
	}))
	defer server.Close()
	e := testEngine(t, server.URL)
	p := e.Config.Models["test"]
	p.ContextWindow = 6500
	p.MaxOutputTokens = 1000
	e.Config.Models["summary"] = p
	e.Config.Context.Model = "summary"
	for i := 0; i < 8; i++ {
		_ = e.append(e.root, model.Text("user", fmt.Sprintf("Task %d", i)))
		_ = e.append(e.root, model.Text("assistant", strings.Repeat("details ", 250)))
	}
	if err := e.Compact(); err != nil {
		t.Fatal(err)
	}
	if calls.Load() < 2 {
		t.Fatal("oversized archive was not progressively summarized")
	}
}
func TestDuplicateToolIDDoesNotRepeatEffects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response(w, toolResponse("same-id", "shell", map[string]string{"command": "printf x >> marker"}))
	}))
	defer server.Close()
	e := testEngine(t, server.URL)
	if err := e.Submit("execute"); err != nil {
		t.Fatal(err)
	}
	awaitIdle(t, e)
	b, err := os.ReadFile(filepath.Join(e.Tools.Root, "marker"))
	if err != nil || string(b) != "x" {
		t.Fatalf("effect repeated: %q %v", b, err)
	}
	if e.snapshot(e.root).Status != "failed" {
		t.Fatal("duplicate was not rejected")
	}
}

func TestManualCompactionCanBeCancelled(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer unblock()
	e := testEngine(t, server.URL)
	for i := 0; i < 4; i++ {
		if err := e.append(e.root, model.Text("user", "old task")); err != nil {
			t.Fatal(err)
		}
		if err := e.append(e.root, model.Text("assistant", "completed work")); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := json.Marshal(e.snapshot(e.root).Context)
	completed := make(chan error, 1)
	go func() { completed <- e.Compact() }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("summary did not start")
	}
	if !e.Busy() {
		t.Fatal("manual compaction should report busy")
	}
	if err := e.Submit("must not disappear into a compaction mailbox"); err == nil {
		t.Fatal("submission during compaction accepted")
	}
	cancelled := make(chan struct{})
	go func() { e.Cancel(); close(cancelled) }()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		unblock()
		t.Fatal("Cancel blocked behind manual compaction")
	}
	if err := <-completed; err == nil {
		t.Fatal("cancelled compaction succeeded")
	}
	after, _ := json.Marshal(e.snapshot(e.root).Context)
	if string(before) != string(after) {
		t.Fatal("cancelled summary changed conversation")
	}
	if e.Busy() {
		t.Fatal("compaction remained busy")
	}
}

func TestDurableEventsSurviveNotificationOverflow(t *testing.T) {
	e := testEngine(t, "http://unused.invalid")
	e.Events = make(chan Event, 1)
	e.emit(e.root, "message", "first")
	e.emit(e.root, "message", "second")
	notification := <-e.Events
	if notification.Seq == 0 {
		t.Fatal("durable event missing sequence")
	}
	records, err := e.Store.EventsAfter(e.Session().ID, notification.Seq, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Text != "second" || records[0].Seq <= notification.Seq {
		t.Fatalf("missing catch-up event: %+v", records)
	}
}

func TestCompactionContextCancelledBeforeStarting(t *testing.T) {
	e := testEngine(t, "http://unused.invalid")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.CompactContext(ctx); err != context.Canceled {
		t.Fatalf("got %v, want cancellation", err)
	}
	if e.Busy() {
		t.Fatal("cancelled compaction started")
	}
}

func TestStreamEventsIdentifyThinkingGeneration(t *testing.T) {
	e := testEngine(t, "http://unused.invalid")
	e.emit(e.root, "thinking", "")
	first := <-e.Events
	if first.Seq == 0 || first.StreamSeq != first.Seq {
		t.Fatalf("missing first stream generation: %+v", first)
	}
	for _, kind := range []string{"delta", "reasoning_delta", "message", "reasoning"} {
		e.emit(e.root, kind, "text")
		ev := <-e.Events
		if ev.StreamSeq != first.Seq {
			t.Fatalf("%s stream generation: %+v", kind, ev)
		}
	}
	e.emit(e.root, "thinking", "")
	second := <-e.Events
	if second.StreamSeq <= first.StreamSeq || second.StreamSeq != second.Seq {
		t.Fatalf("stream generation not advanced: %+v", second)
	}
	if err := e.ChangeSession(""); err != nil {
		t.Fatal(err)
	}
	e.emit(e.root, "delta", "new session")
	ev := <-e.Events
	if ev.StreamSeq != 0 {
		t.Fatalf("session retained old generation: %+v", ev)
	}
}
