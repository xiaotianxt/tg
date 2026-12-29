// Package transcribe turns cached voice messages into text through an
// OpenAI-compatible speech-to-text server the user configures, and keeps
// each result so a message is transcribed once.
package transcribe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/xiaotianxt/tg/internal/env"
	"github.com/xiaotianxt/tg/internal/logx"
	"github.com/xiaotianxt/tg/internal/store"
	"github.com/xiaotianxt/tg/internal/voice"
)

// Budget is how long one read waits for new transcripts. What is not done by
// then continues in the background.
const Budget = 8 * time.Second

// retryAfter is how long a message whose audio failed is left alone.
const retryAfter = 10 * time.Minute

// parallel is how many messages are decoded and sent at once. A server that
// transcribes one at a time then has the next one waiting instead of idling
// while it is decoded and uploaded.
const parallel = 2

// Voice identifies a voice message within its chat. Local ids repeat across
// message shards, so the time is part of the identity.
type Voice = voice.ID

// Status is what is known about one voice message's text.
type Status int

const (
	// NotSetUp: no server is configured.
	NotSetUp Status = iota
	Done
	// Pending: queued or being transcribed.
	Pending
	// NoAudio: the client has not kept the audio on this machine.
	NoAudio
	// Failed: Reason says why.
	Failed
)

// Result is one voice message's transcript or why there is none.
type Result struct {
	Status Status
	Text   string
	Reason string
}

// Annotate adds the result to a message's placeholder, marking machine text
// so it is not mistaken for the client's own transcript.
func (r Result) Annotate(placeholder string) string {
	switch r.Status {
	case Done:
		if r.Text == "" {
			return placeholder + " [机器转写：没有听到说话]"
		}
		return placeholder + " [机器转写] " + r.Text
	case Pending:
		return placeholder + " [转写中]"
	case NoAudio:
		return placeholder + " [未转写：本机没有这条语音的音频]"
	case Failed:
		return placeholder + " [未转写：" + r.Reason + "]"
	}
	return placeholder
}

// Target is one message to complete: Content is its placeholder, which Fill
// extends.
type Target struct {
	Voice   Voice
	Content *string
}

// Fill adds transcripts to the targets' content, waiting at most budget, and
// returns a note for the reader ("" for none). A setup problem leaves the
// placeholders as they are and becomes the note: it must not stop anyone
// from reading the rest of the chat.
func (s *Service) Fill(st *store.Store, chat string, targets []Target, budget time.Duration) string {
	voices := make([]Voice, len(targets))
	for i, t := range targets {
		voices[i] = t.Voice
	}
	results, err := s.Read(st, chat, voices, budget)
	if err != nil {
		logx.Warnf("Voice transcription unavailable: %v", err)
		return fmt.Sprintf("%d voice messages have no text because speech-to-text failed; tg doctor shows why.", len(targets))
	}
	for i, r := range results {
		*targets[i].Content = r.Annotate(*targets[i].Content)
	}
	return note(results)
}

// note tells the reader what to do about voice messages still without text;
// "" when there is nothing to do.
func note(results []Result) string {
	pending, unset := 0, 0
	for _, r := range results {
		switch r.Status {
		case Pending:
			pending++
		case NotSetUp:
			unset++
		}
	}
	switch {
	case unset > 0:
		return fmt.Sprintf("%d voice messages have no text because speech-to-text is not set up; tg doctor shows how.", unset)
	case pending > 0:
		return fmt.Sprintf("%d voice messages are still being transcribed; read again later to see their text.", pending)
	}
	return ""
}

// Service transcribes a few messages at a time in the background. Close it
// before the process exits.
type Service struct {
	env    env.Env
	cache  cache
	ctx    context.Context
	cancel context.CancelFunc
	worker sync.WaitGroup

	mu      sync.Mutex
	running int // workers in run
	queue   []*job
	// jobs holds queued and running jobs by cache key.
	jobs   map[string]*job
	failed map[string]failure

	// backlog is what the running backfill has left; down is set while its
	// last attempt found speech-to-text unusable.
	backlog       []voice.Stored
	filling, down bool
}

type job struct {
	key    string
	cfg    Config
	audio  voice.Payload
	done   chan struct{} // closed once result is set
	result Result
}

type failure struct {
	at     time.Time
	reason string
}

// New returns an idle service.
func New(e env.Env) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{env: e, cache: cacheOf(e), ctx: ctx, cancel: cancel, jobs: map[string]*job{}, failed: map[string]failure{}}
}

// Close drops queued work and waits for the current messages to stop, so
// their temporary audio is removed.
func (s *Service) Close() {
	s.mu.Lock()
	s.cancel()
	s.queue = nil
	s.mu.Unlock()
	s.worker.Wait()
}

