package model

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"argus/internal/config"
)

type Function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type ToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function Function `json:"function"`
}
type Message struct {
	Role       string          `json:"role"`
	Content    *string         `json:"content,omitempty"`
	Reasoning  json.RawMessage `json:"reasoning_content,omitempty"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

func Text(role, content string) Message { return Message{Role: role, Content: &content} }
func (m Message) Text() string {
	if m.Content == nil {
		return ""
	}
	return *m.Content
}

type Tool struct {
	Type     string         `json:"type"`
	Function ToolDefinition `json:"function"`
}
type ToolDefinition struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters"`
}

func Define(name, description string, properties map[string]any, required ...string) Tool {
	if required == nil {
		required = []string{}
	}
	return Tool{Type: "function", Function: ToolDefinition{Name: name, Description: description, Parameters: map[string]any{"type": "object", "properties": properties, "required": required}}}
}

type Delta struct{ Content, Reasoning string }
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}
type Result struct {
	Message Message
	Usage   Usage
}
type Client struct{ HTTP *http.Client }

func NewClient() *Client { return &Client{HTTP: &http.Client{Timeout: 10 * time.Minute}} }

// Complete keeps provider reasoning distinct from visible text, including null/absent values.
func (c *Client) Complete(ctx context.Context, p config.Model, messages []Message, tools []Tool, onDelta func(Delta)) (result Result, returnErr error) {
	body := map[string]any{}
	for k, v := range p.Parameters {
		body[k] = v
	}
	body["model"] = p.ModelID
	body["messages"] = messages
	body["stream"] = true
	if _, ok := body["max_completion_tokens"]; !ok {
		body["max_tokens"] = p.MaxOutputTokens
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	data, err := json.Marshal(body)
	if err != nil {
		return Result{}, err
	}
	var resp *http.Response
	for attempt := 0; attempt < 3; attempt++ {
		req, e := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(p.BaseURL, "/")+"/chat/completions", bytes.NewReader(data))
		if e != nil {
			return Result{}, e
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		if p.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+p.APIKey)
		}
		resp, err = c.HTTP.Do(req)
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			break
		}
		retry := err != nil
		detail := "request failed"
		delay := time.Duration(attempt+1) * time.Second
		if resp != nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
			resp.Body.Close()
			detail = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, b)
			retry = resp.StatusCode == 429 || resp.StatusCode >= 500
			if n, e := strconv.Atoi(resp.Header.Get("Retry-After")); e == nil && n > 0 {
				delay = min(time.Duration(n)*time.Second, 30*time.Second)
			}
		}
		if err != nil {
			detail = err.Error()
		}
		if p.APIKey != "" {
			detail = strings.ReplaceAll(detail, p.APIKey, "[REDACTED]")
		}
		if !retry || attempt == 2 {
			return Result{}, fmt.Errorf("model: %s", detail)
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(delay):
		}
	}
	defer resp.Body.Close()
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		var v struct {
			Choices []struct {
				Message Message `json:"message"`
				Finish  string  `json:"finish_reason"`
			} `json:"choices"`
			Usage Usage `json:"usage"`
		}
		if err = json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&v); err != nil {
			return Result{}, err
		}
		if len(v.Choices) == 0 {
			return Result{}, fmt.Errorf("model: empty choices")
		}
		r := Result{Message: v.Choices[0].Message, Usage: v.Usage}
		if onDelta != nil {
			var reasoning string
			_ = json.Unmarshal(r.Message.Reasoning, &reasoning)
			onDelta(Delta{Content: r.Message.Text(), Reasoning: reasoning})
		}
		return r, validate(r.Message, v.Choices[0].Finish)
	}
	r := Result{Message: Message{Role: "assistant"}}
	var content, reasoning strings.Builder
	contentSeen, reasonSeen, reasonNull := false, false, false
	calls := map[int]*ToolCall{}
	finish := ""
	done := false
	// Retain streamed output even when the connection or a later event fails.
	assemble := func() {
		if contentSeen {
			s := content.String()
			r.Message.Content = &s
		}
		if reasonSeen {
			if reasonNull {
				r.Message.Reasoning = json.RawMessage("null")
			} else {
				r.Message.Reasoning, _ = json.Marshal(reasoning.String())
			}
		}
		r.Message.ToolCalls = nil
		for i := 0; i <= 1024; i++ {
			if tc := calls[i]; tc != nil {
				r.Message.ToolCalls = append(r.Message.ToolCalls, *tc)
			}
		}
	}
	defer func() { assemble(); result = r }()
	consume := func(payload string) error {
		if payload == "[DONE]" {
			done = true
			return nil
		}
		var chunk struct {
			Error   json.RawMessage `json:"error"`
			Choices []struct {
				Index  int     `json:"index"`
				Finish *string `json:"finish_reason"`
				Delta  struct {
					Content   *string         `json:"content"`
					Reasoning json.RawMessage `json:"reasoning_content"`
					ToolCalls []struct {
						Index    int      `json:"index"`
						ID       string   `json:"id"`
						Type     string   `json:"type"`
						Function Function `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage Usage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return fmt.Errorf("model: malformed stream: %w", err)
		}
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			return fmt.Errorf("model: stream returned an error")
		}
		if chunk.Usage.TotalTokens > 0 || chunk.Usage.PromptTokens > 0 {
			r.Usage = chunk.Usage
		}
		for _, ch := range chunk.Choices {
			if ch.Index != 0 {
				continue
			}
			if ch.Finish != nil {
				finish = *ch.Finish
			}
			d := Delta{}
			if ch.Delta.Content != nil {
				contentSeen = true
				d.Content = *ch.Delta.Content
				content.WriteString(d.Content)
			}
			if len(ch.Delta.Reasoning) > 0 {
				if string(ch.Delta.Reasoning) == "null" {
					if !reasonSeen {
						reasonNull = true
					}
				} else {
					if err := json.Unmarshal(ch.Delta.Reasoning, &d.Reasoning); err != nil {
						return fmt.Errorf("model: reasoning_content must be string or null")
					}
					reasoning.WriteString(d.Reasoning)
					reasonNull = false
				}
				reasonSeen = true
			}
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Index < 0 || tc.Index > 1024 {
					return fmt.Errorf("model: invalid tool index")
				}
				v := calls[tc.Index]
				if v == nil {
					v = &ToolCall{}
					calls[tc.Index] = v
				}
				v.ID += tc.ID
				if tc.Type != "" {
					v.Type = tc.Type
				}
				v.Function.Name += tc.Function.Name
				v.Function.Arguments += tc.Function.Arguments
			}
			if onDelta != nil {
				onDelta(d)
			}
		}
		return nil
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 65536), 8<<20)
	var event []string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(event) > 0 {
				if err = consume(strings.Join(event, "\n")); err != nil {
					return r, err
				}
				event = nil
				if done {
					break
				}
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			event = append(event, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err = scanner.Err(); err != nil {
		return r, err
	}
	if len(event) > 0 {
		if err = consume(strings.Join(event, "\n")); err != nil {
			return r, err
		}
	}
	assemble()
	for i := 0; i < len(calls); i++ {
		if _, ok := calls[i]; !ok {
			return r, fmt.Errorf("model: missing tool index")
		}
	}
	return r, validate(r.Message, finish)
}
func validate(m Message, finish string) error {
	if finish != "stop" && finish != "tool_calls" {
		return fmt.Errorf("model: incomplete response (finish_reason=%q); no tools executed", finish)
	}
	seen := map[string]bool{}
	for _, t := range m.ToolCalls {
		if t.ID == "" || t.Type != "function" || t.Function.Name == "" || !json.Valid([]byte(t.Function.Arguments)) || seen[t.ID] {
			return fmt.Errorf("model: invalid tool call")
		}
		seen[t.ID] = true
	}
	if len(m.ToolCalls) == 0 && m.Text() == "" {
		return fmt.Errorf("model: response has no answer or tools")
	}
	return nil
}

// Estimate uses one token per UTF-8 byte plus structural overhead as a conservative fallback.
func Estimate(messages []Message, tools []Tool) int {
	b, _ := json.Marshal(messages)
	t, _ := json.Marshal(tools)
	return len(b) + len(t) + 256
}
