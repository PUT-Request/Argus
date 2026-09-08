package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"argus/internal/model"
	"argus/internal/store"
)

// Parked agents let policy and persistence tests exercise mailboxes without model calls.
func parked(t *testing.T, e *Engine, id string, files []string) {
	t.Helper()
	s := store.Agent{ID: id, Session: e.Session().ID, Parent: e.root, Name: id, Task: id, Profile: "test", Files: files, Status: "completed", Context: []model.Message{model.Text("system", e.system(false, id, files))}}
	if err := e.Store.Checkpoint(s, nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.Tools.Claim(id, files); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	e.mu.Lock()
	e.agents[id] = &agent{state: s, executing: true, done: done}
	e.mu.Unlock()
}
func talk(t *testing.T, e *Engine, from, name string, args any) (string, error) {
	t.Helper()
	b, _ := json.Marshal(args)
	return e.communicate(context.Background(), from, name, string(b))
}

func TestPeerMessagesRequestsAndResume(t *testing.T) {
	e := testEngine(t, "http://unused.invalid")
	parked(t, e, "owner", []string{"private"})
	parked(t, e, "reader", []string{"reader"})
	parked(t, e, "other", nil)
	if _, err := talk(t, e, "reader", "message_agent", map[string]any{"id": "owner", "message": "Please review the interface."}); err != nil {
		t.Fatal(err)
	}
	mail := e.snapshot("owner").Mail
	if len(mail) != 1 || !strings.Contains(mail[0], "from reader (reader)") {
		t.Fatal("message lost sender attribution", mail)
	}
	raw, err := talk(t, e, "reader", "request_access", map[string]any{"path": "private/new.go", "permission": "write", "reason": "Implement the shared interface"})
	if err != nil {
		t.Fatal(err)
	}
	var req store.AccessRequest
	_ = json.Unmarshal([]byte(raw), &req)
	if req.Status != "pending" || req.Owner != "owner" {
		t.Fatal(req)
	}
	if _, err = talk(t, e, "other", "respond_access", map[string]any{"id": req.ID, "decision": "approve", "reason": "spoof"}); err == nil {
		t.Fatal("non-owner approved")
	}
	if _, err = talk(t, e, "owner", "respond_access", map[string]any{"id": req.ID, "decision": "approve", "reason": "Go ahead"}); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Tools.Execute(context.Background(), "reader", "write_file", `{"path":"private/new.go","content":"package shared","expected_sha256":"new"}`, nil); err != nil {
		t.Fatal(err)
	}
	session := e.Session().ID
	if err = e.ChangeSession(session); err != nil {
		t.Fatal(err)
	}
	if owner, _, _ := e.Tools.Owner("private/new.go"); owner != "owner" {
		t.Fatal("ownership lost on resume")
	}
	if _, err = e.Tools.Execute(context.Background(), "reader", "read_file", `{"path":"private/new.go"}`, nil); err != nil {
		t.Fatal("grant lost on resume", err)
	}
	history, err := e.Store.PeerMessages(session)
	if err != nil || len(history) != 3 {
		t.Fatal("message audit lost", history, err)
	}
	req, err = e.Store.AccessRequest(session, req.ID)
	if err != nil || req.Status != "approved" {
		t.Fatal("decision lost", req, err)
	}
	if len(e.snapshot("owner").Mail) != 2 || len(e.snapshot("reader").Mail) != 1 {
		t.Fatal("mailboxes lost on resume")
	}
}
func TestDeniedAccessAndWorkerCannotDelegate(t *testing.T) {
	e := testEngine(t, "http://unused.invalid")
	parked(t, e, "owner", []string{"private"})
	parked(t, e, "reader", nil)
	raw, err := talk(t, e, "reader", "request_access", map[string]any{"path": "private", "permission": "read", "reason": "Inspect"})
	if err != nil {
		t.Fatal(err)
	}
	var req store.AccessRequest
	_ = json.Unmarshal([]byte(raw), &req)
	if _, err = talk(t, e, "owner", "respond_access", map[string]any{"id": req.ID, "decision": "deny", "reason": "Still being refactored"}); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Tools.Execute(context.Background(), "reader", "read_file", `{"path":"private/file"}`, nil); err == nil || !strings.Contains(err.Error(), "access denied") {
		t.Fatal("denial not enforced", err)
	}
	call := model.ToolCall{Function: model.Function{Name: "spawn_agent", Arguments: `{"name":"illegal","task":"spawn"}`}}
	if _, err = e.execute(context.Background(), "reader", call); err == nil {
		t.Fatal("worker spawned a child")
	}
	if _, err = talk(t, e, "reader", "message_agent", map[string]any{"id": e.root, "message": "Owner denied access; please coordinate."}); err != nil {
		t.Fatal("worker could not message orchestrator", err)
	}
}

func TestPeerApprovalWithOneWorkerSlot(t *testing.T) {
	requestID := regexp.MustCompile(`Access request ([a-f0-9]+)`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		system := req.Messages[0].Text()
		last := req.Messages[len(req.Messages)-1]
		worker := strings.Contains(system, "You are a worker.")
		if !worker {
			count := 0
			for _, m := range req.Messages {
				if m.Role == "tool" {
					count++
				}
			}
			switch count {
			case 0:
				response(w, toolResponse("spawn-owner", "spawn_agent", map[string]any{"name": "owner", "task": "OWNER_TASK create owned.txt", "files": []string{"owned.txt"}}))
			case 1:
				response(w, toolResponse("spawn-reader", "spawn_agent", map[string]any{"name": "reader", "task": "READER_TASK request permission and update owned.txt", "files": []string{"reader.txt"}}))
			case 2:
				response(w, toolResponse("wait-team", "wait_agents", map[string]any{}))
			default:
				response(w, model.Text("assistant", "Owner approved the shared edit and both agents completed."))
			}
			return
		}
		if strings.Contains(system, "OWNER_TASK") {
			if last.Role == "user" && strings.Contains(last.Text(), "[Agent message") {
				match := requestID.FindStringSubmatch(last.Text())
				if len(match) > 1 {
					response(w, toolResponse("approve-request", "respond_access", map[string]any{"id": match[1], "decision": "approve", "reason": "Safe to update"}))
				} else {
					response(w, model.Text("assistant", "Ready to consider the access request."))
				}
				return
			}
			if last.Role == "tool" {
				response(w, model.Text("assistant", "Owner task complete."))
				return
			}
			response(w, toolResponse("write-owned", "write_file", map[string]any{"path": "owned.txt", "content": "old", "expected_sha256": "new"}))
			return
		}
		if last.Role == "user" && strings.Contains(last.Text(), "access_approved") {
			response(w, toolResponse("read-approved", "read_file", map[string]any{"path": "owned.txt"}))
			return
		}
		if last.Role == "tool" {
			switch last.ToolCallID {
			case "roster":
				var team []struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				}
				_ = json.Unmarshal([]byte(last.Text()), &team)
				owner := ""
				for _, a := range team {
					if a.Name == "owner" {
						owner = a.ID
					}
				}
				response(w, toolResponse("notify-owner", "message_agent", map[string]any{"id": owner, "message": "I will request permission to update your file."}))
			case "notify-owner":
				response(w, toolResponse("read-denied", "read_file", map[string]any{"path": "owned.txt"}))
			case "read-denied":
				if !strings.Contains(last.Text(), "access denied") {
					t.Error("unapproved read was allowed", last.Text())
				}
				response(w, toolResponse("ask-access", "request_access", map[string]any{"path": "owned.txt", "permission": "write", "reason": "Update the shared text"}))
			case "ask-access":
				response(w, model.Text("assistant", "Waiting for the owner's decision."))
			case "read-approved":
				if strings.Contains(last.Text(), "ERROR") {
					t.Error("approved read failed", last.Text())
				}
				response(w, toolResponse("write-approved", "write_file", map[string]any{"path": "owned.txt", "content": "new", "expected_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("old")))}))
			default:
				response(w, model.Text("assistant", "Shared file updated with approval."))
			}
			return
		}
		response(w, toolResponse("roster", "list_agents", map[string]any{}))
	}))
	defer server.Close()
	e := testEngine(t, server.URL)
	e.slots = make(chan struct{}, 1)
	if err := e.Submit("Have the agents coordinate a shared edit"); err != nil {
		t.Fatal(err)
	}
	awaitIdle(t, e)
	data, err := os.ReadFile(filepath.Join(e.Tools.Root, "owned.txt"))
	if err != nil || string(data) != "new" {
		for _, a := range e.Agents() {
			t.Log(a.Name, a.Status, a.Result)
		}
		t.Fatalf("shared edit did not complete: %q %v", data, err)
	}
	requests, err := e.Store.AccessRequests(e.Session().ID)
	if err != nil || len(requests) != 1 || requests[0].Status != "approved" {
		t.Fatal(requests, err)
	}
	if owner, _, _ := e.Tools.Owner("owned.txt"); owner == "" {
		t.Fatal("completed owner lost its files")
	}
}
