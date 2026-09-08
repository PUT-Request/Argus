package tools

import (
	"fmt"
	"path/filepath"
)

type Grant struct{ Owner, Agent, Path, Permission string }

// ResetOwnership is called only when switching sessions with all agents stopped.
func (r *Registry) ResetOwnership() {
	r.gate.Lock()
	defer r.gate.Unlock()
	r.owners = map[string]string{}
	r.assignments = map[string][]string{}
	r.grants = nil
}
func (r *Registry) Owner(path string) (string, string, error) {
	r.gate.RLock()
	defer r.gate.RUnlock()
	canonical, err := r.Path(path)
	if err != nil {
		return "", "", err
	}
	for scope, owner := range r.owners {
		if within(scope, canonical) {
			return owner, canonical, nil
		}
	}
	return "", canonical, nil
}
func (r *Registry) GrantAccess(g Grant) error {
	r.gate.Lock()
	defer r.gate.Unlock()
	return r.grantLocked(g, nil)
}

// CommitGrant makes the durable approval and its queued notification visible
// before opening the execution gate to the recipient.
func (r *Registry) CommitGrant(g Grant, commit func() error) error {
	r.gate.Lock()
	defer r.gate.Unlock()
	return r.grantLocked(g, commit)
}
func (r *Registry) grantLocked(g Grant, commit func() error) error {
	if g.Permission != "read" && g.Permission != "write" {
		return fmt.Errorf("permission must be read or write")
	}
	if !filepath.IsAbs(g.Path) || filepath.Clean(g.Path) != g.Path {
		return fmt.Errorf("grant requires a canonical absolute path")
	}
	valid := false
	for scope, owner := range r.owners {
		if owner == g.Owner && within(scope, g.Path) {
			valid = true
		}
	}
	if !valid {
		return fmt.Errorf("only the original owner may grant access inside its assigned scope")
	}
	if commit != nil {
		if err := commit(); err != nil {
			return err
		}
	}
	r.grants = append(r.grants, g)
	return nil
}

// checkAccess runs under gate. Unassigned files remain readable for discovery.
// The orchestrator (which has no assignment entry) can inspect all files.
func (r *Registry) checkAccess(agent, path string, write bool) error {
	scopes, worker := r.assignments[agent]
	if !write && !worker {
		return nil
	}
	for _, g := range r.grants {
		if g.Agent == agent && within(g.Path, path) && (!write || g.Permission == "write") {
			for owned, owner := range r.owners {
				if owner == g.Owner && within(owned, path) {
					return nil
				}
			}
		}
	}
	for scope, owner := range r.owners {
		if owner != agent && within(scope, path) {
			permission := "read"
			if write {
				permission = "write"
			}
			return fmt.Errorf("%s access denied: path is owned by agent %s; use request_access and wait for its approval", permission, owner)
		}
	}
	if write && worker {
		for _, scope := range scopes {
			if within(scope, path) {
				return nil
			}
		}
		return fmt.Errorf("file is outside your assigned scope; ask the orchestrator to assign it, or request_access from its owner")
	}
	return nil
}
