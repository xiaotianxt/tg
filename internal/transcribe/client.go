package transcribe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xiaotianxt/tg/internal/env"
)

// Config is asr.json: the speech-to-text server voice audio is sent to. It
// is a file rather than environment variables because the MCP server runs as
// a service whose environment the package manager owns.
type Config struct {
	// URL is the server's base URL; /v1/... is appended.
	URL    string `json:"url"`
	APIKey string `json:"api_key"`
	// Model and Language are sent when set.
	Model    string `json:"model,omitempty"`
	Language string `json:"language,omitempty"`
}

// ConfigPath is asr.json in the state directory.
func ConfigPath(e env.Env) string { return filepath.Join(e.StateDir, "asr.json") }

// LoadConfig reads asr.json; found is false when it does not exist.
func LoadConfig(e env.Env) (cfg Config, found bool, err error) {
	path := ConfigPath(e)
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, false, nil
	}
	if err != nil {
		return Config{}, false, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return Config{}, true, fmt.Errorf("%s holds an API key and must not be readable by other users; run chmod 600 on it", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, true, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, true, fmt.Errorf("%s: %w", path, err)
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Config{}, true, fmt.Errorf("%s: url must be an http(s) address", path)
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	return cfg, true, nil
}

// serverError means the server itself is unusable (unreachable, too slow, or
// it rejected the key), so sending it more audio is pointless.
type serverError struct{ err error }

func (e serverError) Error() string { return e.err.Error() }
func (e serverError) Unwrap() error { return e.err }

// httpClient connects directly: audio must reach the configured server only,
// so neither a proxy from the environment nor a redirect may carry it
// elsewhere.
var httpClient = &http.Client{
	Transport:     &http.Transport{Proxy: nil},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c Config) do(ctx context.Context, method, path, contentType string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, body)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return nil, serverError{fmt.Errorf("speech-to-text server unavailable: %w", err)}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, serverError{fmt.Errorf("read speech-to-text response: %w", err)}
	}
	switch res.StatusCode {
	case http.StatusOK:
		return data, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, serverError{fmt.Errorf("speech-to-text server rejected the API key (HTTP %d)", res.StatusCode)}
	}
	// The body may quote the speech, so only the status is reported.
	return nil, fmt.Errorf("speech-to-text server answered HTTP %d", res.StatusCode)
}

// Check asks the server for its model list.
func (c Config) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := c.do(ctx, http.MethodGet, "/v1/models", "", nil)
	return err
}

// requestTimeout covers one voice message (at most a minute of audio),
// including waiting behind other users of the server.
const requestTimeout = 2 * time.Minute

// transcribe sends one audio file to the OpenAI-compatible endpoint. An
// empty text means the server heard no speech.
func (c Config) transcribe(ctx context.Context, name string, audio []byte) (string, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	fields := [][2]string{{"response_format", "json"}, {"model", c.Model}, {"language", c.Language}}
	for _, f := range fields {
		if f[1] == "" {
			continue
		}
		if err := form.WriteField(f[0], f[1]); err != nil {
			return "", err
		}
	}
	file, err := form.CreateFormFile("file", name)
	if err != nil {
		return "", err
	}
	if _, err := file.Write(audio); err != nil {
		return "", err
	}
	if err := form.Close(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	data, err := c.do(ctx, http.MethodPost, "/v1/audio/transcriptions", form.FormDataContentType(), &body)
	if err != nil {
		return "", err
	}
	var out struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.Text == nil {
		return "", errors.New("speech-to-text server sent no text field")
	}
	return strings.TrimSpace(*out.Text), nil
}
