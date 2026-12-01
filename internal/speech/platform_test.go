package speech

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePlatform serves the platform's job API. Each upload creates job-N;
// a job answers polls from statuses in turn, then the last one forever.
type fakePlatform struct {
	mu       sync.Mutex
	uploads  int
	fields   []string // form part names of the last upload, in order
	file     string
	auth     string
	create   int    // status of the upload answer, 0 = 202
	refusal  string // its error text
	statuses []string
	pollErr  int // status of the next poll answer instead of the job, 0 = none
	polls    map[string]int
	segments string
}

func (f *fakePlatform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = r.Header.Get("Authorization")
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/v1/audio/jobs")
	switch {
	case r.Method == http.MethodPost && path == "":
		f.upload(w, r)
	case strings.HasSuffix(path, "/text") && f.known(strings.TrimSuffix(path[1:], "/text")):
		io.WriteString(w, `{"text":"x","segments":`+f.segments+`}`)
	case strings.HasPrefix(path, "/") && f.known(path[1:]):
		if f.pollErr != 0 {
			w.WriteHeader(f.pollErr)
			io.WriteString(w, `{"error":"сбой"}`)
			f.pollErr = 0
			return
		}
		id := path[1:]
		n := f.polls[id]
		f.polls[id]++
		status := f.statuses[min(n, len(f.statuses)-1)]
		fmt.Fprintf(w, `{"id":%q,"status":%q,"error":"файл не удалось прочитать как аудио или видео"}`, id, status)
	case strings.HasPrefix(path, "/"):
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"задание не найдено"}`)
	default:
		w.Header().Set("Content-Type", "text/plain")
		http.NotFound(w, r)
	}
}

func (f *fakePlatform) known(id string) bool {
	_, ok := f.polls[id]
	return ok
}

func (f *fakePlatform) upload(w http.ResponseWriter, r *http.Request) {
	if f.create != 0 {
		w.WriteHeader(f.create)
		fmt.Fprintf(w, `{"error":%q}`, f.refusal)
		return
	}
	f.uploads++
	f.fields = nil
	mr, err := r.MultipartReader()
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}
		f.fields = append(f.fields, part.FormName())
		data, _ := io.ReadAll(part)
		if part.FormName() == "file" {
			f.file = part.FileName() + ":" + string(data)
		}
	}
	id := fmt.Sprintf("job-%d", f.uploads)
	if f.polls == nil {
		f.polls = map[string]int{}
	}
	f.polls[id] = 0
	w.WriteHeader(http.StatusAccepted)
	fmt.Fprintf(w, `{"id":%q,"status":"queued"}`, id)
}

func (f *fakePlatform) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func serve(t *testing.T, f *fakePlatform) string {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv.URL
}

func newPlatform(t *testing.T, url, state string) *Platform {
	t.Helper()
	p := NewPlatform(url+"/", "llmp_key", "ru", state)
	p.poll = time.Millisecond
	return p
}

func transcribe(p *Platform, name string) ([]Phrase, error) {
	return p.Transcribe(context.Background(), strings.NewReader("AUDIO"), name)
}

func TestPlatformUploadsPollsAndReadsText(t *testing.T) {
	f := &fakePlatform{statuses: []string{"queued", "processing", "done"}, segments: `[
		{"start":0,"end":31.2,"text":" Первый кусок. "},
		{"start":31.2,"end":40,"text":""},
		{"start":40,"end":62,"text":"Продолжение следует..."}]`}
	p := newPlatform(t, serve(t, f), "")
	phrases, err := transcribe(p, "segment-1.ogg")
	if err != nil {
		t.Fatal(err)
	}
	if len(phrases) != 1 || phrases[0].Text != "Первый кусок." || phrases[0].End != 31.2 {
		t.Fatalf("phrases = %+v", phrases)
	}
	if f.auth != "Bearer llmp_key" {
		t.Errorf("Authorization = %q", f.auth)
	}
	// language must come before file: the platform stops reading the form
	// at the file.
	if strings.Join(f.fields, ",") != "language,file" || f.file != "segment-1.ogg:AUDIO" {
		t.Errorf("form = %v, file %q", f.fields, f.file)
	}
	if p.job("segment-1.ogg") != "" {
		t.Error("a finished job is still remembered")
	}
}

// A platform with phrases: they are used instead of the ~30 s pieces.
func TestPlatformPrefersPhrases(t *testing.T) {
	f := &fakePlatform{statuses: []string{"done"}, segments: `[{"start":0,"end":31.2,"text":"Весь кусок."}],
		"phrases":[{"start":0.4,"end":3,"text":"Первая."},{"start":4,"end":9,"text":"Вторая."}]`}
	p := newPlatform(t, serve(t, f), "")
	phrases, err := transcribe(p, "segment-1.ogg")
	if err != nil {
		t.Fatal(err)
	}
	if len(phrases) != 2 || phrases[1].Start != 4 || phrases[1].Text != "Вторая." {
		t.Fatalf("phrases = %+v", phrases)
	}
}

func TestPlatformFailedJobIsAnAttempt(t *testing.T) {
	f := &fakePlatform{statuses: []string{"failed"}}
	p := newPlatform(t, serve(t, f), "")
	// The fake's reason is the platform's "cannot read" one: skipped.
	if _, err := transcribe(p, "segment-1.webm"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
	if p.job("segment-1.webm") != "" {
		t.Error("a failed job is still remembered")
	}
}

func TestPlatformRefusals(t *testing.T) {
	for code, want := range map[int]error{
		http.StatusUnauthorized:          ErrUnavailable,
		http.StatusForbidden:             ErrUnavailable,
		http.StatusConflict:              ErrUnavailable,
		http.StatusServiceUnavailable:    ErrUnavailable,
		http.StatusUnprocessableEntity:   ErrUnsupported,
		http.StatusRequestEntityTooLarge: ErrUnsupported,
		http.StatusBadRequest:            nil, // an attempt
	} {
		p := newPlatform(t, serve(t, &fakePlatform{create: code, refusal: "нет"}), "")
		_, err := transcribe(p, "segment-1.ogg")
		switch {
		case err == nil:
			t.Errorf("%d: no error", code)
		case want == nil && (errors.Is(err, ErrUnavailable) || errors.Is(err, ErrUnsupported)):
			t.Errorf("%d: err = %v, want one that counts", code, err)
		case want != nil && !errors.Is(err, want):
			t.Errorf("%d: err = %v, want %v", code, err, want)
		}
	}
}

// After the daily limit the next segments wait without being uploaded:
// the platform would read each whole file only to refuse it.
func TestPlatformDailyLimitHoldsUploads(t *testing.T) {
	f := &fakePlatform{create: http.StatusTooManyRequests,
		refusal: "Суточный предел распознавания — 60 мин, осталось 10 мин (сутки по UTC)"}
	url := serve(t, f)
	p := newPlatform(t, url, "")
	for i := 0; i < 3; i++ {
		if _, err := transcribe(p, "segment-1.ogg"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	}
	f.set(func() { f.create = 0; f.statuses = []string{"done"}; f.segments = `[]` })
	if _, err := transcribe(p, "segment-1.ogg"); !errors.Is(err, ErrUnavailable) || f.uploads != 0 {
		t.Fatalf("before midnight: err = %v, uploads %d; want held back", err, f.uploads)
	}
	p.mu.Lock()
	p.blockedUntil = time.Now() // the next UTC day came
	p.mu.Unlock()
	if _, err := transcribe(p, "segment-1.ogg"); err != nil || f.uploads != 1 {
		t.Fatalf("after midnight: err = %v, uploads %d", err, f.uploads)
	}
}

// A track longer than the whole daily limit never fits: skipped, and the
// queue is not held for it.
func TestPlatformTrackOverTheWholeLimitIsSkipped(t *testing.T) {
	f := &fakePlatform{create: http.StatusTooManyRequests,
		refusal: "Суточный предел распознавания — 30 мин, осталось 30 мин (сутки по UTC)"}
	p := newPlatform(t, serve(t, f), "")
	if _, err := transcribe(p, "segment-1.ogg"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
	if !p.blockedUntil.IsZero() {
		t.Error("the other tracks are held back too")
	}
}

// A failed poll keeps the job: the next try polls it again instead of
// uploading the file a second time.
func TestPlatformPollFailureResumesJob(t *testing.T) {
	f := &fakePlatform{statuses: []string{"processing", "done"}, segments: `[]`, pollErr: http.StatusInternalServerError}
	p := newPlatform(t, serve(t, f), "")
	if _, err := transcribe(p, "segment-1.ogg"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if _, err := transcribe(p, "segment-1.ogg"); err != nil {
		t.Fatal(err)
	}
	if f.uploads != 1 {
		t.Fatalf("uploads = %d, want 1", f.uploads)
	}
}

// After a restart the job is picked up from the state file.
func TestPlatformJobSurvivesRestart(t *testing.T) {
	f := &fakePlatform{statuses: []string{"processing"}, segments: `[]`}
	url := serve(t, f)
	state := filepath.Join(t.TempDir(), "jobs.json")
	p := newPlatform(t, url, state)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := p.Transcribe(ctx, strings.NewReader("AUDIO"), "segment-1.ogg"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	f.set(func() { f.statuses = []string{"done"}; f.polls["job-1"] = 0 })
	q := newPlatform(t, url, state) // restarted
	if _, err := transcribe(q, "segment-1.ogg"); err != nil {
		t.Fatal(err)
	}
	if f.uploads != 1 {
		t.Fatalf("uploads = %d, want 1: the job was resumed", f.uploads)
	}
}

// A job the platform no longer has (kept 7 days) is forgotten; the next
// try uploads again.
func TestPlatformLostJobIsForgotten(t *testing.T) {
	f := &fakePlatform{segments: `[]`}
	p := newPlatform(t, serve(t, f), "")
	p.remember("segment-1.ogg", "gone")
	if _, err := transcribe(p, "segment-1.ogg"); err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want one that counts", err)
	}
	if p.job("segment-1.ogg") != "" {
		t.Fatal("a lost job is still remembered")
	}
}

func TestPlatformPrepareChecksKey(t *testing.T) {
	p := newPlatform(t, serve(t, &fakePlatform{}), "")
	if err := p.check(context.Background()); err != nil {
		t.Fatalf("check = %v, want nil on a JSON 404", err)
	}
	srv := httptest.NewServer(http.NotFoundHandler()) // no such API
	defer srv.Close()
	if err := NewPlatform(srv.URL, "k", "ru", "").check(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("check without the API = %v, want ErrUnavailable", err)
	}
}

func TestValidPlatformLanguage(t *testing.T) {
	for lang, want := range map[string]bool{"": true, "ru": true, "eng": true, "ru-RU": false, "russian": false, "RU": false} {
		if got := ValidPlatformLanguage(lang); got != want {
			t.Errorf("%q: %v, want %v", lang, got, want)
		}
	}
}
