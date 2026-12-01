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
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/foxzi/vocala/internal/logger"
)

// ErrUnsupported marks a file the service will never transcribe, whatever
// the retries: it cannot read it, or it does not fit the daily limit at
// all. Callers skip the file instead of failing the whole recording.
var ErrUnsupported = errors.New("speech: file cannot be transcribed")

// Platform is a client of the platform's meeting transcription API
// (platform ADR-0061): the platform's own Whisper recognizes the audio at
// low priority, behind its users' voice input. A job is uploaded, polled
// and its text fetched. The platform runs one active job per owner (the
// service key, or the person behind a personal key); the one-at-a-time
// transcription worker never exceeds it.
//
// Jobs are remembered by file name, on disk, until their text is read: a
// retry after a timeout, a lost answer or a restart goes on polling the
// same job instead of uploading the file again, which would queue it
// anew and count its minutes twice.
//
// The platform cuts audio into pieces of about 30 s. A platform with
// nemoagent/platform#85 also returns Whisper's phrases inside them; an older
// one only the pieces, whose timestamps are much coarser.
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
	jobs         map[string]string // file name -> job id
	stateFile    string            // where jobs survive a restart; "" = memory only
}

// requestTimeout bounds one status or text request: a platform that took
// the connection and never answers must not hold a segment for hours.
const requestTimeout = time.Minute

// NewPlatform returns a client for the platform API at base (its API
// domain, e.g. https://api.example.com), or nil when base is empty.
// stateFile keeps the running jobs across restarts.
func NewPlatform(base, key, language, stateFile string) *Platform {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return nil
	}
	p := &Platform{
		base: base, key: key, language: language,
		http:      &http.Client{},
		ready:     make(chan struct{}),
		poll:      10 * time.Second,
		jobs:      map[string]string{},
		stateFile: stateFile,
	}
	if stateFile != "" {
		if data, err := os.ReadFile(stateFile); err == nil {
			if err := json.Unmarshal(data, &p.jobs); err != nil {
				logger.Warn("speech: platform: forget unreadable %s: %v", stateFile, err)
				p.jobs = map[string]string{}
			}
		}
	}
	return p
}

// languagePattern is what the platform accepts as a language.
var languagePattern = regexp.MustCompile(`^[a-z]{2,3}$`)

// ValidPlatformLanguage reports whether the platform takes lang; empty
// means its default (ru).
func ValidPlatformLanguage(lang string) bool {
	return lang == "" || languagePattern.MatchString(lang)
}

// nilJob is a job id that never exists: asking for it checks the key
// without creating anything.
const nilJob = "00000000-0000-0000-0000-000000000000"

// Prepare waits until the platform accepts the key: its 404 for a job that
// does not exist means the key passed. It retries until ctx ends. The
// key's access to transcription is only checked on upload.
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

// Check asks the platform whether it accepts the key.
func (p *Platform) Check(ctx context.Context) error { return p.check(ctx) }

func (p *Platform) check(ctx context.Context) error {
	resp, cancel, err := p.get(ctx, "/v1/audio/jobs/"+nilJob)
	if err != nil {
		return err
	}
	defer cancel()
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && isJSON(resp) {
		return nil
	}
	// A plain 404 is a platform without the API (not deployed yet).
	return platformError(resp)
}

// Timeout bounds one segment: the platform's queue is shared by every
// caller and runs behind voice input, so a long wait is normal. The job
// outlives the timeout; the next attempt polls it again.
func (p *Platform) Timeout(duration time.Duration) time.Duration {
	return 6*time.Hour + 4*duration
}

// Transcribe recognizes audio through a platform job. name must identify
// the file across retries (the segment); it carries the extension too.
func (p *Platform) Transcribe(ctx context.Context, audio io.Reader, name string) ([]Phrase, error) {
	id := p.job(name)
	if id == "" {
		p.mu.Lock()
		blocked := time.Now().Before(p.blockedUntil)
		p.mu.Unlock()
		if blocked {
			return nil, fmt.Errorf("%w: daily transcription limit of the key is used up", ErrUnavailable)
		}
		var err error
		if id, err = p.upload(ctx, audio, name); err != nil {
			return nil, err
		}
		p.remember(name, id)
	}
	phrases, err := p.result(ctx, id)
	if err != nil && !errors.Is(err, ErrUnavailable) && ctx.Err() == nil {
		// The job is over (failed or gone): a retry starts a new one.
		p.forget(name)
	}
	if err != nil {
		return nil, fmt.Errorf("job %s: %w", id, err)
	}
	p.forget(name)
	return phrases, nil
}

// result waits for the job and reads its text. Anything that may pass —
// the platform or the network down, a slow answer — is ErrUnavailable and
// keeps the job.
func (p *Platform) result(ctx context.Context, id string) ([]Phrase, error) {
	for {
		status, reason, err := p.status(ctx, id)
		switch {
		case err != nil:
			return nil, err
		case status == "done":
			return p.text(ctx, id)
		case status == "failed" && reason == undecodable:
			return nil, fmt.Errorf("%w: %s", ErrUnsupported, reason)
		case status == "failed":
			// The platform's reason names the failure, never the audio's text.
			return nil, fmt.Errorf("speech: platform: job failed: %s", reason)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(p.poll):
		}
	}
}

// undecodable is the platform's reason for a file its ffmpeg cannot read
// (chunk.go, ErrUndecodable): no retry helps.
const undecodable = "файл не удалось прочитать как аудио или видео"

