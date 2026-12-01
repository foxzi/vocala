package recording

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/foxzi/vocala/internal/logger"
)

// Mix states (recordings.mix_status).
const (
	MixNone    = ""
	MixPending = "pending"
	MixReady   = "ready"
	MixFailed  = "failed"
	MixDeleted = "deleted"
)

const (
	mixAttempts = 3
	mixRetry    = 10 * time.Minute
)

func mixKey(recordingID int64) string {
	return fmt.Sprintf("recordings/%d/mix.ogg", recordingID)
}

// SetFFmpeg enables mixing with the ffmpeg at path ("" disables it).
func (m *Manager) SetFFmpeg(path string) {
	m.ffmpeg = path
}

// Mixing reports whether recordings are mixed now: ffmpeg is there and the
// admin did not turn it off.
func (m *Manager) Mixing() bool {
	return m.ffmpeg != "" && m.cfg.Policy().MixEnabled
}

// queueMix marks a stored recording for mixing.
func (m *Manager) queueMix(recordingID int64) {
	if !m.Mixing() {
		return
	}
	if _, err := m.db.Exec(`UPDATE recordings SET mix_status = ?, mix_attempts = 0 WHERE id = ? AND mix_status IN (?, ?)`,
		MixPending, recordingID, MixNone, MixFailed); err != nil {
		logger.Error("recording: queue mix %d: %v", recordingID, err)
		return
	}
	select {
	case m.mixWake <- struct{}{}:
	default:
	}
}

// RunMixer mixes queued recordings one at a time until ctx ends: one
// ffmpeg thread at the lowest priority, so calls on a small server keep
// the CPU (ADR-0002 §2–3).
func (m *Manager) RunMixer(ctx context.Context) {
	for ctx.Err() == nil {
		id, ok, err := m.nextMix()
		if err != nil {
			logger.Error("recording: next mix: %v", err)
		}
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-m.mixWake:
			case <-time.After(mixRetry):
			}
			continue
		}
		start := time.Now()
		if err := m.mix(ctx, id); err != nil {
			if ctx.Err() != nil {
				return
			}
			logger.Warn("recording: mix %d failed: %v", id, err)
			if _, dbErr := m.db.Exec(`UPDATE recordings SET mix_attempts = mix_attempts + 1,
				mix_status = CASE WHEN mix_attempts + 1 >= ? THEN ? ELSE mix_status END WHERE id = ?`,
				mixAttempts, MixFailed, id); dbErr != nil {
				logger.Error("recording: mix %d: %v", id, dbErr)
			}
			continue
		}
		logger.Info("recording: %d mixed in %s", id, time.Since(start).Round(time.Second))
	}
}

// nextMix picks the oldest queued recording whose last attempt is not too
// recent; a failed attempt waits mixRetry before the next.
func (m *Manager) nextMix() (int64, bool, error) {
	if !m.Mixing() {
		return 0, false, nil
	}
	var id int64
	// mix_status is a literal: it is the partial index's condition.
	err := m.db.QueryRow(`SELECT id FROM recordings WHERE mix_status = 'pending' AND status = ? AND mix_attempts < ?
		ORDER BY mix_attempts, id LIMIT 1`, StatusReady, mixAttempts).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return id, true, nil
}

// mix lays every stored track on the recording's timeline and mixes them
// into one Opus file.
func (m *Manager) mix(ctx context.Context, id int64) error {
	r, err := m.Get(id)
	if err != nil {
		return err
	}
	var segs []Segment
	for _, s := range r.Segments {
		if !s.AudioDeleted {
			segs = append(segs, s)
		}
	}
	if len(segs) == 0 {
		_, err := m.db.Exec(`UPDATE recordings SET mix_status = ? WHERE id = ?`, MixNone, id)
		return err
	}
	dir, err := os.MkdirTemp(m.cfg.TmpDir, fmt.Sprintf("mix-%d-", id))
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	args := []string{"-nostdin", "-v", "error", "-y", "-threads", "1", "-protocol_whitelist", "file"}
	var filter strings.Builder
	for i, s := range segs {
		path := filepath.Join(dir, fmt.Sprintf("%d.%s", s.ID, s.Format))
		if err := m.download(ctx, s, path); err != nil {
			return fmt.Errorf("segment %d: %w", s.ID, err)
		}
		args = append(args, "-i", path)
		delay := max(0, s.StartedAt-r.StartedAt)
		fmt.Fprintf(&filter, "[%d:a]aformat=sample_rates=48000:channel_layouts=mono,adelay=%d[a%d];", i, delay, i)
	}
	for i := range segs {
		fmt.Fprintf(&filter, "[a%d]", i)
	}
	// normalize=0: amix would otherwise quieten every voice by the number
	// of tracks; the limiter keeps overlapping speech from clipping.
	fmt.Fprintf(&filter, "amix=inputs=%d:normalize=0:dropout_transition=0,alimiter=limit=0.95[out]", len(segs))
	out := filepath.Join(dir, "mix.ogg")
	args = append(args, "-filter_complex", filter.String(), "-map", "[out]",
		"-c:a", "libopus", "-b:a", "32k", "-ac", "1", "-ar", "48000", out)

	length := time.Duration(max(0, r.EndedAt-r.StartedAt)) * time.Millisecond
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute+2*length)
	defer cancel()
	name, cmdArgs := m.ffmpeg, args
	if nice, err := exec.LookPath("nice"); err == nil {
		name, cmdArgs = nice, append([]string{"-n", "19", m.ffmpeg}, args...)
	}
	cmd := exec.CommandContext(ctx, name, cmdArgs...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("ffmpeg: %v: %s", err, msg)
	}

	key := mixKey(id)
	upCtx, upCancel := context.WithTimeout(ctx, storageTimeout)
	defer upCancel()
	if err := m.blobs.PutFile(upCtx, key, out); err != nil {
		return err
	}
	res, err := m.db.Exec(`UPDATE recordings SET mix_status = ?, mix_key = ? WHERE id = ?`, MixReady, key, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return m.blobs.Delete(upCtx, key) // deleted meanwhile
	}
	return nil
}

func (m *Manager) download(ctx context.Context, s Segment, path string) error {
	rc, err := m.blobs.Open(ctx, s.key)
	if err != nil {
		return err
	}
	defer rc.Close()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, rc); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// OpenMix returns the recording's mixed file.
func (m *Manager) OpenMix(ctx context.Context, recordingID int64) (io.ReadCloser, error) {
	var key, status string
	err := m.db.QueryRow(`SELECT mix_key, mix_status FROM recordings WHERE id = ?`, recordingID).Scan(&key, &status)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (status != MixReady || key == "")) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return m.blobs.Open(ctx, key)
}

// RecordingChannel returns the channel of a recording, for access checks.
func (m *Manager) RecordingChannel(recordingID int64) (int64, error) {
	var ch int64
	err := m.db.QueryRow(`SELECT channel_id FROM recordings WHERE id = ?`, recordingID).Scan(&ch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return ch, err
}

// MixQueueLength is the number of recordings waiting to be mixed.
func (m *Manager) MixQueueLength() int {
	var n int
	m.db.QueryRow(`SELECT COUNT(*) FROM recordings WHERE mix_status = ?`, MixPending).Scan(&n)
	return n
}

// TranscriptQueueLength is the number of recordings waiting for a transcript.
func (m *Manager) TranscriptQueueLength() int {
	var n int
	m.db.QueryRow(`SELECT COUNT(*) FROM recordings WHERE transcript_status IN (?, ?)`, TranscriptPending, TranscriptRunning).Scan(&n)
	return n
}
