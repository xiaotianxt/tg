package transcribe

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/xiaotianxt/tg/internal/env"
	"github.com/xiaotianxt/tg/internal/logx"
	"github.com/xiaotianxt/tg/internal/store"
	"github.com/xiaotianxt/tg/internal/voice"
)

// Transcripts looks up stored transcripts for searches; it never asks the
// server. It lists the cache once, so checking a message without a
// transcript costs no file access. The nil value has none.
type Transcripts struct {
	cache   cache
	account string
	stored  map[string]bool
}

// Stored returns the transcripts stored now for the account st reads. A
// cache problem is logged and leaves transcripts out: it must not stop a
// search of everything else.
func Stored(e env.Env, st *store.Store) *Transcripts {
	t := &Transcripts{cache: cacheOf(e), account: st.AccountUsername(), stored: map[string]bool{}}
	files, err := os.ReadDir(t.cache.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		logx.Warnf("Voice transcripts unavailable: %v", err)
	}
	for _, f := range files {
		if key, ok := strings.CutSuffix(f.Name(), ".json"); ok {
			t.stored[key] = true
		}
	}
	return t
}

// Text is the stored transcript of one message of chat.
func (t *Transcripts) Text(chat string, v Voice) (string, bool) {
	if t == nil {
		return "", false
	}
	key := cacheKey(t.account, chat, v)
	if !t.stored[key] {
		return "", false
	}
	en, ok, err := t.cache.get(key)
	if err != nil {
		logx.Warnf("Voice transcript unavailable: %v", err)
	}
	return en.Text, ok
}

// untranscribed lists the voice messages with audio but no transcript,
// newest first.
func untranscribed(e env.Env, st *store.Store) ([]voice.Stored, error) {
	all, err := voice.ListStored(st)
	if err != nil {
		return nil, err
	}
	t := Stored(e, st)
	return slices.DeleteFunc(all, func(v voice.Stored) bool { return t.stored[cacheKey(t.account, v.Chat, v.ID)] }), nil
}

// MissingNote tells a command-line reader how many voice messages a search
// could not cover; "" when none, or when no server is configured.
func MissingNote(e env.Env, st *store.Store) string {
	missing, ok := missingFor(e, st)
	if !ok || len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("%d voice messages across all chats have no text yet, so searches cannot find them; "+
		"reading a chat transcribes its voice messages, and a running MCP server transcribes the rest after a search.", len(missing))
}

// missingFor is untranscribed when a server is configured. Problems are
// logged: they must not stop a search.
func missingFor(e env.Env, st *store.Store) ([]voice.Stored, bool) {
	_, configured, err := LoadConfig(e)
	if err == nil && !configured {
		return nil, false
	}
	var missing []voice.Stored
	if err == nil {
		missing, err = untranscribed(e, st)
	}
	if err != nil {
		logx.Warnf("Voice transcription unavailable: %v", err)
		return nil, false
	}
	return missing, true
}

// backfillBatch is how many messages' audio the backfill holds at once.
const backfillBatch = 32

// Backfill starts transcribing, behind any read, every voice message a
// search cannot find yet in the chats visible allows, and returns a note on
// how many of them are in chat ("" for every visible chat). open gives the
// background work its own store, since st closes with the call.
func (s *Service) Backfill(st *store.Store, open func() (*store.Store, error), visible func(chat string) bool, chat string) string {
	missing, ok := missingFor(s.env, st)
	if !ok {
		return ""
	}
	account := st.AccountUsername()
	s.mu.Lock()
	defer s.mu.Unlock()
	missing = slices.DeleteFunc(missing, func(v voice.Stored) bool {
		_, failed := s.recentFailure(cacheKey(account, v.Chat, v.ID))
		return failed || !visible(v.Chat)
	})
	s.backlog = missing
	if !s.filling && len(missing) > 0 && s.ctx.Err() == nil {
		s.filling = true
		s.worker.Go(func() { s.backfill(open) })
	}
	n, where := len(missing), "across all chats"
	if chat != "" {
		n, where = 0, "in this chat"
		for _, v := range missing {
			if v.Chat == chat {
				n++
			}
		}
	}
	switch {
	case n == 0:
		return ""
	case s.down:
		return fmt.Sprintf("%d voice messages %s have no text, so this search could not cover them: speech-to-text is not working; tg doctor shows why.", n, where)
	}
	return fmt.Sprintf("%d voice messages %s have no text yet, so this search could not cover them. They are being transcribed now; search again later.", n, where)
}

// backfill works through the backlog until it is empty or the server turns
// out to be unusable; the next search starts it again.
func (s *Service) backfill(open func() (*store.Store, error)) {
	for {
		s.mu.Lock()
		n := min(backfillBatch, len(s.backlog))
		batch := s.backlog[:n]
		s.backlog = s.backlog[n:]
		if n == 0 || s.ctx.Err() != nil {
			s.filling = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()

		usable, err := s.transcribeBatch(open, batch)
		if err != nil {
			logx.Warnf("Voice transcription stopped: %v", err)
		}
		s.mu.Lock()
		s.down = !usable
		if s.down {
			s.backlog = nil
		}
		s.mu.Unlock()
	}
}

// transcribeBatch reports whether transcription still works; single
// messages may fail.
func (s *Service) transcribeBatch(open func() (*store.Store, error), batch []voice.Stored) (bool, error) {
	jobs, err := s.enqueueBatch(open, batch)
	if err != nil {
		return false, err
	}
	for _, j := range jobs {
		select {
		case <-j.done:
		case <-s.ctx.Done():
			return true, nil
		}
		if j.result.Status != Failed {
			continue
		}
		s.mu.Lock()
		_, single := s.recentFailure(j.key)
		s.mu.Unlock()
		if !single {
			return false, nil
		}
	}
	return true, nil
}

func (s *Service) enqueueBatch(open func() (*store.Store, error), batch []voice.Stored) ([]*job, error) {
	cfg, configured, err := LoadConfig(s.env)
	if err != nil {
		return nil, err
	}
	if !configured {
		return nil, errors.New("speech-to-text is no longer set up")
	}
	st, err := open()
	if err != nil {
		return nil, err
	}
	defer st.Close()
	// A read may have transcribed some since the backlog was listed.
	stored := Stored(s.env, st)
	chats := map[string][]Voice{}
	for _, v := range batch {
		if !stored.stored[cacheKey(stored.account, v.Chat, v.ID)] {
			chats[v.Chat] = append(chats[v.Chat], v.ID)
		}
	}
	var jobs []*job
	for chat, voices := range chats {
		audio, err := voice.LoadAudio(st, chat, voices)
		if err != nil {
			return nil, err
		}
		keys := make([]string, len(voices))
		for i, v := range voices {
			keys[i] = cacheKey(stored.account, chat, v)
		}
		for _, j := range s.enqueue(cfg, voices, keys, audio, make([]Result, len(voices)), true) {
			jobs = append(jobs, j)
		}
	}
	return jobs, nil
}