// status reads the job's status. A job the platform no longer has (kept
// 7 days) is an error, not ErrUnavailable: polling it again is useless.
func (p *Platform) status(ctx context.Context, id string) (status, reason string, err error) {
	resp, cancel, err := p.get(ctx, "/v1/audio/jobs/"+id)
	if err != nil {
		return "", "", err
	}
	defer cancel()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", transient(platformError(resp), resp.StatusCode)
	}
	var job struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		return "", "", fmt.Errorf("%w: decode job: %v", ErrUnavailable, err)
	}
	return job.Status, job.Error, nil
}

func (p *Platform) text(ctx context.Context, id string) ([]Phrase, error) {
	resp, cancel, err := p.get(ctx, "/v1/audio/jobs/"+id+"/text?format=json")
	if err != nil {
		return nil, err
	}
	defer cancel()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, transient(platformError(resp), resp.StatusCode)
	}
	var out struct {
		Segments []Phrase `json:"segments"`
		Phrases  []Phrase `json:"phrases"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("%w: decode text: %v", ErrUnavailable, err)
	}
	source := out.Phrases
	if len(source) == 0 {
		source = out.Segments // a platform without phrases, or a job from before them
	}
	phrases := source[:0]
	for _, ph := range source {
		if ph.Text = Clean(ph.Text); ph.Text != "" {
			phrases = append(phrases, ph)
		}
	}
	return phrases, nil
}

// transient makes every answer about a known job, other than "not found",
// one to wait out: the job keeps running on the platform whatever the
// answer to one request was.
func transient(err error, status int) error {
	if status == http.StatusNotFound || errors.Is(err, ErrUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrUnavailable, err)
}

// dailyLimit reads "… — N мин, осталось M мин …" from the platform's 429.
var dailyLimit = regexp.MustCompile(`(\d+) мин, осталось (\d+) мин`)

func (p *Platform) upload(ctx context.Context, audio io.Reader, name string) (string, error) {
	pr, pw := io.Pipe()
	form := multipart.NewWriter(pw)
	go func() { pw.CloseWithError(p.writeForm(form, audio, name)) }()
	resp, err := p.do(ctx, http.MethodPost, "/v1/audio/jobs", pr, form.FormDataContentType())
	if err != nil {
		pr.CloseWithError(err)
		return "", err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusAccepted:
	case http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge:
		// Unreadable, too long or too big for the platform.
		return "", fmt.Errorf("%w: %v", ErrUnsupported, platformError(resp))
	case http.StatusTooManyRequests:
		err := platformError(resp)
		if m := dailyLimit.FindStringSubmatch(err.Error()); m != nil && m[1] == m[2] && m[1] != "0" {
			// Nothing used today and it still does not fit: it never will.
			return "", fmt.Errorf("%w: longer than the key's daily limit (%s min)", ErrUnsupported, m[1])
		}
		p.mu.Lock()
		p.blockedUntil = nextUTCDay(time.Now())
		p.mu.Unlock()
		return "", err
	default:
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
func (p *Platform) writeForm(form *multipart.Writer, audio io.Reader, name string) error {
	// The platform has no language detection; without a language it
	// assumes ru.
	if p.language != "" {
		if err := form.WriteField("language", p.language); err != nil {
			return err
		}
	}
	file, err := form.CreateFormFile("file", name)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, audio); err != nil {
		return err
	}
	return form.Close()
}

// get sends a GET bounded by requestTimeout; a timeout or a broken
// connection is ErrUnavailable. Call cancel after reading the body.
func (p *Platform) get(ctx context.Context, path string) (*http.Response, context.CancelFunc, error) {
	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	resp, err := p.do(rctx, http.MethodGet, path, nil, "")
	if err != nil {
		cancel()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if !errors.Is(err, ErrUnavailable) {
			err = fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		return nil, nil, err
	}
	return resp, cancel, nil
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

func (p *Platform) job(name string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.jobs[name]
}

func (p *Platform) remember(name, id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jobs[name] = id
	p.save()
}

func (p *Platform) forget(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.jobs[name]; ok {
		delete(p.jobs, name)
		p.save()
	}
}

// save writes the jobs; called with p.mu held. A failure only costs a
// new upload after a restart.
func (p *Platform) save() {
	if p.stateFile == "" {
		return
	}
	data, _ := json.Marshal(p.jobs)
	tmp := p.stateFile + ".tmp"
	if err := os.MkdirAll(filepath.Dir(p.stateFile), 0o750); err == nil {
		if err = os.WriteFile(tmp, data, 0o640); err == nil {
			err = os.Rename(tmp, p.stateFile)
		}
		if err == nil {
			return
		}
	}
	logger.Warn("speech: platform: cannot save running jobs to %s", p.stateFile)
}

// platformError turns an answer other than the expected one into an error.
// Answers that are not the recording's fault — the key, its access or
// limit, a job of the owner still running, the platform or its gateway
// down — are ErrUnavailable: the job waits instead of failing. The
// platform's messages are short reasons, never recognized text.
func platformError(resp *http.Response) error {
	var body struct {
		Error string `json:"error"`
	}
	if isJSON(resp) {
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body)
	}
	err := fmt.Errorf("speech: platform answered %s %s", strconv.Itoa(resp.StatusCode), body.Error)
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
