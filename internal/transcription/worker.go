// Package transcription turns finished recordings into text: each
// participant's segment goes to the speech service on its own, and the
// recognized phrases are laid out on the recording's timeline, so the
// transcript says who spoke without guessing (ADR-0001).
package transcription

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/foxzi/vocala/internal/logger"
	"github.com/foxzi/vocala/internal/recording"
	"github.com/foxzi/vocala/internal/speech"
	"github.com/foxzi/vocala/internal/storage"
)

// errStorage marks a segment that storage could not hand over (outage,
// timeout): like an unreachable speech service, not the recording's fault.
var errStorage = errors.New("storage unavailable")

const (
	// maxAttempts before a recording's transcript is marked failed; a member
	// can queue it again from the recordings list.
	maxAttempts = 3
	// idleCheck re-reads the queue even without a wake-up, e.g. for a job a
	// failed attempt put back.
	idleCheck = time.Minute
	// unavailableBackoff waits for a speech service that cannot be reached
	// (still starting, redeployed).
	unavailableBackoff = 30 * time.Second
	// retryBackoff spaces out attempts after the service rejected a file.
	retryBackoff = time.Minute
	// storagePostpones: after this many storage errors in a row (about
	// 5 minutes) one counts as an attempt. An outage passes before that; an
	// error that stays (no access to one object) ends in failed instead of
	// holding the head of the queue forever.
	storagePostpones = 10
)

// Transcriber recognizes the speech in one audio file. Ready is closed
// once it can take files (the model is downloaded and loaded); jobs wait
// for it instead of failing while a model downloads on first start.
type Transcriber interface {
	Transcribe(ctx context.Context, audio io.Reader, filename string) ([]speech.Phrase, error)
	Ready() <-chan struct{}
}

// timeouter is a Transcriber that sets its own time limit per segment.
type timeouter interface {
	Timeout(segment time.Duration) time.Duration
}

// Worker transcribes queued recordings one at a time: recognition takes
// the server's CPU, and one job at a time keeps calls unaffected.
type Worker struct {
	rec     *recording.Manager
	stt     Transcriber
	tmpDir  string
	onReady func(r recording.Recording)
	wake    chan struct{}
	// done keeps the phrases of segments already recognized, by recording
	// and segment, so a retry redoes only what failed: each segment takes
	// the CPU for a fraction of its length. Used by Run only.
	done map[int64]map[int64]segmentResult
	// storageErrs counts storage errors in a row per recording. Run only.
	storageErrs map[int64]int
	// postponed counts postponements in a row per recording, to keep a
	// long outage from writing a warning every unavailableBackoff.
	postponed map[int64]int
}

// segmentResult is a segment's phrases, or skipped when the service will
// never transcribe it.
type segmentResult struct {
	phrases []speech.Phrase
	skipped string // why; empty when transcribed
}

// postponeWarnEvery: one warning per this many postponements (10 min).
const postponeWarnEvery = 20

func NewWorker(rec *recording.Manager, stt Transcriber, tmpDir string) (*Worker, error) {
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return nil, fmt.Errorf("transcription: create %s: %w", tmpDir, err)
	}
	return &Worker{rec: rec, stt: stt, tmpDir: tmpDir, wake: make(chan struct{}, 1),
		done: make(map[int64]map[int64]segmentResult), storageErrs: make(map[int64]int), postponed: make(map[int64]int)}, nil
}

// OnReady registers the callback told about every finished transcript.
func (w *Worker) OnReady(fn func(r recording.Recording)) {
	w.onReady = fn
}

// Queue adds a recording to the queue; false if it is already there or
// still being recorded.
func (w *Worker) Queue(recordingID int64) (bool, error) {
	queued, err := w.rec.QueueTranscript(recordingID)
	if queued {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
	return queued, err
}

// Run processes the queue until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	if err := w.rec.RequeueRunningTranscripts(); err != nil {
		logger.Error("transcription: requeue: %v", err)
	}
	select {
	case <-ctx.Done():
		return
	case <-w.stt.Ready():
	}
	for ctx.Err() == nil {
		id, attempts, ok, err := w.rec.NextTranscript()
		if err != nil {
			logger.Error("transcription: next job: %v", err)
			sleep(ctx, retryBackoff)
			continue
		}
		if !ok {
			select {
			case <-ctx.Done():
			case <-w.wake:
			case <-time.After(idleCheck):
			}
			continue
		}
		sleep(ctx, w.attempt(ctx, id, attempts))
	}
}