// Read returns one result per voice message of chat, waiting at most budget
// for the missing ones. Voices are in time order; the newest are transcribed
// first.
func (s *Service) Read(st *store.Store, chat string, voices []Voice, budget time.Duration) ([]Result, error) {
	results := make([]Result, len(voices))
	if len(voices) == 0 {
		return results, nil
	}
	cfg, configured, err := LoadConfig(s.env)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(voices))
	var missing []Voice
	for i, v := range voices {
		keys[i] = cacheKey(st.AccountUsername(), chat, v)
		en, ok, err := s.cache.get(keys[i])
		if err != nil {
			return nil, err
		}
		if ok {
			results[i] = Result{Status: Done, Text: en.Text}
		} else {
			missing = append(missing, v)
		}
	}
	if !configured || len(missing) == 0 {
		return results, nil
	}
	audio, err := voice.LoadAudio(st, chat, missing)
	if err != nil {
		return nil, err
	}

	s.complete(cfg, voices, keys, audio, results, budget)
	return results, nil
}

// complete transcribes the voices whose result is not Done, waiting at most
// budget.
func (s *Service) complete(cfg Config, voices []Voice, keys []string, audio map[Voice][]byte, results []Result, budget time.Duration) {
	waiting := s.enqueue(cfg, voices, keys, audio, results, false)
	ctx, cancel := context.WithTimeout(s.ctx, budget)
	defer cancel()
	for _, j := range waiting {
		select {
		case <-j.done:
		case <-ctx.Done():
		}
	}
	for i, j := range waiting {
		select {
		case <-j.done:
			results[i] = j.result
		default:
			results[i].Status = Pending
		}
	}
}

// enqueue puts the untranscribed voices ahead of older requests, or behind
// them when last, and returns their jobs by index. Voices that cannot be tried now get their result.
func (s *Service) enqueue(cfg Config, voices []Voice, keys []string, audio map[Voice][]byte, results []Result, last bool) map[int]*job {
	s.mu.Lock()
	defer s.mu.Unlock()
	waiting := map[int]*job{}
	var added []*job
	for i := len(voices) - 1; i >= 0; i-- {
		key := keys[i]
		if results[i].Status == Done {
			continue
		}
		if j, ok := s.jobs[key]; ok {
			waiting[i] = j
			continue
		}
		if f, ok := s.recentFailure(key); ok {
			results[i] = Result{Status: Failed, Reason: f.reason}
			continue
		}
		payload, ok := voice.Sniff(audio[voices[i]])
		if !ok {
			results[i].Status = NoAudio
			continue
		}
		j := &job{key: key, cfg: cfg, audio: payload, done: make(chan struct{})}
		s.jobs[key] = j
		waiting[i] = j
		added = append(added, j)
	}
	if last {
		s.queue = append(s.queue, added...)
	} else {
		s.queue = append(added, s.queue...)
	}
	for range min(parallel-s.running, len(s.queue)) {
		if s.ctx.Err() != nil {
			break
		}
		s.running++
		s.worker.Go(s.run)
	}
	return waiting
}

// recentFailure is why a message is left alone for now. The caller holds mu.
func (s *Service) recentFailure(key string) (failure, bool) {
	f, ok := s.failed[key]
	return f, ok && s.env.Now().Sub(f.at) < retryAfter
}

// run transcribes until the queue is empty.
func (s *Service) run() {
	for {
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.running--
			s.mu.Unlock()
			return
		}
		j := s.queue[0]
		s.queue = s.queue[1:]
		s.mu.Unlock()

		text, err := s.transcribe(j)
		if err == nil {
			err = s.cache.put(j.key, entry{Text: text, Model: j.cfg.Model})
		}
		s.finish(j, text, err)
	}
}

// finish publishes a job's result. An unusable server also ends every queued
// job, so a read reports it at once; those messages are tried again on the
// next read.
func (s *Service) finish(j *job, text string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	end := func(j *job, r Result) {
		j.result = r
		delete(s.jobs, j.key)
		close(j.done)
	}
	if err == nil {
		end(j, Result{Status: Done, Text: text})
		return
	}
	if s.ctx.Err() != nil {
		return
	}
	logx.Warnf("Voice transcription failed: %v", err)
	if _, down := errors.AsType[serverError](err); down {
		// The full error names the server address; readers of a transcript
		// only need to know which part failed.
		r := Result{Status: Failed, Reason: "转写服务不可用，运行 tg doctor 查看"}
		end(j, r)
		for _, q := range s.queue {
			end(q, r)
		}
		s.queue = nil
		return
	}
	reason := "这条音频转写失败"
	if errors.Is(err, errNoDecoder) {
		reason = "缺少语音解码器，运行 tg doctor 查看"
	} else {
		s.failed[j.key] = failure{at: s.env.Now(), reason: reason}
	}
	end(j, Result{Status: Failed, Reason: reason})
}

var errNoDecoder = errors.New("no voice decoder")

func (s *Service) transcribe(j *job) (string, error) {
	switch j.audio.Format {
	case voice.Amr:
		return j.cfg.transcribe(s.ctx, "voice.amr", j.audio.Bytes)
	case voice.Raw:
		return "", errors.New("unknown voice audio format")
	}
	dir, err := os.MkdirTemp(s.env.TempDir, "tg-asr-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	d, err := voice.ResolveDecoder(s.env)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errNoDecoder, err)
	}
	d.TempDir = dir
	wav := filepath.Join(dir, "voice.wav")
	if err := d.DecodeWAV(j.audio.Bytes, wav); err != nil {
		return "", err
	}
	data, err := os.ReadFile(wav)
	if err != nil {
		return "", err
	}
	return j.cfg.transcribe(s.ctx, "voice.wav", data)
}
