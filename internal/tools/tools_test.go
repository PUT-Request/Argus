package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"argus/internal/config"
)

func testRegistry(t *testing.T) *Registry {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := &config.Config{}
	c.Tools.OutputBytes = 4096
	c.Tools.ShellTimeout = time.Second
	return New(root, c)
}
func invoke(r *Registry, agent, name string, args map[string]any) (string, error) {
	b, _ := json.Marshal(args)
	return r.Execute(context.Background(), agent, name, string(b), nil)
}
func TestModesAndSymlinks(t *testing.T) {
	r := testRegistry(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(r.Root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "not-created"), filepath.Join(r.Root, "dangling")); err != nil {
		t.Fatal(err)
	}
	r.SetMode(Restricted)
	for _, path := range []string{filepath.Join(outside, "secret"), "escape/secret", "escape/new/file", "dangling/file"} {
		if _, err := r.Path(path); err == nil {
			t.Fatalf("allowed %s", path)
		}
	}
	if _, err := invoke(r, "root", "write_file", map[string]any{"path": "inside", "content": "ok", "expected_sha256": "new"}); err != nil {
		t.Fatal(err)
	}
	r.SetMode(Plan)
	for _, name := range []string{"write_file", "patch_file", "shell", "mcp_unknown"} {
		if _, err := invoke(r, "worker", name, map[string]any{}); err == nil {
			t.Fatalf("Plan allowed %s", name)
		}
	}
	if _, err := invoke(r, "worker", "read_file", map[string]any{"path": "inside"}); err != nil {
		t.Fatal(err)
	}
	for _, d := range r.Definitions() {
		if !IsRead(d.Function.Name) {
			t.Fatal("Plan advertised mutation")
		}
	}
	r.SetMode(Unrestricted)
	if _, err := r.Path(filepath.Join(outside, "secret")); err != nil {
		t.Fatal(err)
	}
}
func TestOwnershipAndStaleWrites(t *testing.T) {
	r := testRegistry(t)
	if err := r.Claim("a", []string{"pkg"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Claim("b", []string{"pkg/file.go"}); err == nil {
		t.Fatal("overlapping ownership allowed")
	}
	args := map[string]any{"path": "pkg/file.go", "content": "one", "expected_sha256": "new"}
	if _, err := invoke(r, "root", "write_file", args); err == nil {
		t.Fatal("root overwrote owned file")
	}
	if _, err := invoke(r, "a", "write_file", args); err != nil {
		t.Fatal(err)
	}
	args["content"] = "two"
	if _, err := invoke(r, "a", "write_file", args); err == nil {
		t.Fatal("stale write accepted")
	}
	hash := sha256.Sum256([]byte("one"))
	if _, err := invoke(r, "a", "patch_file", map[string]any{"path": "pkg/file.go", "old": "one", "new": "two", "expected_sha256": fmt.Sprintf("%x", hash)}); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(r, "a", "write_file", map[string]any{"path": "unassigned", "content": "x", "expected_sha256": "new"}); err == nil {
		t.Fatal("worker edited unassigned scope")
	}
	r.Release("a")
	if err := r.Claim("b", []string{"pkg"}); err != nil {
		t.Fatal(err)
	}
}
func TestConcurrentCompareAndSwap(t *testing.T) {
	r := testRegistry(t)
	if err := os.WriteFile(filepath.Join(r.Root, "f"), []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("old"))
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := invoke(r, "root", "write_file", map[string]any{"path": "f", "content": "new", "expected_sha256": fmt.Sprintf("%x", hash)})
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("%d writers won", success)
	}
}
func TestShellCancellationAndOutputLimit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() { <-started; cancel() }()
	before := time.Now()
	out, err := runShell(ctx, t.TempDir(), "echo started; sleep 20", time.Minute, 100, func(s string) {
		select {
		case <-started:
		default:
			close(started)
		}
	})
	if err == nil || !strings.Contains(out, "started") || time.Since(before) > 4*time.Second {
		t.Fatalf("cancel failed: %s %v", out, err)
	}
	out, err = runShell(context.Background(), t.TempDir(), "printf '1234567890'", time.Second, 5, nil)
	if err != nil || !strings.HasPrefix(out, "12345\n[output limited") {
		t.Fatalf("%q %v", out, err)
	}
}

func TestSearchBoundsLongMatchingLine(t *testing.T) {
	r := testRegistry(t)
	if err := os.WriteFile(filepath.Join(r.Root, "large.txt"), []byte("needle"+strings.Repeat("x", 1<<20)), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := invoke(r, "root", "search", map[string]any{"pattern": "needle"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > r.Config.Tools.OutputBytes+128 || !strings.Contains(out, "line truncated") || !strings.Contains(out, "offset=1") {
		t.Fatalf("search did not bound oversized matching line: %d bytes", len(out))
	}
}

func TestReadFileRejectsFIFOWithoutBlocking(t *testing.T) {
	r := testRegistry(t)
	path := filepath.Join(r.Root, "pipe")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := invoke(r, "root", "read_file", map[string]any{"path": "pipe"})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("accepted FIFO")
		}
	case <-time.After(time.Second):
		// Release a blocked open so the regression does not leak a goroutine.
		fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_NONBLOCK, 0)
		if err == nil {
			defer syscall.Close(fd)
		}
		t.Fatal("read_file blocked opening FIFO")
	}
}
