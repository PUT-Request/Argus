package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"argus/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func fixtureServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	s.AddTool(&mcp.Tool{Name: "echo", Description: "Echo text", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []string{"text"}}}, func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var a struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(r.Params.Arguments, &a); err != nil {
			return nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo: " + a.Text}}}, nil
	})
	return s
}
func TestMCPStdioHelper(t *testing.T) {
	if os.Getenv("ARGUS_MCP_TEST_HELPER") != "1" {
		return
	}
	if err := fixtureServer().Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}
func TestMCPTransportsAndPlanDenial(t *testing.T) {
	s := fixtureServer()
	handler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server { return s }, nil)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") != "configured" {
			t.Error("YAML header missing")
		}
		handler.ServeHTTP(w, r)
	}))
	defer httpServer.Close()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, server := range []config.MCP{{Transport: "http", URL: httpServer.URL, Headers: map[string]string{"X-Test": "configured"}, Timeout: 3 * time.Second}, {Transport: "stdio", Command: executable, Args: []string{"-test.run=^TestMCPStdioHelper$"}, Env: map[string]string{"ARGUS_MCP_TEST_HELPER": "1"}, Timeout: 3 * time.Second}} {
		t.Run(server.Transport, func(t *testing.T) {
			r := testRegistry(t)
			r.MCP = NewMCP(map[string]config.MCP{"fixture": server}, r.Root)
			defer r.MCP.Close()
			r.MCP.Connect(context.Background(), func(s string) { t.Log(s) })
			defs := r.MCP.Definitions()
			if len(defs) != 1 {
				t.Fatalf("discovered %d tools", len(defs))
			}
			result, err := r.Execute(context.Background(), "a", defs[0].Function.Name, `{"text":"hello"}`, nil)
			if err != nil || !strings.Contains(result, "echo: hello") {
				t.Fatalf("%s %v", result, err)
			}
			r.SetMode(Plan)
			if _, err = r.Execute(context.Background(), "a", defs[0].Function.Name, `{"text":"denied"}`, nil); err == nil {
				t.Fatal("Plan allowed MCP")
			}
			r.MCP.Close()
			if _, err = r.MCP.Call(context.Background(), defs[0].Function.Name, json.RawMessage(`{}`)); err == nil {
				t.Fatal("disconnected tool accepted")
			}
		})
	}
}
