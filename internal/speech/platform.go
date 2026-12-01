package speech

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/foxzi/vocala/internal/logger"
)

// Platform is a client of the platform's meeting transcription API
// (platform ADR-0061): the platform's own Whisper recognizes the audio at
// low priority, behind its users' voice input. A job is uploaded, polled
// and its text fetched; the API takes one active job per key, which the
// one-at-a-time transcription worker never exceeds.
//
// The platform cuts audio into pieces of about 30 s and answers with one
// phrase per piece: timestamps are coarser than speaches' own phrases.
type Platform struct {
	base     string
	key      string
	language string
	http     *http.Client
	ready    chan struct{}
	// poll is the wait between status checks; a variable for tests.
	poll time.Duration

	mu sync.Mutex
	// blockedUntil holds uploads back after the key's daily limit was hit:
	// the platform checks the limit only after the whole file arrived.
	blockedUntil time.Time
}

// NewPlatform returns a client for the platform API at base (its API
// domain, e.g. https://api.example.com), or nil when base is empty.
func NewPlatform(base, key, language string) *Platform {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return nil
	}
	return &Platform{
		base: base, key: key, language: language,
		http:  &http.Client{},
		ready: make(chan struct{}),
		poll:  10 * time.Second,
	}
}

// nilJob is a job id that never exists: asking for it checks the key
// without creating anything.
const nilJob = "00000000-0000-0000-0000-000000000000"

// Prepare waits until the platform accepts the key: its 404 for a job that
// does not exist means the key passed. It retries until ctx ends.
func (p *Platform) Prepare(ctx context.Context) {
	for attempt := 0; ; attempt++ {
		err := p.check(ctx)
		if err == nil {
			logger.Info("speech: platform transcription at %s is ready", p.base)
			close(p.ready)
			return
		}
		if attempt%prepareWarnEvery == 0 {
			logger.Warn("speech: platform transcription not ready, transcripts wait: %v", err)
		} else {
			logger.Debug("speech: platform transcription not ready: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(prepareRetry):
		}
	}
}

// Ready is closed once the platform accepted the key.
func (p *Platform) Ready() <-chan struct{} {
	return p.ready
}

func (p *Platform) check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	resp, err := p.do(ctx, http.MethodGet, "/v1/audio/jobs/"+nilJob, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && isJSON(resp) {
		return nil
	}
	// A plain 404 is a platform without the API (not deployed yet).
	return platformError(resp)
}

// Timeout bounds one segment: the platform's queue is shared by every
// caller and runs behind voice input, so a long wait is normal.
func (p *Platform) Timeout(duration time.Duration) time.Duration {
	return 6*time.Hour + 4*duration
}

// Transcribe uploads audio as a job, waits for it and returns its phrases.
func (p *Platform) Transcribe(ctx context.Context, audio io.Reader, filename string) ([]Phrase, error) {
	p.mu.Lock()
	blocked := time.Now().Before(p.blockedUntil)
	p.mu.Unlock()
	if blocked {
		return nil, fmt.Errorf("%w: daily transcription limit of the key is used up", ErrUnavailable)
	}
	id, err := p.upload(ctx, audio, filename)
	if err != nil {
		return nil, err
	}
	if err := p.wait(ctx, id); err != nil {
		return nil, fmt.Errorf("job %s: %w", id, err)
	}
	return p.text(ctx, id)
}

func (p *Platform) upload(ctx context.Context, audio io.Reader, filename string) (string, error) {
	pr, pw := io.Pipe()
	form := multipart.NewWriter(pw)
	go func() { pw.CloseWithError(p.writeForm(form, audio, filename)) }()
	resp, err := p.do(ctx, http.MethodPost, "/v1/audio/jobs", pr, form.FormDataContentType())
	if err != nil {
		pr.CloseWithError(err)
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		p.mu.Lock()
		p.blockedUntil = nextUTCDay(time.Now())
		p.mu.Unlock()
	}
	if resp.StatusCode != http.StatusAccepted {
		return "", platformError(resp)
	}
	var job struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil || job.ID == "" {
		return "", fmt.Errorf("speech: platform: no job id in the answer: %v", err)
	}
	return job.ID, nil
}

// writeForm puts language before file: the platform reads the form as a
// stream and starts on the file as soon as it reaches it.
func (p *Platform) writeForm(form *multipart.Writer, audio io.Reader, filename string) error {
	// The platform has no language detection; without a language it
	// assumes ru.
	if p.language != "" {
		if err := form.WriteField("language", p.language); err != nil {
			return err
		}
	}
	file, err := form.CreateFormFile("file", filename)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, audio); err != nil {
		return err
	}
	return form.Close()
}

func (p *Platform) wait(ctx context.Context, id string) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.poll):
		}
		resp, err := p.do(ctx, http.MethodGet, "/v1/audio/jobs/"+id, nil, "")
		if err != nil {
			if errors.Is(err, ErrUnavailable) {
				continue // the job goes on without us
			}
			return err
		}
		var job struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		status := resp.StatusCode
		if status == http.StatusOK {
			err = json.NewDecoder(resp.Body).Decode(&job)
		} else {
			err = platformError(resp)
		}
		resp.Body.Close()
		switch {
		case status == http.StatusOK && err == nil && job.Status == "done":
			return nil
		case status == http.StatusOK && err == nil && job.Status == "failed":
			// The platform's reason names the failure, never the audio's text.
			return fmt.Errorf("speech: platform: job failed: %s", job.Error)
		case status == http.StatusOK && err == nil:
			continue // queued, processing
		case errors.Is(err, ErrUnavailable):
			continue
		case err == nil:
			return fmt.Errorf("speech: platform: decode job: unexpected answer")
		default:
			return err
		}
	}
}

func (p *Platform) text(ctx context.Context, id string) ([]Phrase, error) {
	resp, err := p.do(ctx, http.MethodGet, "/v1/audio/jobs/"+id+"/text?format=json", nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, platformError(resp)
	}
	var out struct {
		Segments []Phrase `json:"segments"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("speech: platform: decode text: %w", err)
	}
	phrases := out.Segments[:0]
	for _, ph := range out.Segments {
		if ph.Text = Clean(ph.Text); ph.Text != "" {
			phrases = append(phrases, ph)
		}
	}
	return phrases, nil
}

func (p *Platform) do(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.key)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		if couldNotConnect(err) {
			return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		return nil, err
	}
	return resp, nil
}

// platformError turns an answer other than the expected one into an error.
// Answers that are not the recording's fault — the key, its access or
// limit, a job of the key still running, the platform or its gateway
// down — are ErrUnavailable: the job waits instead of failing. The
// platform's messages are short reasons, never recognized text.
func platformError(resp *http.Response) error {
	var body struct {
		Error string `json:"error"`
	}
	if isJSON(resp) {
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body)
	}
	err := fmt.Errorf("speech: platform answered %d %s", resp.StatusCode, body.Error)
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict, http.StatusTooManyRequests,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	case http.StatusNotFound:
		if !isJSON(resp) { // the API itself is missing
			return fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
	}
	return err
}

func isJSON(resp *http.Response) bool {
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return mt == "application/json"
}

func nextUTCDay(now time.Time) time.Time {
	y, m, d := now.UTC().Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
}
