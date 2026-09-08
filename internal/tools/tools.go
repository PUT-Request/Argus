package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"argus/internal/config"
	"argus/internal/model"
)

type Mode string

const (
	Unrestricted Mode = "unrestricted"
	Plan         Mode = "plan"
	Restricted   Mode = "restricted"
)

func (m Mode) Next() Mode {
	switch m {
	case Unrestricted:
		return Plan
	case Plan:
		return Restricted
	default:
		return Unrestricted
	}
}

type Registry struct {
	Root        string
	Config      *config.Config
	mode        atomic.Value
	gate        sync.RWMutex
	owners      map[string]string
	assignments map[string][]string
	grants      []Grant
	MCP         *MCPManager
}

func New(root string, c *config.Config) *Registry {
	r := &Registry{Root: root, Config: c, owners: map[string]string{}, assignments: map[string][]string{}, MCP: NewMCP(c.MCP, root)}
	r.mode.Store(Unrestricted)
	return r
}
func (r *Registry) Mode() Mode               { return r.mode.Load().(Mode) }
func (r *Registry) SetMode(m Mode)           { r.gate.Lock(); defer r.gate.Unlock(); r.mode.Store(m) }
func IsRead(name string) bool                { return name == "read_file" || name == "list_files" || name == "search" }
func (r *Registry) Allowed(name string) bool { return r.Mode() != Plan || IsRead(name) }
func stringProp(desc string) any             { return map[string]any{"type": "string", "description": desc} }
func (r *Registry) Definitions() []model.Tool {
	p := func() map[string]any {
		return map[string]any{"path": stringProp("Workspace-relative or absolute path")}
	}
	read := p()
	read["offset"] = map[string]any{"type": "integer", "description": "Zero-based byte offset; default 0"}
	read["limit"] = map[string]any{"type": "integer", "description": "Maximum bytes to return"}
	search := p()
	search["pattern"] = stringProp("Literal text to find")
	search["offset"] = map[string]any{"type": "integer", "description": "Skip this many matching lines"}
	defs := []model.Tool{model.Define("read_file", "Read file bytes with SHA-256 for safe edits; page through large files.", read, "path"), model.Define("list_files", "List immediate directory entries.", p(), "path"), model.Define("search", "Recursively search text, skipping .git and .argus. Results are bounded; use offset to paginate.", search, "pattern")}
	if r.Mode() == Plan {
		return defs
	}
	write := p()
	write["content"] = stringProp("Complete new contents")
	write["expected_sha256"] = stringProp("Hash returned by read_file; use 'new' only for a nonexistent file")
	patch := p()
	patch["old"] = stringProp("Exact unique text to replace")
	patch["new"] = stringProp("Replacement text")
	patch["expected_sha256"] = stringProp("Hash from read_file")
	defs = append(defs, model.Define("write_file", "Create or replace a file with stale-content protection.", write, "path", "content", "expected_sha256"), model.Define("patch_file", "Replace one exact text occurrence with stale-content protection.", patch, "path", "old", "new", "expected_sha256"), model.Define("shell", "Run a shell command. Shell and MCP are trusted, not sandboxed. Avoid changing files assigned to other workers.", map[string]any{"command": stringProp("Shell command"), "cwd": stringProp("Working directory, defaults to workspace")}, "command"))
	return append(defs, r.MCP.Definitions()...)
}
func resolve(path string) (string, error) {
	return resolveDepth(filepath.Clean(path), 0)
}
func resolveDepth(path string, depth int) (string, error) {
	if depth > 40 {
		return "", fmt.Errorf("too many symlinks")
	}
	parts := strings.Split(strings.TrimPrefix(path, string(os.PathSeparator)), string(os.PathSeparator))
	current := string(os.PathSeparator)
	for i, part := range parts {
		next := filepath.Join(current, part)
		info, err := os.Lstat(next)
		if os.IsNotExist(err) {
			return filepath.Join(append([]string{next}, parts[i+1:]...)...), nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(current, target)
			}
			return resolveDepth(filepath.Join(append([]string{target}, parts[i+1:]...)...), depth+1)
		}
		current = next
	}
	return current, nil
}
func within(root, path string) bool {
	rel, e := filepath.Rel(root, path)
	return e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}
