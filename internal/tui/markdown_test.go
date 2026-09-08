package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestMarkdownAndLiteralToolOutput(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	m := testModel(t)
	input := "# Heading\n\n**bold** and *italic* with `code`\n\n- first item\n- second item\n\n| Name | State |\n| --- | --- |\n| worker | ready |\n\n```go\nfmt.Println(\"hello\")\n```\n\n[Docs](https://example.com)"
	out := m.renderRecord("message", input)
	for _, want := range []string{"Heading", "bold", "italic", "first item", "worker", "ready", "fmt.Println", "Docs", "https://example.com"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	for _, raw := range []string{"**bold**", "```go", "| --- |"} {
		if strings.Contains(out, raw) {
			t.Errorf("unrendered Markdown %q", raw)
		}
	}
	if ansi.Strip(out) != out {
		t.Fatal("NO_COLOR emitted escape sequences")
	}
	if got := m.renderRecord("tool_result", input); got != input {
		t.Fatal("tool output interpreted as Markdown")
	}
	if got := m.renderRecord("reasoning", input); got != out {
		t.Fatal("reasoning rendering differs")
	}
	if got := m.renderRecord("agent_message", input); got != out {
		t.Fatal("team message rendering differs")
	}
}

func TestMarkdownResizeAndIncompleteStream(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := testModel(t)
	source := strings.Repeat("A sentence with words. ", 10)
	m.view.SetWidth(60)
	wide := m.renderMarkdown(source)
	m.view.SetWidth(25)
	narrow := m.renderMarkdown(source)
	if wide == narrow {
		t.Fatal("resize did not rewrap Markdown")
	}
	for _, line := range strings.Split(narrow, "\n") {
		if ansi.StringWidth(line) > 25 {
			t.Fatalf("line exceeds viewport: %q", line)
		}
	}
	if got := m.renderMarkdown("```go\nfmt.Println(\"stream"); !strings.Contains(ansi.Strip(got), "fmt.Println") {
		t.Fatal("incomplete code fence disappeared")
	}
	if got := m.renderMarkdown("hello\x1b[2J world"); strings.Contains(got, "\x1b[2J") {
		t.Fatal("model terminal control escaped sanitization")
	}
}
