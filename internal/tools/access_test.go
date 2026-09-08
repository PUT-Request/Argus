package tools

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPeerReadWritePermissions(t *testing.T) {
	r := testRegistry(t)
	if err := r.Claim("a", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Claim("b", []string{"b"}); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Join(r.Root, "b"), 0755)
	_ = os.WriteFile(filepath.Join(r.Root, "b", "file"), []byte("private needle"), 0644)
	_ = os.WriteFile(filepath.Join(r.Root, "public"), []byte("public needle"), 0644)
	if _, err := invoke(r, "a", "read_file", map[string]any{"path": "b/file"}); err == nil || !strings.Contains(err.Error(), "request_access") {
		t.Fatal("peer read did not require approval", err)
	}
	if _, err := invoke(r, "a", "read_file", map[string]any{"path": "public"}); err != nil {
		t.Fatal(err)
	}
	out, err := invoke(r, "a", "search", map[string]any{"path": ".", "pattern": "needle"})
	if err != nil || strings.Contains(out, "private needle") || !strings.Contains(out, "public needle") {
		t.Fatal("search bypassed ownership", out, err)
	}
	owner, path, err := r.Owner("b/file")
	if err != nil || owner != "b" {
		t.Fatal(owner, path, err)
	}
	if err = r.GrantAccess(Grant{Owner: "a", Agent: "a", Path: path, Permission: "write"}); err == nil {
		t.Fatal("non-owner granted access")
	}
	if err = r.GrantAccess(Grant{Owner: "b", Agent: "a", Path: path, Permission: "read"}); err != nil {
		t.Fatal(err)
	}
	if _, err = invoke(r, "a", "read_file", map[string]any{"path": "b/file"}); err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("private needle")))
	args := map[string]any{"path": "b/file", "content": "changed", "expected_sha256": hash}
	if _, err = invoke(r, "a", "write_file", args); err == nil {
		t.Fatal("read grant permitted write")
	}
	if err = r.GrantAccess(Grant{Owner: "b", Agent: "a", Path: path, Permission: "write"}); err != nil {
		t.Fatal(err)
	}
	r.SetMode(Plan)
	if _, err = invoke(r, "a", "write_file", args); err == nil {
		t.Fatal("grant bypassed Plan")
	}
	r.SetMode(Unrestricted)
	if _, err = invoke(r, "a", "write_file", args); err != nil {
		t.Fatal(err)
	}
	if _, err = invoke(r, "a", "write_file", args); err == nil {
		t.Fatal("grant bypassed stale hash check")
	}
	if owner, _, _ = r.Owner("b/file"); owner != "b" {
		t.Fatal("grant transferred ownership")
	}
}
func TestCanonicalPeerScopeAndGrantCommitFailure(t *testing.T) {
	r := testRegistry(t)
	_ = os.MkdirAll(filepath.Join(r.Root, "owned"), 0755)
	_ = os.WriteFile(filepath.Join(r.Root, "owned", "file"), []byte("data"), 0644)
	_ = os.Symlink(filepath.Join(r.Root, "owned"), filepath.Join(r.Root, "alias"))
	_ = r.Claim("owner", []string{"owned"})
	_ = r.Claim("reader", nil)
	if _, err := invoke(r, "reader", "read_file", map[string]any{"path": "alias/file"}); err == nil {
		t.Fatal("symlink bypassed ownership")
	}
	_, path, _ := r.Owner("owned/file")
	err := r.CommitGrant(Grant{Owner: "owner", Agent: "reader", Path: path, Permission: "write"}, func() error { return context.Canceled })
	if err == nil {
		t.Fatal("failed commit accepted")
	}
	if _, err = invoke(r, "reader", "read_file", map[string]any{"path": "owned/file"}); err == nil {
		t.Fatal("failed commit granted access")
	}
}
