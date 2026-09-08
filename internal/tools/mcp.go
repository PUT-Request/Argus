package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"sync"
	"time"

	"argus/internal/config"
	"argus/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type remoteTool struct {
	session    *mcp.ClientSession
	name       string
	definition model.Tool
	timeout    time.Duration
}
type MCPManager struct {
	mu        sync.RWMutex
	servers   map[string]config.MCP
	root      string
	tools     map[string]remoteTool
	sessions  []*mcp.ClientSession
	connected bool
}

func NewMCP(servers map[string]config.MCP, root string) *MCPManager {
	return &MCPManager{servers: servers, root: root, tools: map[string]remoteTool{}}
}

type headersTransport struct{ headers map[string]string }

func (h headersTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header = r.Header.Clone()
	for k, v := range h.headers {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}
func (m *MCPManager) Connect(ctx context.Context, report func(string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.connected {
		return
	}
	m.connected = true
	names := make([]string, 0, len(m.servers))
	for n := range m.servers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		s := m.servers[name]
		client := mcp.NewClient(&mcp.Implementation{Name: "argus", Version: "0.1.0"}, nil)
		var transport mcp.Transport
		if s.Transport == "stdio" {
			cmd := exec.Command(s.Command, s.Args...)
			cmd.Dir = m.root
			cmd.Env = os.Environ()
			for k, v := range s.Env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			transport = &mcp.CommandTransport{Command: cmd}
		} else {
			transport = &mcp.StreamableClientTransport{Endpoint: s.URL, HTTPClient: &http.Client{Transport: headersTransport{headers: s.Headers}}}
		}
		connectCtx, cancel := context.WithTimeout(ctx, s.Timeout)
		session, err := client.Connect(connectCtx, transport, nil)
		if err != nil {
			cancel()
			report(fmt.Sprintf("MCP %s: connection failed", name))
			continue
		}
		var discovered []remoteTool
		for tool, err := range session.Tools(connectCtx, nil) {
			if err != nil {
				report(fmt.Sprintf("MCP %s: discovery failed", name))
				discovered = nil
				break
			}
			hash := sha256.Sum256([]byte(name + "\x00" + tool.Name))
			wire := fmt.Sprintf("mcp_%x", hash[:12])
			discovered = append(discovered, remoteTool{session: session, name: tool.Name, timeout: s.Timeout, definition: model.Tool{Type: "function", Function: model.ToolDefinition{Name: wire, Description: name + "/" + tool.Name + ": " + tool.Description, Parameters: tool.InputSchema}}})
		}
		cancel()
		m.sessions = append(m.sessions, session)
		for _, t := range discovered {
			m.tools[t.definition.Function.Name] = t
		}
		report(fmt.Sprintf("MCP %s: %d tools connected", name, len(discovered)))
	}
}
func (m *MCPManager) Definitions() []model.Tool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var defs []model.Tool
	for _, t := range m.tools {
		defs = append(defs, t.definition)
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].Function.Name < defs[j].Function.Name })
	return defs
}
func (m *MCPManager) Call(ctx context.Context, name string, args json.RawMessage) (string, error) {
	m.mu.RLock()
	t, ok := m.tools[name]
	m.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("MCP tool unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	result, err := t.session.CallTool(ctx, &mcp.CallToolParams{Name: t.name, Arguments: args})
	if err != nil {
		return "", fmt.Errorf("MCP call failed; effects may be uncertain")
	}
	b, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	if result.IsError {
		return string(b), fmt.Errorf("MCP tool reported an error")
	}
	return string(b), nil
}
func (m *MCPManager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		_ = s.Close()
	}
	m.sessions = nil
	m.tools = map[string]remoteTool{}
	m.connected = false
}
