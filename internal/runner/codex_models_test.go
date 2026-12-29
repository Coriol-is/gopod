package runner

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCodexModels(t *testing.T) {
	data := t.TempDir()
	dir := filepath.Join(data, "sessions", "owner", ".codex")
	path := filepath.Join(dir, "models_cache.json")
	if got := CodexModels(data, "owner"); got != nil {
		t.Fatalf("missing cache: %v", got)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	valid := `{"client_version":"0.180.0","models":[
		{"slug":"gpt-reserve","visibility":"hide"},
		{"slug":"gpt-6-luna","visibility":"list"},
		{"slug":"gpt-5.6-luna","visibility":"list"},
		{"slug":"gpt-6-luna","visibility":"list"},
		{"slug":"bad name\n","visibility":"list"},
		{"slug":"--flag","visibility":"list"}]}`
	write(path, valid)
	if got := CodexModels(data, "owner"); !slices.Equal(got, []string{"gpt-6-luna", "gpt-5.6-luna"}) {
		t.Fatalf("listed models: %v", got)
	}
	if got := CodexModels(data, "other"); got != nil {
		t.Fatalf("another chat's cache leaked: %v", got)
	}
	write(path, `{"models":`)
	if got := CodexModels(data, "owner"); got != nil {
		t.Fatalf("broken cache: %v", got)
	}
	outside := filepath.Join(data, "outside.json")
	write(outside, valid)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if got := CodexModels(data, "owner"); got != nil {
		t.Fatalf("symlink followed: %v", got)
	}
}
