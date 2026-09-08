package tui

import (
	"crypto/sha256"
	"os"
	"strings"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/styles"
	"github.com/charmbracelet/x/ansi"
)

// The cache is bounded by rendered bytes as well as entries. Stream revisions
// cannot accumulate indefinitely, and resizing invalidates wrapped output.
type markdownRenderer struct {
	width    int
	plain    bool
	renderer *glamour.TermRenderer
	cache    map[[32]byte]string
	bytes    int
}

func (m *Model) renderRecord(kind, text string) string {
	switch kind {
	case "user", "message", "incomplete", "reasoning", "incomplete_reasoning", "summary", "agent_message":
		return m.renderMarkdown(text)
	default:
		return clean(text)
	}
}

func (m *Model) renderMarkdown(text string) string {
	text = clean(text)
	width := max(1, m.view.Width())
	plain := os.Getenv("NO_COLOR") != ""
	c := &m.markdown
	if c.renderer == nil || c.width != width || c.plain != plain {
		style := styles.DarkStyleConfig
		margin := uint(0)
		style.Document.Margin = &margin
		style.Document.BlockPrefix = ""
		style.Document.BlockSuffix = ""
		r, err := glamour.NewTermRenderer(glamour.WithStyles(style), glamour.WithWordWrap(width))
		if err != nil {
			return text
		}
		*c = markdownRenderer{width: width, plain: plain, renderer: r, cache: make(map[[32]byte]string)}
	}
	key := sha256.Sum256([]byte(text))
	if rendered, ok := c.cache[key]; ok {
		return rendered
	}
	rendered, err := c.renderer.Render(text)
	if err != nil {
		return text
	}
	rendered = strings.Trim(rendered, "\n")
	if plain {
		rendered = ansi.Strip(rendered)
	}
	const byteLimit = 2 << 20
	if len(c.cache) >= 512 || c.bytes+len(rendered) > byteLimit {
		c.cache = make(map[[32]byte]string)
		c.bytes = 0
	}
	if len(rendered) <= byteLimit {
		c.cache[key] = rendered
		c.bytes += len(rendered)
	}
	return rendered
}
