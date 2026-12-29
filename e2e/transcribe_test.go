package e2e

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

// Searches cover voice messages: the client's own text always, and
// machine-made text once a message has been transcribed.
func TestVoiceSearch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.run(t, fixtureArgs("search", "语音转文字")...).mustSucceed(t).stdoutHas(t, "1 matches", "[voice:4:7s] 这是语音转文字")
	e.run(t, fixtureArgs("messages", alice, "--search", "语音转文字")...).mustSucceed(t).stdoutHas(t, "[voice:4:7s] 这是语音转文字")

	speechServer(t, e, "secret")
	r := e.run(t, fixtureArgs("search", "right-message")...).mustSucceed(t)
	r.stdoutHas(t, "No messages found")
	if !strings.Contains(r.Stderr, "4 voice messages across all chats have no text yet") {
		t.Errorf("stderr does not say what the search missed: %q", r.Stderr)
	}

	cmd := exec.Command(tgBin, fixtureArgs("mcp", "stdio")...)
	cmd.Env = e.environ()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		_ = cmd.Wait()
	})
	replies := bufio.NewScanner(stdout)
	call := func(name string, args map[string]any) string {
		if _, err := io.WriteString(stdin, mustJSON(t, toolCall(1, name, args))+"\n"); err != nil {
			t.Fatal(err)
		}
		if !replies.Scan() {
			t.Fatalf("no reply: %v", replies.Err())
		}
		return replies.Text()
	}
	search := map[string]any{"query": "Right-Message"}
	text := call("search_messages", search)
	if !strings.Contains(text, "4 voice messages across all chats have no text yet") {
		t.Fatalf("search does not say what it missed:\n%s", text)
	}
	// The first search started transcribing everything it missed.
	for deadline := time.Now().Add(10 * time.Second); strings.Contains(text, "voice_note"); text = call("search_messages", search) {
		if time.Now().After(deadline) {
			t.Fatalf("voice messages were not transcribed after a search:\n%s", text)
		}
		time.Sleep(20 * time.Millisecond)
	}
	spoken := "[voice:3:3s] [机器转写] heard right-message"
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"search_messages", search},
		{"query_messages", map[string]any{"contains": []string{"right-message"}}},
		{"read_messages", map[string]any{"session": alicia, "contains": "right-message"}},
	} {
		if text := call(c.tool, c.args); !strings.Contains(text, spoken) {
			t.Errorf("%s did not find the voice message:\n%s", c.tool, text)
		}
	}
	// Only what was said matches, not tg's own labels, and the client's text
	// wins over a transcript.
	for _, query := range []string{"机器转写", "voice:", "native-voice-frames"} {
		if text := call("search_messages", map[string]any{"query": query}); strings.Contains(text, "[voice:") {
			t.Errorf("search for %q matched a voice message:\n%s", query, text)
		}
	}
	if text := call("query_messages", map[string]any{"contains": []string{"机器转写"}}); strings.Contains(text, "[voice:") {
		t.Errorf("query matched the machine-text mark:\n%s", text)
	}
	e.run(t, fixtureArgs("search", "right-message")...).mustSucceed(t).stdoutHas(t, "1 matches", spoken)
	e.run(t, fixtureArgs("query", "--contains", "right-message")...).mustSucceed(t).stdoutHas(t, spoken)
	e.run(t, fixtureArgs("messages", alicia, "--search", "right-message", "--limit", "1")...).mustSucceed(t).stdoutHas(t, spoken)
}

// A server that stops working ends the background work and is reported.
func TestVoiceSearchServerRejects(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	requests := speechServer(t, e, "wrong")
	calls := make([]any, 200)
	for i := range calls {
		calls[i] = toolCall(i, "search_messages", map[string]any{"query": "right-message"})
	}
	last := prettyJSON(t, mcpStdio(t, e, nil, calls...)[len(calls)-1])
	if !strings.Contains(last, "speech-to-text is not working") {
		t.Errorf("the note does not report the server:\n%s", last)
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("%d requests were accepted", n)
	}
}
