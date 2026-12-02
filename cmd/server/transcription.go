package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	"github.com/foxzi/vocala/internal/channel"
	"github.com/foxzi/vocala/internal/logger"
	"github.com/foxzi/vocala/internal/recording"
	"github.com/foxzi/vocala/internal/signaling"
	"github.com/foxzi/vocala/internal/speech"
	"github.com/foxzi/vocala/internal/storage"
	"github.com/foxzi/vocala/internal/transcription"
)

// transcriber is nil when transcription is off (no transcription.url).
var transcriber *transcription.Worker

// stopTranscription ends the worker on shutdown.
var stopTranscription = func() {}

// setupTranscription queues every finished recording for transcription by
// the speech service. Call it before RecoverInterrupted, so recovered
// recordings are queued too.
func setupTranscription(m *recording.Manager, tmpDir string) {
	stt, via, err := speechService(filepath.Join(tmpDir, "transcripts", "platform-jobs.json"))
	if err != nil {
		logger.Error("transcription: disabled, %v", err)
		return
	}
	if stt == nil {
		logger.Info("transcription: disabled (no transcription.url)")
		return
	}
	w, err := transcription.NewWorker(m, stt, filepath.Join(tmpDir, "transcripts"))
	if err != nil {
		logger.Error("transcription: disabled, %v", err)
		return
	}
	w.OnReady(func(r recording.Recording) {
		// No clock time here: the server's time zone (UTC in Docker) is not
		// the readers'.
		// Checked now: a long call takes longer to transcribe than a group
		// call's channel lives.
		if _, err := channel.GetByID(r.ChannelID); err != nil {
			return // gone; the participants find it in My recordings
		}
		signaling.PostSystemMessage(r.ChannelID, fmt.Sprintf("📝 Transcript of the recording started by %s is ready — see Recordings", r.StartedBy))
	})
	m.OnRecorded(func(_ int64, recordingID int64) {
		if _, err := w.Queue(recordingID); err != nil {
			logger.Error("transcription: queue %d: %v", recordingID, err)
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	stopTranscription = cancel
	go stt.Prepare(ctx)
	go w.Run(ctx)
	transcriber = w
	speechCheck = stt.Check
	logger.Info("transcription: enabled, %s", via)
}

// speechClient is a speech service the worker can use.
type speechClient interface {
	transcription.Transcriber
	Prepare(ctx context.Context)
	Check(ctx context.Context) error
}

// speechCheck asks the speech service whether it answers (admin page).
var speechCheck func(ctx context.Context) error

// speechService picks the configured speech service; nil without a URL.
// stateFile keeps the platform's running jobs across restarts.
func speechService(stateFile string) (speechClient, string, error) {
	t := cfg.Transcription
	switch t.Backend {
	case "", "speaches":
		if c := speech.New(t.URL, t.Model, t.Language); c != nil {
			return c, fmt.Sprintf("model %s via %s", t.Model, t.URL), nil
		}
	case "platform":
		if t.URL != "" && t.Key == "" {
			return nil, "", errors.New("transcription.backend platform needs transcription.key (VOCALA_STT_KEY)")
		}
		if !speech.ValidPlatformLanguage(t.Language) {
			return nil, "", fmt.Errorf("transcription.language %q: the platform takes a 2-3 letter code such as ru, or empty", t.Language)
		}
		if c := speech.NewPlatform(t.URL, t.Key, t.Language, stateFile); c != nil {
			return c, "platform at " + t.URL, nil
		}
	default:
		return nil, "", fmt.Errorf("unknown transcription.backend %q (speaches or platform)", t.Backend)
	}
	return nil, "", nil
}

// recordingForMember returns the recording if the user may see it
// (canSeeRecording).
func recordingForMember(w http.ResponseWriter, r *http.Request) (recording.Recording, bool) {
	if recorder == nil {
		http.NotFound(w, r)
		return recording.Recording{}, false
	}
	user := userFromContext(r)
	id, err := strconv.ParseInt(r.FormValue("recording_id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid recording_id", http.StatusBadRequest)
		return recording.Recording{}, false
	}
	rec, err := recorder.Get(id)
	if errors.Is(err, recording.ErrNotFound) {
		http.NotFound(w, r)
		return rec, false
	}
	if err != nil {
		logger.Error("get recording: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return rec, false
	}
	if ok, err := canSeeRecording(user, rec.ID, rec.ChannelID); err != nil {
		logger.Error("recording access: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return rec, false
	} else if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return rec, false
	}
	return rec, true
}

// handleRecordingTranscript returns a transcript as Markdown:
// GET /api/recordings/transcript?recording_id=N[&download=1]
func handleRecordingTranscript(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rec, ok := recordingForMember(w, r)
	if !ok {
		return
	}
	rc, err := recorder.OpenTranscript(r.Context(), rec.ID)
	if errors.Is(err, recording.ErrNotFound) || errors.Is(err, storage.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		logger.Error("open transcript %d: %v", rec.ID, err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-cache")
	if r.URL.Query().Get("download") == "1" {
		name := "transcript-" + time.UnixMilli(rec.StartedAt).Format("2006-01-02-1504") + ".md"
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	}
	io.Copy(w, rc)
}

// handleRecordingTranscribe queues a recording for (re)transcription:
// POST /api/recordings/transcribe recording_id=N
func handleRecordingTranscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if transcriber == nil {
		http.Error(w, "transcription is disabled", http.StatusNotFound)
		return
	}
	rec, ok := recordingForMember(w, r)
	if !ok {
		return
	}
	queued, err := transcriber.Queue(rec.ID)
	if err != nil {
		logger.Error("queue transcript %d: %v", rec.ID, err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if !queued {
		http.Error(w, "already queued, still recording or not fully saved", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
