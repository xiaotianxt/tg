package e2e

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// speechServer answers with the voice payload it was sent, so a transcript
// shows which audio reached it. requests counts transcriptions.
func speechServer(t *testing.T, e *Env, key string) *atomic.Int32 {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[]}`)
			return
		}
		requests.Add(1)
		f, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		wav, _ := io.ReadAll(f)
		_, payload, _ := strings.Cut(string(wav), "_V3")
		fmt.Fprintf(w, `{"text":"heard %s"}`, payload)
	}))
	t.Cleanup(srv.Close)

	state := filepath.Join(e.Home, ".tg")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`{"url":%q,"api_key":%q}`, srv.URL, key)
	if err := os.WriteFile(filepath.Join(state, "asr.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	// The decoder keeps the payload after a WAV header.
	decoder := filepath.Join(e.Tmp, "voice-decoder")
	script := `#!/bin/sh
{ printf 'RIFF\044\000\000\000WAVEfmt \020\000\000\000\001\000\001\000\300\135\000\000\200\273\000\000\002\000\020\000data\000\000\000\000'; cat "$3"; } > "$5"
`
	if err := os.WriteFile(decoder, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	e.Extra = append(e.Extra, "TG_VOICE_DECODER="+decoder)
	return &requests
}

// Every command that shows a chat fills in voice messages the client has no
// text for, and a message is sent to the server only once across commands.
func TestVoiceTranscripts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	requests := speechServer(t, e, "secret")
	done, gone := " [机器转写] heard right-message", " [未转写：本机没有这条语音的音频]"

	read := mcpStdio(t, e, nil, toolCall(1, "read_messages", map[string]any{"session": alicia}))
	text := prettyJSON(t, read)
	for _, want := range []string{"[voice:3:3s]" + done, "[voice:4:5s]" + gone} {
		if !strings.Contains(text, want) {
			t.Errorf("read_messages lacks %q:\n%s", want, text)
		}
	}
	e.Stdin = ""
	e.run(t, fixtureArgs("messages", alicia)...).mustSucceed(t).stdoutHas(t, "[voice:3:3s]"+done, "[voice:4:5s]"+gone)
	out := filepath.Join(e.Tmp, "archive")
	e.run(t, fixtureArgs("export", alicia, "--output", out)...).mustSucceed(t)
	archive, err := os.ReadFile(filepath.Join(out, "chat.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "[语音 3秒]" + done; !strings.Contains(string(archive), want) {
		t.Errorf("chat.txt lacks %q:\n%s", want, archive)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("%d transcription requests, want 1", n)
	}
	e.run(t, fixtureArgs("doctor")...).stdoutHas(t, "speech-to-text: OK", "1 voice messages transcribed")
	if left, _ := filepath.Glob(filepath.Join(e.Tmp, "tg-*")); len(left) != 0 {
		t.Errorf("temporary audio left behind: %q", left)
	}

	// The client's own text wins and is not marked as machine-made.
	e.run(t, fixtureArgs("messages", alice)...).mustSucceed(t).stdoutHas(t, "[voice:4:7s] 这是语音转文字")
	if n := requests.Load(); n != 1 {
		t.Errorf("a voice message with client text was sent to the server")
	}
}

// A server problem must not stop the chat from being read.
func TestVoiceTranscriptServerRejects(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	speechServer(t, e, "wrong")
	e.run(t, fixtureArgs("messages", alicia)...).mustSucceed(t).stdoutHas(t, "[voice:3:3s] [未转写：转写服务不可用", "¥12.50")
	e.run(t, fixtureArgs("doctor")...).stdoutHas(t, "speech-to-text: ERROR", "rejected the API key")
}
