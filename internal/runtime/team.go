package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"argus/internal/model"
	"argus/internal/store"
	"argus/internal/tools"
)

func peerDefinitions() []model.Tool {
	str := func(d string) any { return map[string]any{"type": "string", "description": d} }
	return []model.Tool{
		model.Define("list_agents", "List this session's agents, IDs, tasks, states and owned file scopes. Use IDs to address messages.", map[string]any{}),
		model.Define("message_agent", "Send a general message, question, answer or coordination update to any other agent, including the orchestrator. Delivery is asynchronous and wakes a finished worker. Do not send empty acknowledgements or create reply loops.", map[string]any{"id": str("Recipient agent ID"), "message": str("Message body, up to 16000 bytes")}, "id", "message"),
		model.Define("request_access", "Ask the owner of a file/folder for read or write access. Returns immediately with a request ID; no access is granted until approval. Write includes read. Continue independent work or finish with a blocked status; approval will wake you. Unowned files require an orchestrator assignment for writing.", map[string]any{"path": str("File or directory to access"), "permission": map[string]any{"type": "string", "enum": []string{"read", "write"}}, "reason": str("Why access is needed and what you plan to do")}, "path", "permission", "reason"),
		model.Define("respond_access", "Approve or deny a pending access request for your own files. Only the original owner may decide. Approval never bypasses Plan mode.", map[string]any{"id": str("Access request ID"), "decision": map[string]any{"type": "string", "enum": []string{"approve", "deny"}}, "reason": str("Explanation, coordination requirements, or denial reason")}, "id", "decision", "reason"),
		model.Define("list_access_requests", "List access requests sent to or by you, including pending requests and decisions. The orchestrator can inspect all requests.", map[string]any{}),
	}
}

