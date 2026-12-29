package runner

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

const (
	codexModelsMaxBytes = 4 << 20
	codexModelsMax      = 24
)

var codexModelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// CodexModels returns the models Codex last listed for this chat's account, in
// Codex's own order. The CLI refreshes the cache itself, so the names follow the
// account's plan without a gopod release. Nil means unknown: the chat has not
// run Codex yet, or the cache is unusable.
//
// The agent container can write this file, so it is untrusted: no symlinks,
// regular files only, bounded size, and only plain model names are returned.
func CodexModels(dataDir, chatFolder string) []string {
	path := filepath.Join(dataDir, "sessions", chatFolder, ".codex", "models_cache.json")
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > codexModelsMaxBytes {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, codexModelsMaxBytes))
	if err != nil {
		return nil
	}
	var cache struct {
		Models []struct {
			Slug       string `json:"slug"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &cache) != nil {
		return nil
	}
	var names []string
	seen := map[string]bool{}
	for _, m := range cache.Models {
		if m.Visibility != "list" || !codexModelName.MatchString(m.Slug) || seen[m.Slug] {
			continue
		}
		seen[m.Slug] = true
		if names = append(names, m.Slug); len(names) == codexModelsMax {
			break
		}
	}
	return names
}
