package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"argus/internal/model"
	"argus/internal/store"
)

var errDependency = errors.New("dependency did not complete")

func coordDefinitions() []model.Tool {
	str := func(d string) any { return map[string]any{"type": "string", "description": d} }
	arr := func(d string) any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": d}
	}
	return []model.Tool{
		model.Define("spawn_agent", "Create a bounded worker task. Only independent tasks run in parallel; assign disjoint file scopes. Dependencies must reference already-created tasks.", map[string]any{"name": str("Short worker name"), "task": str("Self-contained task with relevant context and acceptance criteria"), "files": arr("Owned file or directory paths; empty for investigation"), "depends_on": arr("Task IDs to finish first"), "model": str("Optional configured model profile")}, "name", "task", "files"),
		model.Define("assign_files", "Assign additional unowned file/folder scopes to an existing worker. Existing ownership is retained; sharing another owner's scope requires request_access.", map[string]any{"id": str("Worker ID"), "files": arr("Additional non-overlapping scopes")}, "id", "files"),
		model.Define("wait_agents", "Wait for specified workers, or all workers when IDs omitted, and return their results.", map[string]any{"ids": arr("Worker IDs")}),
		model.Define("cancel_agent", "Cancel a worker; effects may already exist.", map[string]any{"id": str("Worker ID")}, "id"),
	}
}
func (e *Engine) coordinate(ctx context.Context, name, args string) (string, error) {
	var p struct {
		Name    string   `json:"name"`
		Task    string   `json:"task"`
		Files   []string `json:"files"`
		Depends []string `json:"depends_on"`
		Model   string   `json:"model"`
		ID      string   `json:"id"`
		Message string   `json:"message"`
		IDs     []string `json:"ids"`
	}
	if err := json.Unmarshal([]byte(args), &p); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	switch name {
	case "spawn_agent":
		e.teamMu.Lock()
		defer e.teamMu.Unlock()
		if p.Name == "" || p.Task == "" {
			return "", fmt.Errorf("name and task required")
		}
		if p.Model == "" {
			p.Model = e.Config.Agents.Worker
		}
		if _, ok := e.Config.Models[p.Model]; !ok {
			return "", fmt.Errorf("unknown model profile")
		}
		e.mu.Lock()
		if len(e.agents) > e.Config.Agents.MaxWorkers*e.Config.Agents.MaxTurns {
			e.mu.Unlock()
			return "", fmt.Errorf("session task limit reached")
		}
		for _, id := range p.Depends {
			a, ok := e.agents[id]
			if !ok || a.state.Parent == "" {
				e.mu.Unlock()
				return "", fmt.Errorf("dependencies must be existing worker IDs")
			}
		}
		e.mu.Unlock()
		state := store.Agent{ID: store.ID(), Session: e.Session().ID, Parent: e.root, Name: p.Name, Profile: p.Model, Task: p.Task, Files: p.Files, Depends: p.Depends, Status: "queued"}
		if err := e.Tools.Claim(state.ID, state.Files); err != nil {
			return "", err
		}
		state.Context = []model.Message{model.Text("system", e.system(false, p.Task, p.Files)), model.Text("user", p.Task)}
		if err := e.Store.Checkpoint(state, &state.Context[0], ""); err != nil {
			e.Tools.Release(state.ID)
			return "", err
		}
		if err := e.Store.Checkpoint(state, &state.Context[1], ""); err != nil {
			e.Tools.Release(state.ID)
			return "", err
		}
		a := &agent{state: state}
		e.mu.Lock()
		e.agents[state.ID] = a
		e.startWorkerLocked(ctx, a)
		e.mu.Unlock()
		e.emit(state.ID, "status", "queued: "+p.Name)
		return state.ID, nil
	case "wait_agents":
		return e.waitWorkers(ctx, p.IDs)
	case "message_agent":
		return e.communicate(ctx, e.root, name, args)
	case "assign_files":
		e.teamMu.Lock()
		defer e.teamMu.Unlock()
		e.mu.Lock()
		target, ok := e.agents[p.ID]
		if !ok || p.ID == e.root {
			e.mu.Unlock()
			return "", fmt.Errorf("unknown worker")
		}
		old := clone(target.state)
		e.mu.Unlock()
		if len(p.Files) == 0 {
			return "", fmt.Errorf("files must not be empty")
		}
		next := clone(old)
		next.Files = append(next.Files, p.Files...)
		if err := e.Tools.Claim(p.ID, next.Files); err != nil {
			return "", err
		}
		e.mu.Lock()
		target.state.Files = next.Files
		err := e.Store.Checkpoint(target.state, nil, "")
		if err != nil {
			target.state.Files = old.Files
		}
		e.mu.Unlock()
		if err != nil {
			e.Tools.Release(p.ID)
			_ = e.Tools.Claim(p.ID, old.Files)
			return "", err
		}
		if err = e.queuePeer(ctx, e.root, p.ID, "scope_assignment", fmt.Sprintf("Your assigned file scopes now include: %v", next.Files), nil); err != nil {
			return "", err
		}
		e.emit(e.root, "scope_assignment", fmt.Sprintf("Assigned %v to %s", p.Files, old.Name))
		return "file scopes assigned", nil
	case "cancel_agent":
		e.mu.Lock()
		a, ok := e.agents[p.ID]
		if !ok || p.ID == e.root {
			e.mu.Unlock()
			return "", fmt.Errorf("unknown worker")
		}
		cancel := a.cancel
		e.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return "cancellation requested; inspect effects", nil
	default:
		return "", fmt.Errorf("unknown coordination tool")
	}
}
func (e *Engine) startWorkerLocked(parent context.Context, a *agent) {
	ctx, cancel := context.WithCancel(parent)
	a.cancel = cancel
	a.done = make(chan struct{})
	a.state.Status = "queued"
	a.executing = true
	done := a.done
	id := a.state.ID
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer cancel()
		for {
			err := e.runWorker(ctx, id)
			if err != nil {
				status := "failed"
				if errors.Is(err, errDependency) {
					status = "blocked"
				}
				if ctx.Err() != nil {
					status = "cancelled"
				}
				_ = e.status(id, status, err.Error())
				e.emit(id, "error", err.Error())
			}
			e.mu.Lock()
			if err == nil && ctx.Err() == nil && len(a.state.Mail) > 0 {
				e.mu.Unlock()
				continue
			}
			a.executing = false
			close(done)
			e.mu.Unlock()
			break
		}
	}()
}
func (e *Engine) runWorker(ctx context.Context, id string) error {
	e.mu.Lock()
	repairErr := e.repair(e.agents[id])
	e.mu.Unlock()
	if repairErr != nil {
		return repairErr
	}
	a := e.snapshot(id)
	for _, dep := range a.Depends {
		e.mu.Lock()
		done := e.agents[dep].done
		e.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
		state := e.snapshot(dep)
		if state.Status != "completed" {
			return fmt.Errorf("%w: %s", errDependency, dep)
		}
		if err := e.append(id, model.Text("user", "Dependency result from "+state.Name+":\n"+state.Result)); err != nil {
			return err
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case e.slots <- struct{}{}:
	}
	defer func() { <-e.slots }()
	_, err := e.loop(ctx, id)
	return err
}
func (e *Engine) hasActiveWorkers() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, a := range e.agents {
		if id != e.root && a.executing {
			return true
		}
	}
	return false
}
func (e *Engine) waitWorkers(ctx context.Context, ids []string) (string, error) {
	all := len(ids) == 0
	for {
		e.mu.Lock()
		if all {
			ids = nil
			for id := range e.agents {
				if id != e.root {
					ids = append(ids, id)
				}
			}
		}
		dones := make([]chan struct{}, 0, len(ids))
		for _, id := range ids {
			a, ok := e.agents[id]
			if !ok || id == e.root {
				e.mu.Unlock()
				return "", fmt.Errorf("unknown worker %s", id)
			}
			dones = append(dones, a.done)
		}
		e.mu.Unlock()
		for _, done := range dones {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-done:
			}
		}
		// A peer message may have restarted a worker while we waited on its old run.
		e.mu.Lock()
		stable := true
		for i, id := range ids {
			a := e.agents[id]
			if a.executing || a.done != dones[i] {
				stable = false
				break
			}
		}
		if !stable {
			e.mu.Unlock()
			continue
		}
		type result struct{ ID, Name, Status, Result string }
		results := make([]result, 0, len(ids))
		for _, id := range ids {
			a := e.agents[id].state
			results = append(results, result{id, a.Name, a.Status, a.Result})
		}
		e.mu.Unlock()
		return jsonText(results)
	}
}