// attempt transcribes one claimed recording and returns how long to wait
// before the next job.
func (w *Worker) attempt(ctx context.Context, id int64, attempts int) time.Duration {
	start := time.Now()
	err := w.process(ctx, id)
	if errors.Is(err, errStorage) {
		w.storageErrs[id]++
	} else {
		delete(w.storageErrs, id)
	}
	postponed := w.postponed[id]
	delete(w.postponed, id)
	switch {
	case err == nil:
		delete(w.done, id)
		logger.Info("transcription: recording %d done in %s", id, time.Since(start).Round(time.Second))
		return 0
	case ctx.Err() != nil || errors.Is(err, speech.ErrUnavailable) ||
		errors.Is(err, errStorage) && w.storageErrs[id]%storagePostpones != 0:
		// Not the recording's fault: try again later, without counting.
		w.postponed[id] = postponed + 1
		if postponed%postponeWarnEvery == 0 {
			logger.Warn("transcription: recording %d postponed: %v", id, err)
		} else {
			logger.Debug("transcription: recording %d postponed again: %v", id, err)
		}
		if err := w.rec.PostponeTranscript(id); err != nil {
			logger.Error("transcription: postpone %d: %v", id, err)
		}
		return unavailableBackoff
	default:
		failed, dbErr := w.rec.RetryTranscript(id, attempts+1, maxAttempts)
		if dbErr != nil {
			logger.Error("transcription: retry %d: %v", id, dbErr)
		}
		if failed {
			delete(w.done, id)
			delete(w.storageErrs, id)
			logger.Error("transcription: recording %d failed after %d attempts: %v", id, maxAttempts, err)
			return 0
		}
		logger.Warn("transcription: recording %d attempt %d failed: %v", id, attempts+1, err)
		return retryBackoff
	}
}

func (w *Worker) process(ctx context.Context, id int64) error {
	r, err := w.rec.Get(id)
	if errors.Is(err, recording.ErrNotFound) {
		delete(w.done, id)
		return nil // deleted meanwhile
	}
	if err != nil {
		return err
	}
	done := w.done[id]
	if done == nil {
		done = make(map[int64]segmentResult)
		w.done[id] = done
	}
	var lines []Line
	var skipped []Skipped
	for _, seg := range r.Segments {
		if seg.DurationMs == 0 {
			// Recovered after a crash without a known length: assume the
			// whole recording for the timeout.
			seg.DurationMs = r.EndedAt - r.StartedAt
		}
		res, ok := done[seg.ID]
		if !ok && seg.AudioDeleted {
			// Retention removed the track before the transcript was made.
			res, ok = segmentResult{skipped: "was removed before it was transcribed"}, true
		}
		if !ok {
			phrases, err := w.transcribeSegment(ctx, seg)
			switch {
			case errors.Is(err, speech.ErrUnsupported):
				// One track the service cannot take must not cost the
				// transcript of everyone else.
				logger.Warn("transcription: recording %d: segment %d skipped: %v", id, seg.ID, err)
				res = segmentResult{skipped: "could not be transcribed"}
				if err := w.rec.MarkIncomplete(id, "transcript_skipped"); err != nil {
					logger.Error("transcription: mark %d incomplete: %v", id, err)
				}
			case err != nil:
				return fmt.Errorf("segment %d: %w", seg.ID, err)
			default:
				res = segmentResult{phrases: phrases}
			}
			done[seg.ID] = res
		}
		offset := seg.StartedAt - r.StartedAt
		if res.skipped != "" {
			skipped = append(skipped, Skipped{At: time.Duration(offset) * time.Millisecond, Speaker: seg.Name, Reason: res.skipped})
		}
		for _, p := range res.phrases {
			lines = append(lines, Line{
				At:      time.Duration(offset)*time.Millisecond + seconds(p.Start),
				End:     time.Duration(offset)*time.Millisecond + seconds(p.End),
				Speaker: seg.Name,
				Text:    p.Text,
			})
		}
	}

	merged := Merge(lines)
	path := filepath.Join(w.tmpDir, fmt.Sprintf("%d.md", id))
	if err := os.WriteFile(path, []byte(Render(r, merged, skipped)), 0o640); err != nil {
		return err
	}
	if err := w.rec.StoreTranscript(ctx, id, path); err != nil {
		os.Remove(path)
		return fmt.Errorf("%w: store transcript: %v", errStorage, err)
	}
	// After the transcript is stored: search must not find text of a
	// recording whose transcript is not there.
	if err := w.rec.StoreTranscriptLines(id, StoredLines(merged)); err != nil {
		return err
	}
	if w.onReady != nil {
		w.onReady(r)
	}
	return nil
}

func (w *Worker) transcribeSegment(ctx context.Context, seg recording.Segment) ([]speech.Phrase, error) {
	rc, err := w.rec.OpenSegmentFile(ctx, seg)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return nil, fmt.Errorf("%w: %v", errStorage, err)
	}
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	duration := time.Duration(seg.DurationMs) * time.Millisecond
	// Generous: medium on four CPU threads runs from 0.4x real time on a
	// modern CPU to about 1x on an old one, and the service may still be
	// busy with something else.
	timeout := 5*time.Minute + 2*duration
	if t, ok := w.stt.(timeouter); ok {
		timeout = t.Timeout(duration) // a service with a queue of its own
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// The name identifies the segment across retries (a service with jobs
	// resumes the same one); its extension picks the decoder.
	return w.stt.Transcribe(ctx, rc, fmt.Sprintf("segment-%d.%s", seg.ID, seg.Format))
}

func seconds(s float64) time.Duration {
	return time.Duration(s * float64(time.Second))
}

func sleep(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
