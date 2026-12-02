package recording

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/foxzi/vocala/internal/logger"
	"github.com/foxzi/vocala/internal/settings"
)

// Retention is what a retention pass removes (or would remove).
type Retention struct {
	Recordings int // whole recordings, transcripts included
	Tracks     int // participant tracks
	Mixes      int // mixed files
}

func (r Retention) Empty() bool { return r.Recordings+r.Tracks+r.Mixes == 0 }

func (r Retention) String() string {
	return fmt.Sprintf("%d recordings, %d tracks, %d mixed files", r.Recordings, r.Tracks, r.Mixes)
}

// Retain applies the retention settings (ADR-0002 §2): whole recordings
// after transcript_retention_days; participant tracks after
// tracks_retention_hours once the transcript and the mix are ready, and
// after audio_retention_days in any case; the mixed file after
// audio_retention_days. With dryRun it only counts.
func (m *Manager) Retain(p settings.Policy, now time.Time, dryRun bool) (Retention, error) {
	if !dryRun { // a count needs no lock: an admin page must not wait for uploads
		m.maintenance.Lock()
		defer m.maintenance.Unlock()
	}
	var out Retention
	nowMs := now.UnixMilli()

	if days := p.TranscriptRetentionDays; days > 0 {
		cutoff := now.AddDate(0, 0, -days).UnixMilli()
		// From the end of the call, like the audio's days.
		ids, err := m.recordingIDs(`SELECT id FROM recordings WHERE status != ?
			AND (CASE WHEN ended_at_ms > 0 THEN ended_at_ms ELSE started_at_ms END) < ?`, StatusRecording, cutoff)
		if err != nil {
			return out, err
		}
		for _, id := range ids {
			if !dryRun {
				if err := m.delete(id); err != nil {
					logger.Error("recording: retention %d: %v", id, err)
					continue
				}
			}
			out.Recordings++
		}
	}

	type rec struct {
		id, endedAt          int64
		transcript, mix, key string
	}
	rows, err := m.db.Query(`SELECT id, ended_at_ms, transcript_status, mix_status, mix_key FROM recordings
		WHERE status != ? AND ended_at_ms > 0 AND audio_deleted_at_ms = 0`, StatusRecording)
	if err != nil {
		return out, err
	}
	var recs []rec
	for rows.Next() {
		var r rec
		if err := rows.Scan(&r.id, &r.endedAt, &r.transcript, &r.mix, &r.key); err != nil {
			rows.Close()
			return out, err
		}
		recs = append(recs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	mixing := m.ffmpeg != "" && p.MixEnabled // p may be a preview of new settings
	for _, r := range recs {
		age := time.Duration(nowMs-r.endedAt) * time.Millisecond
		audioExpired := p.AudioRetentionDays > 0 && age >= time.Duration(p.AudioRetentionDays)*24*time.Hour
		// Tracks go early only when nothing needs them any more: the
		// transcript is done (or none is made) and the mix replaced them.
		tracksDone := mixing && r.mix == MixReady &&
			(r.transcript == TranscriptReady || !m.transcribing.Load()) &&
			age >= time.Duration(p.TracksRetentionHours)*time.Hour
		// A failure (storage down) leaves the recording to the next pass:
		// it must not be marked as having no audio while files remain.
		failed := false
		if audioExpired || tracksDone {
			n, err := m.dropTracks(r.id, dryRun)
			out.Tracks += n
			if err != nil {
				logger.Error("recording: retention, tracks of %d: %v", r.id, err)
				failed = true
			}
		}
		if audioExpired && r.mix == MixReady {
			if !dryRun {
				if err := m.dropMix(r.id); err != nil {
					logger.Error("recording: retention, mix of %d: %v", r.id, err)
					failed = true
				}
			}
			if !failed {
				out.Mixes++
			}
		}
		if audioExpired && !dryRun && !failed {
			// Tracks a storage outage left on the local disk go too: the
			// upload retry must not bring them back.
			_ = os.RemoveAll(m.sessionTmpDir(r.id))
			if _, err := m.db.Exec(`UPDATE recording_segments SET audio_deleted = 1 WHERE recording_id = ? AND stored = 0`, r.id); err != nil {
				logger.Error("recording: retention %d: %v", r.id, err)
			}
			if _, err := m.db.Exec(`UPDATE recordings SET audio_deleted_at_ms = ? WHERE id = ?`, nowMs, r.id); err != nil {
				logger.Error("recording: retention %d: %v", r.id, err)
			}
		}
	}
	return out, nil
}

// dropTracks removes the stored participant tracks of a recording; their
// rows stay (names and times for the list and the transcript).
func (m *Manager) dropTracks(recordingID int64, dryRun bool) (int, error) {
	type seg struct {
		id  int64
		key string
	}
	rows, err := m.db.Query(`SELECT id, storage_key FROM recording_segments WHERE recording_id = ? AND stored = 1 AND audio_deleted = 0`, recordingID)
	if err != nil {
		return 0, err
	}
	var segs []seg
	for rows.Next() {
		var s seg
		if err := rows.Scan(&s.id, &s.key); err != nil {
			rows.Close()
			return 0, err
		}
		segs = append(segs, s)
	}
	rows.Close()
	if dryRun {
		return len(segs), rows.Err()
	}
	n := 0
	for _, s := range segs {
		ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
		err := m.blobs.Delete(ctx, s.key)
		cancel()
		if err != nil {
			return n, err
		}
		if _, err := m.db.Exec(`UPDATE recording_segments SET audio_deleted = 1 WHERE id = ?`, s.id); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func (m *Manager) dropMix(recordingID int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	if err := m.blobs.Delete(ctx, mixKey(recordingID)); err != nil {
		return err
	}
	_, err := m.db.Exec(`UPDATE recordings SET mix_status = ?, mix_key = '' WHERE id = ?`, MixDeleted, recordingID)
	return err
}

// DeleteRecording removes a finished recording with its files, transcript
// and search lines (ADR-0002 §5). A running one must be stopped first.
func (m *Manager) DeleteRecording(recordingID int64) error {
	var status string
	if err := m.db.QueryRow(`SELECT status FROM recordings WHERE id = ?`, recordingID).Scan(&status); err != nil {
		return ErrNotFound
	}
	if status == StatusRecording {
		return ErrActive
	}
	m.maintenance.Lock()
	defer m.maintenance.Unlock()
	return m.delete(recordingID)
}

// HasRecordings reports whether any recording exists (a server upgraded
// from before ADR-0002 must confirm its first retention pass).
func (m *Manager) HasRecordings() (bool, error) {
	var n int
	err := m.db.QueryRow(`SELECT COUNT(*) FROM recordings`).Scan(&n)
	return n > 0, err
}

// MarkIncomplete adds a reason to the recording's incomplete list.
func (m *Manager) MarkIncomplete(recordingID int64, reason string) error {
	_, err := m.db.Exec(`UPDATE recordings SET incomplete_reasons = CASE
		WHEN incomplete_reasons = '' THEN ?
		WHEN instr(',' || incomplete_reasons || ',', ',' || ? || ',') > 0 THEN incomplete_reasons
		ELSE incomplete_reasons || ',' || ? END WHERE id = ?`, reason, reason, reason, recordingID)
	return err
}
