package transcribe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/xiaotianxt/tg/internal/env"
	"github.com/xiaotianxt/tg/internal/paths"
)

// cache keeps one private file per transcribed message, so the CLI and a
// running server can share it without locking.
type cache struct{ dir string }

type entry struct {
	Text  string `json:"text"`
	Model string `json:"model,omitempty"`
}

func cacheOf(e env.Env) cache { return cache{filepath.Join(e.StateDir, "asr")} }

// cacheKey names a message without revealing the chat in the file name.
func cacheKey(account, chat string, v Voice) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d\x00%d", account, chat, v.LocalID, v.CreateTime))
	return hex.EncodeToString(sum[:])
}

func (c cache) path(key string) string { return filepath.Join(c.dir, key+".json") }

func (c cache) get(key string) (entry, bool, error) {
	data, err := os.ReadFile(c.path(key))
	if errors.Is(err, fs.ErrNotExist) {
		return entry{}, false, nil
	}
	if err != nil {
		return entry{}, false, err
	}
	var en entry
	if err := json.Unmarshal(data, &en); err != nil {
		return entry{}, false, fmt.Errorf("voice transcript %s: %w", c.path(key), err)
	}
	return en, true, nil
}

func (c cache) put(key string, en entry) error {
	if err := paths.EnsurePrivateDir(c.dir); err != nil {
		return err
	}
	data, err := json.Marshal(en)
	if err != nil {
		return err
	}
	// CreateTemp files are 0600; the rename keeps readers from seeing half
	// a file.
	f, err := os.CreateTemp(c.dir, ".tmp-*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), c.path(key))
	}
	if err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return nil
}

// CachedCount is how many transcripts are stored.
func CachedCount(e env.Env) (int, error) {
	files, err := os.ReadDir(cacheOf(e).dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".json") {
			n++
		}
	}
	return n, err
}
