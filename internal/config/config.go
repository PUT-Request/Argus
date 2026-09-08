package config

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Model struct {
	BaseURL         string         `yaml:"base_url"`
	APIKey          string         `yaml:"api_key"`
	ModelID         string         `yaml:"model_id"`
	ContextWindow   int            `yaml:"context_window"`
	MaxOutputTokens int            `yaml:"max_output_tokens"`
	Parameters      map[string]any `yaml:"parameters"`
}
type MCP struct {
	Transport string            `yaml:"transport"`
	Command   string            `yaml:"command"`
	Args      []string          `yaml:"args"`
	Env       map[string]string `yaml:"env"`
	URL       string            `yaml:"url"`
	Headers   map[string]string `yaml:"headers"`
	Timeout   time.Duration     `yaml:"timeout"`
}
type Config struct {
	Models map[string]Model `yaml:"models"`
	Agents struct {
		Orchestrator string `yaml:"orchestrator"`
		Worker       string `yaml:"worker"`
		MaxWorkers   int    `yaml:"max_workers"`
		MaxTurns     int    `yaml:"max_turns"`
	} `yaml:"agents"`
	Context struct {
		Model         string  `yaml:"model"`
		Trigger       float64 `yaml:"trigger"`
		SummaryTokens int     `yaml:"summary_tokens"`
		KeepTurns     int     `yaml:"keep_turns"`
	} `yaml:"context"`
	Tools struct {
		ShellTimeout time.Duration `yaml:"shell_timeout"`
		OutputBytes  int           `yaml:"output_bytes"`
	} `yaml:"tools"`
	MCP     map[string]MCP `yaml:"mcp"`
	Storage struct {
		Path string `yaml:"path"`
	} `yaml:"storage"`
}

func Load(path, workspace string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w (copy config.example.yaml and fill in your model)", err)
	}
	defer f.Close()
	c := &Config{}
	c.Agents.MaxWorkers = 4
	c.Agents.MaxTurns = 100
	c.Context.Trigger = .8
	c.Context.SummaryTokens = 4096
	c.Context.KeepTurns = 4
	c.Tools.ShellTimeout = 2 * time.Minute
	c.Tools.OutputBytes = 65536
	c.Storage.Path = ".argus/state.db"
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err = d.Decode(c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	var extra any
	if err = d.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("config: expected one YAML document")
	}
	if c.Agents.Worker == "" {
		c.Agents.Worker = c.Agents.Orchestrator
	}
	if c.Context.Model == "" {
		c.Context.Model = c.Agents.Orchestrator
	}
	for _, name := range []string{c.Agents.Orchestrator, c.Agents.Worker, c.Context.Model} {
		if _, ok := c.Models[name]; !ok {
			return nil, fmt.Errorf("config: unknown model profile %q", name)
		}
	}
	for name, m := range c.Models {
		u, e := url.Parse(m.BaseURL)
		if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return nil, fmt.Errorf("config: invalid base_url for %s", name)
		}
		if strings.TrimSpace(m.ModelID) == "" || m.ContextWindow < 1024 || m.MaxOutputTokens < 1 || m.MaxOutputTokens >= m.ContextWindow {
			return nil, fmt.Errorf("config: %s needs model_id and valid context/output limits", name)
		}
		for _, k := range []string{"model", "messages", "tools", "tool_choice", "stream", "n", "base_url", "api_key", "max_tokens"} {
			if _, ok := m.Parameters[k]; ok {
				return nil, fmt.Errorf("config: parameter %s is runtime-owned", k)
			}
		}
		if value, ok := m.Parameters["max_completion_tokens"]; ok {
			limit, ok := value.(int)
			if !ok || limit < 1 || limit > m.MaxOutputTokens {
				return nil, fmt.Errorf("config: %s max_completion_tokens must be a positive integer at most max_output_tokens", name)
			}
		}
	}
	if c.Agents.MaxWorkers < 1 || c.Agents.MaxTurns < 1 || c.Context.Trigger <= 0 || c.Context.Trigger >= 1 || c.Context.SummaryTokens < 1 || c.Context.KeepTurns < 1 || c.Tools.ShellTimeout <= 0 || c.Tools.OutputBytes < 1024 {
		return nil, fmt.Errorf("config: invalid runtime limits")
	}
	for name, s := range c.MCP {
		if s.Timeout == 0 {
			s.Timeout = 30 * time.Second
		}
		if s.Timeout < 0 {
			return nil, fmt.Errorf("config: invalid MCP timeout")
		}
		if (s.Transport == "stdio" && s.Command == "") || (s.Transport == "http" && s.URL == "") || (s.Transport != "stdio" && s.Transport != "http") {
			return nil, fmt.Errorf("config: invalid MCP server %s", name)
		}
		c.MCP[name] = s
	}
	if !filepath.IsAbs(c.Storage.Path) {
		c.Storage.Path = filepath.Join(workspace, c.Storage.Path)
	}
	return c, nil
}