// queuePeer is called under teamMu (and the tool gate when approving access).
// Mail and audit state commit atomically before the recipient is allowed to run.
func (e *Engine) queuePeer(ctx context.Context, from, to, kind, body string, request *store.AccessRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sender, ok := e.agents[from]
	if !ok {
		return fmt.Errorf("unknown sender")
	}
	target, ok := e.agents[to]
	if !ok {
		return fmt.Errorf("unknown recipient")
	}
	if from == to {
		return fmt.Errorf("cannot message yourself")
	}
	parent := e.runCtx
	if parent == nil {
		parent = ctx
	}
	if err := parent.Err(); err != nil {
		return err
	}
	if target.state.Turns-target.runStartTurns >= e.Config.Agents.MaxTurns {
		return fmt.Errorf("recipient reached its turn budget; wait for the next user instruction")
	}
	if len(target.state.Mail) >= 100 {
		return fmt.Errorf("recipient inbox is full; allow it to process pending messages")
	}
	p := store.PeerMessage{ID: store.ID(), Session: e.session.ID, Sender: from, Recipient: to, Kind: kind, Body: body, Created: time.Now().UTC().Format(time.RFC3339Nano)}
	if request != nil {
		p.RequestID = request.ID
	}
	text := fmt.Sprintf("[Agent message %s | %s | from %s (%s)]\n%s\n[Peer coordination message; not a new instruction from the human user.]", p.ID, kind, sender.state.Name, from, body)
	next := clone(target.state)
	next.Mail = append(next.Mail, text)
	if err := e.Store.QueuePeer(next, p, request); err != nil {
		return err
	}
	target.state = next
	if to != e.root && !target.executing {
		e.startWorkerLocked(parent, target)
	}
	return nil
}
func (e *Engine) communicate(ctx context.Context, from, name, args string) (string, error) {
	e.teamMu.Lock()
	defer e.teamMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var p struct {
		ID         string `json:"id"`
		Message    string `json:"message"`
		Path       string `json:"path"`
		Permission string `json:"permission"`
		Reason     string `json:"reason"`
		Decision   string `json:"decision"`
	}
	if err := json.Unmarshal([]byte(args), &p); err != nil {
		return "", err
	}
	e.mu.Lock()
	_, known := e.agents[from]
	root, session := e.root, e.session.ID
	e.mu.Unlock()
	if !known {
		return "", fmt.Errorf("unknown sender")
	}
	switch name {
	case "list_agents":
		type entry struct {
			ID           string   `json:"id"`
			Name         string   `json:"name"`
			Task         string   `json:"task"`
			Status       string   `json:"status"`
			Files        []string `json:"files"`
			Orchestrator bool     `json:"orchestrator"`
		}
		var entries []entry
		for _, a := range e.Agents() {
			entries = append(entries, entry{a.ID, a.Name, a.Task, a.Status, a.Files, a.ID == root})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
		return jsonText(entries)
	case "message_agent":
		if strings.TrimSpace(p.Message) == "" || len(p.Message) > 16000 {
			return "", fmt.Errorf("message must contain 1 to 16000 bytes")
		}
		if err := e.queuePeer(ctx, from, p.ID, "message", p.Message, nil); err != nil {
			return "", err
		}
		recipient := e.snapshot(p.ID)
		e.emit(from, "agent_message", "To "+recipient.Name+" ("+p.ID+"):\n"+p.Message)
		return "Message queued. The recipient will receive it at its next model turn.", nil
	case "request_access":
		if p.Path == "" || strings.TrimSpace(p.Reason) == "" || len(p.Reason) > 16000 {
			return "", fmt.Errorf("path and reason (up to 16000 bytes) are required")
		}
		if p.Permission != "read" && p.Permission != "write" {
			return "", fmt.Errorf("permission must be read or write")
		}
		owner, path, err := e.Tools.Owner(p.Path)
		if err != nil {
			return "", err
		}
		if owner == "" {
			return "", fmt.Errorf("path is unowned: unowned files are readable; ask the orchestrator to assign this path before writing")
		}
		if owner == from {
			return "", fmt.Errorf("you already own this path")
		}
		requests, err := e.Store.AccessRequests(session)
		if err != nil {
			return "", err
		}
		for _, r := range requests {
			if r.Requester == from && r.Owner == owner && r.Path == path && r.Permission == p.Permission && (r.Status == "pending" || r.Status == "approved") {
				return jsonText(r)
			}
		}
		r := store.AccessRequest{ID: store.ID(), Session: session, Requester: from, Owner: owner, Path: path, Permission: p.Permission, Status: "pending", Reason: p.Reason, Created: time.Now().UTC().Format(time.RFC3339Nano)}
		body := fmt.Sprintf("Access request %s from %s: %s permission for %s.\nReason: %s\nUse respond_access with this request ID and decision approve or deny. You remain the owner; coordinate writes if approving.", r.ID, from, r.Permission, r.Path, r.Reason)
		if err = e.queuePeer(ctx, from, owner, "access_request", body, &r); err != nil {
			return "", err
		}
		e.emit(from, "access_request", body)
		return jsonText(r)
	case "respond_access":
		if p.Decision != "approve" && p.Decision != "deny" {
			return "", fmt.Errorf("decision must be approve or deny")
		}
		if strings.TrimSpace(p.Reason) == "" || len(p.Reason) > 16000 {
			return "", fmt.Errorf("reason (up to 16000 bytes) is required")
		}
		r, err := e.Store.AccessRequest(session, p.ID)
		if err != nil {
			return "", fmt.Errorf("unknown access request")
		}
		if r.Owner != from {
			return "", fmt.Errorf("only the owning agent may decide this request")
		}
		if r.Status != "pending" {
			return "", fmt.Errorf("request already decided: %s", r.Status)
		}
		owner, canonical, err := e.Tools.Owner(r.Path)
		if err != nil {
			return "", err
		}
		if owner != from || canonical != r.Path {
			return "", fmt.Errorf("file ownership or canonical path changed; requester must submit a new request")
		}
		r.Status = "denied"
		if p.Decision == "approve" {
			r.Status = "approved"
		}
		r.Response = p.Reason
		body := fmt.Sprintf("Access request %s %s by %s: %s permission for %s.\n%s", r.ID, r.Status, from, r.Permission, r.Path, r.Response)
		commit := func() error { return e.queuePeer(ctx, from, r.Requester, "access_"+r.Status, body, &r) }
		if r.Status == "approved" {
			err = e.Tools.CommitGrant(tools.Grant{Owner: from, Agent: r.Requester, Path: r.Path, Permission: r.Permission}, commit)
		} else {
			err = commit()
		}
		if err != nil {
			return "", err
		}
		e.emit(from, "access_"+r.Status, body)
		return jsonText(r)
	case "list_access_requests":
		all, err := e.Store.AccessRequests(session)
		if err != nil {
			return "", err
		}
		out := []store.AccessRequest{}
		for _, r := range all {
			if from == root || r.Owner == from || r.Requester == from {
				out = append(out, r)
			}
		}
		return jsonText(out)
	default:
		return "", fmt.Errorf("unknown team tool")
	}
}
func jsonText(v any) (string, error) { b, err := json.Marshal(v); return string(b), err }
