package speech

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePlatform serves the platform's job API for one job.
type fakePlatform struct {
	mu       sync.Mutex
	uploads  int
	fields   []string // form part names in order
	file     string
	polls    int
	status   string // final job status
	create   int    // status of the upload answer, 0 = 202
	auth     string
	segments string
}

func (f *fakePlatform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = r.Header.Get("Authorization")
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/audio/jobs":
		f.uploads++
		if f.create != 0 {
			w.WriteHeader(f.create)
			io.WriteString(w, `{"error":"no"}`)
			return
		}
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
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{"id":"job-1","status":"queued"}`)
	case r.URL.Path == "/v1/audio/jobs/job-1":
		f.polls++
		status := "processing"
		if f.polls > 1 {
			status = f.status
		}
		io.WriteString(w, `{"id":"job-1","status":"`+status+`","error":"не удалось распознать запись"}`)
	case r.URL.Path == "/v1/audio/jobs/job-1/text" && r.URL.Query().Get("format") == "json":
		io.WriteString(w, `{"text":"x","segments":`+f.segments+`}`)
	case strings.HasPrefix(r.URL.Path, "/v1/audio/jobs/"):
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"задание не найдено"}`)
	default:
		w.Header().Set("Content-Type", "text/plain")
		http.NotFound(w, r)
	}
}

func newPlatform(t *testing.T, f *fakePlatform) *Platform {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	p := NewPlatform(srv.URL+"/", "llmp_key", "ru")
	p.poll = time.Millisecond
	return p
}

func TestPlatformUploadsPollsAndReadsText(t *testing.T) {
	f := &fakePlatform{status: "done", segments: `[
		{"start":0,"end":31.2,"text":" Первый кусок. "},
		{"start":31.2,"end":40,"text":""},
		{"start":40,"end":62,"text":"Продолжение следует..."}]`}
	p := newPlatform(t, f)
	phrases, err := p.Transcribe(context.Background(), strings.NewReader("AUDIO"), "segment.ogg")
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
	if strings.Join(f.fields, ",") != "language,file" || f.file != "segment.ogg:AUDIO" {
		t.Errorf("form = %v, file %q", f.fields, f.file)
	}
}

func TestPlatformFailedJobIsAnAttempt(t *testing.T) {
	p := newPlatform(t, &fakePlatform{status: "failed"})
	_, err := p.Transcribe(context.Background(), strings.NewReader("AUDIO"), "segment.ogg")
	if err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want a failure that counts", err)
	}
}

func TestPlatformRefusalsWait(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict, http.StatusServiceUnavailable} {
		p := newPlatform(t, &fakePlatform{create: code})
		_, err := p.Transcribe(context.Background(), strings.NewReader("AUDIO"), "segment.ogg")
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%d: err = %v, want ErrUnavailable", code, err)
		}
	}
	p := newPlatform(t, &fakePlatform{create: http.StatusUnprocessableEntity})
	if _, err := p.Transcribe(context.Background(), strings.NewReader("AUDIO"), "segment.ogg"); err == nil || errors.Is(err, ErrUnavailable) {
		t.Errorf("422: err = %v, want a failure that counts", err)
	}
}

// After the daily limit the next segments wait without being uploaded:
// the platform would read each whole file only to refuse it.
func TestPlatformDailyLimitHoldsUploads(t *testing.T) {
	f := &fakePlatform{create: http.StatusTooManyRequests}
	p := newPlatform(t, f)
	for i := 0; i < 3; i++ {
		if _, err := p.Transcribe(context.Background(), strings.NewReader("AUDIO"), "segment.ogg"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	}
	if f.uploads != 1 {
		t.Fatalf("uploads = %d, want 1", f.uploads)
	}
}

func TestPlatformPrepareChecksKey(t *testing.T) {
	p := newPlatform(t, &fakePlatform{})
	if err := p.check(context.Background()); err != nil {
		t.Fatalf("check = %v, want nil on a JSON 404", err)
	}
	srv := httptest.NewServer(http.NotFoundHandler()) // no such API
	defer srv.Close()
	if err := NewPlatform(srv.URL, "k", "ru").check(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("check without the API = %v, want ErrUnavailable", err)
	}
}
