package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const valid = `models:
  local:
    base_url: http://localhost:8000/v1
    api_key: literal-yaml-key
    model_id: example-model
    context_window: 32000
    max_output_tokens: 4096
agents:
  orchestrator: local
tools:
  shell_timeout: 3m
`

func TestYAMLOnlyAndDefaults(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "environment-must-not-win")
	t.Setenv("OPENAI_BASE_URL", "https://wrong.invalid")
	root := t.TempDir()
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path, root)
	if err != nil {
		t.Fatal(err)
	}
	if c.Models["local"].APIKey != "literal-yaml-key" || c.Agents.Worker != "local" || c.Context.Model != "local" || c.Agents.MaxWorkers != 4 || c.Tools.ShellTimeout != 3*time.Minute {
		t.Fatalf("unexpected config: %+v", c)
	}
	if c.Storage.Path != filepath.Join(root, ".argus/state.db") {
		t.Fatal(c.Storage.Path)
	}
}
func TestInvalidConfig(t *testing.T) {
	for name, content := range map[string]string{
		"unknown":            valid + "unknown: true\n",
		"unknown model":      strings.Replace(valid, "orchestrator: local", "orchestrator: absent", 1),
		"window":             strings.Replace(valid, "context_window: 32000", "context_window: 1000", 1),
		"multiple documents": valid + "---\nmodels: {}\n",
		"reserved":           strings.Replace(valid, "    model_id:", "    parameters: {messages: []}\n    model_id:", 1),
		"endpoint":           strings.Replace(valid, "http://localhost:8000/v1", "file:///tmp/model", 1),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			_ = os.WriteFile(path, []byte(content), 0600)
			if _, err := Load(path, t.TempDir()); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}