func (r *Registry) Path(path string) (string, error) {
	if path == "" {
		path = "."
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.Root, path)
	}
	path, e := resolve(path)
	if e != nil {
		return "", e
	}
	if r.Mode() == Restricted && !within(r.Root, path) {
		return "", fmt.Errorf("restricted directory: path escapes workspace")
	}
	return path, nil
}
func (r *Registry) Claim(agent string, paths []string) error {
	r.gate.Lock()
	defer r.gate.Unlock()
	var resolved []string
	for _, p := range paths {
		v, e := r.Path(p)
		if e != nil {
			return e
		}
		for held, owner := range r.owners {
			if owner != agent && (within(held, v) || within(v, held)) {
				return fmt.Errorf("file scope %s already belongs to worker %s", p, owner)
			}
		}
		resolved = append(resolved, v)
	}
	for _, p := range resolved {
		r.owners[p] = agent
	}
	r.assignments[agent] = resolved
	return nil
}
func (r *Registry) Release(agent string) {
	r.gate.Lock()
	defer r.gate.Unlock()
	delete(r.assignments, agent)
	for p, a := range r.owners {
		if a == agent {
			delete(r.owners, p)
		}
	}
}
func (r *Registry) Execute(ctx context.Context, agent, name, arguments string, output func(string)) (string, error) {
	if IsRead(name) {
		r.gate.RLock()
		defer r.gate.RUnlock()
	} else {
		r.gate.Lock()
		defer r.gate.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !r.Allowed(name) {
		return "", fmt.Errorf("%s is disabled in Plan mode", name)
	}
	if strings.HasPrefix(name, "mcp_") {
		return r.MCP.Call(ctx, name, json.RawMessage(arguments))
	}
	var a struct {
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
		Content string `json:"content"`
		Hash    string `json:"expected_sha256"`
		Old     string `json:"old"`
		New     string `json:"new"`
		Command string `json:"command"`
		Cwd     string `json:"cwd"`
		Offset  int    `json:"offset"`
		Limit   int    `json:"limit"`
	}
	if e := json.Unmarshal([]byte(arguments), &a); e != nil {
		return "", e
	}
	if name == "shell" {
		if a.Command == "" {
			return "", fmt.Errorf("command is required")
		}
		p, e := r.Path(a.Cwd)
		if e != nil {
			return "", e
		}
		return runShell(ctx, p, a.Command, r.Config.Tools.ShellTimeout, r.Config.Tools.OutputBytes, output)
	}
	p, e := r.Path(a.Path)
	if e != nil {
		return "", e
	}
	if IsRead(name) {
		if err := r.checkAccess(agent, p, false); err != nil {
			return "", err
		}
	}
	switch name {
	case "list_files":
		entries, e := os.ReadDir(p)
		if e != nil {
			return "", e
		}
		var b strings.Builder
		for _, v := range entries {
			if b.Len() > r.Config.Tools.OutputBytes {
				b.WriteString("\n[listing limited]\n")
				break
			}
			b.WriteString(v.Name())
			if v.IsDir() {
				b.WriteString("/")
			}
			b.WriteByte('\n')
		}
		return b.String(), nil
	case "read_file":
		// Check before opening: opening a FIFO can block indefinitely, even with
		// a cancelled context, and would hold the registry's read lock.
		if info, err := os.Stat(p); err != nil {
			return "", err
		} else if !info.Mode().IsRegular() {
			return "", fmt.Errorf("read_file requires a regular file")
		}
		f, e := os.Open(p)
		if e != nil {
			return "", e
		}
		defer f.Close()
		info, e := f.Stat()
		if e != nil {
			return "", e
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("read_file requires a regular file")
		}
		if a.Offset < 0 || int64(a.Offset) > info.Size() {
			return "", fmt.Errorf("invalid offset")
		}
		limit := a.Limit
		if limit <= 0 || limit > r.Config.Tools.OutputBytes {
			limit = r.Config.Tools.OutputBytes
		}
		hash := sha256.New()
		if _, e = io.Copy(hash, contextReader{ctx: ctx, r: f}); e != nil {
			return "", e
		}
		if _, e = f.Seek(int64(a.Offset), io.SeekStart); e != nil {
			return "", e
		}
		data, e := io.ReadAll(io.LimitReader(f, int64(limit)))
		if e != nil {
			return "", e
		}
		return fmt.Sprintf("sha256: %x\nbytes: %d; range: %d:%d\n%s", hash.Sum(nil), info.Size(), a.Offset, a.Offset+len(data), data), nil
	case "search":
		if a.Pattern == "" || a.Offset < 0 {
			return "", fmt.Errorf("pattern required; offset must be nonnegative")
		}
		var b strings.Builder
		matches := 0
		skipped := false
		e = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err = ctx.Err(); err != nil {
				return err
			}
			if err = r.checkAccess(agent, path, false); err != nil {
				skipped = true
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if d.Name() == ".git" || d.Name() == ".argus" {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Size() > 8<<20 {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			if strings.ContainsRune(string(data), 0) {
				return nil
			}
			for i, line := range strings.Split(string(data), "\n") {
				if strings.Contains(line, a.Pattern) {
					matches++
					if matches <= a.Offset {
						continue
					}
					rel, _ := filepath.Rel(r.Root, path)
					entry := fmt.Sprintf("%s:%d:%s\n", rel, i+1, line)
					remaining := r.Config.Tools.OutputBytes - b.Len()
					if len(entry) > remaining {
						b.WriteString(entry[:max(0, remaining)])
						fmt.Fprintf(&b, "\n[line truncated; use read_file for full contents; continue search with offset=%d]\n", matches)
						return fs.SkipAll
					}
					b.WriteString(entry)
					if b.Len() >= r.Config.Tools.OutputBytes {
						fmt.Fprintf(&b, "[limited; continue with offset=%d]\n", matches)
						return fs.SkipAll
					}
				}
			}
			return nil
		})
		if skipped {
			b.WriteString("\n[Skipped files owned by other agents. Use list_agents and request_access to request permission.]\n")
		}
		return b.String(), e
	case "write_file", "patch_file":
		if err := r.checkAccess(agent, p, true); err != nil {
			return "", err
		}
		if a.Path == "" {
			return "", fmt.Errorf("path required")
		}
		if st, err := os.Stat(p); err == nil {
			if !st.Mode().IsRegular() || st.Size() > 8<<20 {
				return "", fmt.Errorf("built-in edits require regular files no larger than 8 MiB")
			}
		}
		data, err := os.ReadFile(p)
		exists := err == nil
		if err != nil && !os.IsNotExist(err) {
			return "", err
		}
		hash := sha256.Sum256(data)
		if (!exists && a.Hash != "new") || (exists && a.Hash != hex.EncodeToString(hash[:])) {
			return "", fmt.Errorf("stale content: read the file again; creation requires expected_sha256='new'")
		}
		result := a.Content
		if name == "patch_file" {
			if !exists || a.Old == "" || strings.Count(string(data), a.Old) != 1 {
				return "", fmt.Errorf("patch old text must match exactly once")
			}
			result = strings.Replace(string(data), a.Old, a.New, 1)
		}
		if err = os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			return "", err
		}
		mode := fs.FileMode(0644)
		if st, err := os.Stat(p); err == nil {
			mode = st.Mode().Perm()
		}
		f, err := os.CreateTemp(filepath.Dir(p), ".argus-edit-*")
		if err != nil {
			return "", err
		}
		tmp := f.Name()
		defer os.Remove(tmp)
		if err = f.Chmod(mode); err == nil {
			_, err = f.WriteString(result)
		}
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return "", err
		}
		if closeErr != nil {
			return "", closeErr
		}
		if err = os.Rename(tmp, p); err != nil {
			return "", err
		}
		return fmt.Sprintf("updated %s (%d bytes)", a.Path, len(result)), nil
	default:
		return "", fmt.Errorf("unknown tool %s", name)
	}
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
