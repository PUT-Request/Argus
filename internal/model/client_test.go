package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"argus/internal/config"
)

func TestReasoningRoundTripStream(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v1/chat/completions" {
			t.Error(r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("missing authorization")
		}
		var req struct {
			Messages []Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if calls == 2 {
			if got := string(req.Messages[1].Reasoning); got != `"think 🧠 twice"` {
				t.Errorf("reasoning lost: %s", got)
			}
			if req.Messages[2].ToolCallID != "call_1" {
				t.Error("tool call association lost")
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if calls == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"think 🧠\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\" twice\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"pa\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"th\\\":\\\"a.go\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Done\"},\"finish_reason\":\"stop\"}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	p := config.Model{BaseURL: server.URL + "/v1", APIKey: "secret", ModelID: "test", MaxOutputTokens: 100}
	c := NewClient()
	messages := []Message{Text("user", "Read a.go")}
	result, err := c.Complete(context.Background(), p, messages, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Message.ToolCalls[0].Function.Arguments; got != `{"path":"a.go"}` {
		t.Fatal(got)
	}
	reply := Text("tool", "contents")
	reply.ToolCallID = "call_1"
	messages = append(messages, result.Message, reply)
	if _, err = c.Complete(context.Background(), p, messages, nil, nil); err != nil {
		t.Fatal(err)
	}
}
func TestReasoningPresence(t *testing.T) {
	for _, raw := range []string{`{"role":"assistant","content":"ok"}`, `{"role":"assistant","content":"ok","reasoning_content":null}`, `{"role":"assistant","content":"ok","reasoning_content":""}`, `{"role":"assistant","content":"ok","reasoning_content":"a\\b\n雪"}`} {
		var m Message
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(m)
		var n Message
		_ = json.Unmarshal(b, &n)
		if string(m.Reasoning) != string(n.Reasoning) {
			t.Fatalf("%s -> %s", raw, b)
		}
	}
}
func TestIncompleteAndInvalidStreams(t *testing.T) {
	for _, data := range []string{
		`data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n",
		"data: invalid json\n\n",
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"x","type":"function","function":{"name":"shell","arguments":"{"}}]},"finish_reason":"tool_calls"}]}` + "\n\n",
		`data: {"choices":[{"delta":{"content":"cut"},"finish_reason":"length"}]}` + "\n\n",
	} {
		t.Run(data[:min(30, len(data))], func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, data)
			}))
			defer s.Close()
			_, err := NewClient().Complete(context.Background(), config.Model{BaseURL: s.URL, ModelID: "m"}, nil, nil, nil)
			if err == nil {
				t.Fatal("incomplete/malformed stream accepted")
			}
		})
	}
}
func TestHTTPErrorRedactsKey(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "bad key supersecret", 401) }))
	defer s.Close()
	_, err := NewClient().Complete(context.Background(), config.Model{BaseURL: s.URL, APIKey: "supersecret"}, nil, nil, nil)
	if err == nil || strings.Contains(err.Error(), "supersecret") {
		t.Fatal(err)
	}
}

// An SSE response ends at [DONE], even if the server keeps the connection open.
func TestStreamDoneWithoutEOF(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r, err := NewClient().Complete(ctx, config.Model{BaseURL: s.URL}, nil, nil, nil)
	if err != nil || r.Message.Text() != "ok" {
		t.Fatalf("did not finish at DONE: %q, %v", r.Message.Text(), err)
	}
}

func TestStreamFailureRetainsPartialMessage(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\",\"reasoning_content\":\"thinking\"}}]}\n\ndata: broken\n\n")
	}))
	defer s.Close()
	r, err := NewClient().Complete(context.Background(), config.Model{BaseURL: s.URL}, nil, nil, nil)
	if err == nil || r.Message.Text() != "partial" || string(r.Message.Reasoning) != `"thinking"` {
		t.Fatalf("partial message lost: %+v, %v", r.Message, err)
	}
}

func TestStreamEmptyReasoningFollowedByNull(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"reasoning_content\":null,\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer s.Close()
	r, err := NewClient().Complete(context.Background(), config.Model{BaseURL: s.URL}, nil, nil, nil)
	if err != nil || string(r.Message.Reasoning) != `""` {
		t.Fatalf("empty reasoning became null: %s, %v", r.Message.Reasoning, err)
	}
}
