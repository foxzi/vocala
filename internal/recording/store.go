package recording

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/foxzi/vocala/internal/logger"
	"github.com/foxzi/vocala/internal/storage"
)

// Recording is a finished or running recording with its stored segments.
type Recording struct {
	ID          int64     `json:"id"`
	ChannelID   int64     `json:"channel_id"`
	StartedByID int64     `json:"started_by_id"` // 0: started automatically
	StartedBy   string    `json:"started_by"`
	StartedAt   int64     `json:"started_at"` // unix ms
	EndedAt     int64     `json:"ended_at"`   // unix ms, 0 while recording
	Status      string    `json:"status"`
	Segments    []Segment `json:"segments"`

	// ChannelName and ChannelKind come from the channel while it exists,
	// else from the snapshot taken when the recording started (temporary
	// channels are removed). Kinds: public, private, dm, group, meeting.
	ChannelName    string `json:"channel_name"`
	ChannelKind    string `json:"channel_kind"`
	ChannelDeleted bool   `json:"channel_deleted"`

	// TranscriptStatus is "" (never transcribed), pending, running, ready
	// or failed.
	TranscriptStatus string `json:"transcript_status"`

	// MixStatus is "" (not mixed), pending, ready, failed or deleted.
	MixStatus string `json:"mix_status"`
	// AudioDeleted: retention removed all audio; the transcript stays.
	AudioDeleted bool `json:"audio_deleted"`
	// Incomplete lists why the recording may lack audio or text
	// (dropped_packets, disk_errors, transcript_skipped).
	Incomplete []string `json:"incomplete"`
}

// Segment is one participant's continuous piece of audio.
type Segment struct {
	ID         int64  `json:"id"`
	UserID     int64  `json:"user_id"`
	Name       string `json:"name"`
	StartedAt  int64  `json:"started_at"` // unix ms
	DurationMs int64  `json:"duration_ms"`
	Format     string `json:"format"`
	// AudioDeleted: the track is gone (mixed and kept its hours, or
	// retention); its place on the timeline stays for the transcript.
	AudioDeleted bool `json:"audio_deleted"`
	key          string
}

// recordingColumns selects a Recording with its channel; scanRecording
// reads them.
const recordingColumns = `r.id, r.channel_id, r.started_by_id, r.started_by_name, r.started_at_ms, r.ended_at_ms, r.status, r.transcript_status,
	r.channel_name, r.channel_kind, r.mix_status, r.audio_deleted_at_ms, r.incomplete_reasons,
	COALESCE(c.name, ''), COALESCE(c.meeting_title, ''), c.id IS NOT NULL, COALESCE(c.is_dm, 0), COALESCE(c.is_ephemeral, 0),
	COALESCE(c.is_private, 0), COALESCE(c.meeting_token, '')
	FROM recordings r LEFT JOIN channels c ON c.id = r.channel_id`

type rowScanner interface{ Scan(dest ...any) error }

func scanRecording(row rowScanner) (Recording, error) {
	var r Recording
	var snapName, snapKind, incomplete, liveName, meetingTitle, meetingToken string
	var audioDeletedAt int64
	var exists, dm, ephemeral, private bool
	if err := row.Scan(&r.ID, &r.ChannelID, &r.StartedByID, &r.StartedBy, &r.StartedAt, &r.EndedAt, &r.Status, &r.TranscriptStatus,
		&snapName, &snapKind, &r.MixStatus, &audioDeletedAt, &incomplete,
		&liveName, &meetingTitle, &exists, &dm, &ephemeral, &private, &meetingToken); err != nil {
		return r, err
	}
	r.AudioDeleted = audioDeletedAt > 0
	r.Incomplete = splitReasons(incomplete)
	if !exists {
		r.ChannelDeleted = true
		r.ChannelName, r.ChannelKind = snapName, snapKind
		if r.ChannelKind == "" {
			r.ChannelKind = "group" // recorded before snapshots: a removed temporary channel
		}
		return r, nil
	}
	r.ChannelName = liveName
	switch {
	case dm:
		r.ChannelKind = "dm"
	case meetingToken != "":
		r.ChannelKind, r.ChannelName = "meeting", meetingTitle
	case ephemeral:
		r.ChannelKind = "group"
	case private:
		r.ChannelKind = "private"
	default:
		r.ChannelKind = "public"
	}
	return r, nil
}

func splitReasons(s string) []string {
	out := []string{}
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// List returns the channel's recordings, newest first, with the segments
// that are already in storage.
func (m *Manager) List(channelID int64, limit int) ([]Recording, error) {
	return m.list(`WHERE r.channel_id = ?`, channelID, limit)
}

// participantSQL matches recordings the user took part in: started it, has
// a track, or was in the call while it was recorded (silent too).
const participantSQL = `(r.started_by_id = ? OR EXISTS (SELECT 1 FROM recording_segments s WHERE s.recording_id = r.id AND s.user_id = ?)
	OR EXISTS (SELECT 1 FROM recording_attendees a WHERE a.recording_id = r.id AND a.user_id = ?))`

// ListForUser returns the recordings the user took part in, in any
// channel, including deleted ones.
func (m *Manager) ListForUser(userID int64, limit int) ([]Recording, error) {
	return m.list(`WHERE `+participantSQL, userID, userID, userID, limit)
}

// accessSQL matches every recording a user may see without admin rights
// (ADR-0002 §6): a participant, or a member of the recording's channel while
// it exists — anyone for a public one. It mirrors channel.CanJoin for a
// non-admin; the API and search use it, so an admin's token does not hand
// other people's direct calls to an agent.
const accessSQL = `(` + participantSQL + ` OR (c.id IS NOT NULL AND (
	(c.is_dm = 1 AND (c.dm_user_a = ? OR c.dm_user_b = ?))
	OR (c.is_dm = 0 AND (c.is_private = 0 OR c.created_by = ?
		OR EXISTS (SELECT 1 FROM channel_members cm WHERE cm.channel_id = c.id AND cm.user_id = ?))))))`

func accessArgs(userID int64) []any {
	return []any{userID, userID, userID, userID, userID, userID, userID}
}

// ListAccessible returns, newest first, the recordings the user may see as
// a non-admin, started in [from, to) (0: no bound), optionally only one
// channel's or only those with a participant of the given name.
func (m *Manager) ListAccessible(userID, from, to, channelID int64, participant string, limit, offset int) ([]Recording, error) {
	where := `WHERE ` + accessSQL
	args := accessArgs(userID)
	if from > 0 {
		where += ` AND r.started_at_ms >= ?`
		args = append(args, from)
	}
	if to > 0 {
		where += ` AND r.started_at_ms < ?`
		args = append(args, to)
	}
	if channelID > 0 {
		where += ` AND r.channel_id = ?`
		args = append(args, channelID)
	}
	if participant != "" {
		where += ` AND EXISTS (SELECT 1 FROM recording_segments s WHERE s.recording_id = r.id AND s.display_name = ?)`
		args = append(args, participant)
	}
	// The id breaks ties of the same start, so pages do not overlap.
	return m.listPage(where, limit, offset, args...)
}

func (m *Manager) listPage(where string, limit, offset int, args ...any) ([]Recording, error) {
	return m.listQuery(`SELECT `+recordingColumns+` `+where+` ORDER BY r.started_at_ms DESC, r.id DESC LIMIT ? OFFSET ?`,
		append(args, limit, offset)...)
}

// CanAccess reports whether the user may see the recording as a non-admin.
func (m *Manager) CanAccess(recordingID, userID int64) (bool, error) {
	var one int
	err := m.db.QueryRow(`SELECT 1 FROM recordings r LEFT JOIN channels c ON c.id = r.channel_id WHERE r.id = ? AND `+accessSQL,
		append([]any{recordingID}, accessArgs(userID)...)...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (m *Manager) list(where string, args ...any) ([]Recording, error) {
	return m.listQuery(`SELECT `+recordingColumns+` `+where+` ORDER BY r.started_at_ms DESC LIMIT ?`, args...)
}

func (m *Manager) listQuery(query string, args ...any) ([]Recording, error) {
	rows, err := m.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var out []Recording
	for rows.Next() {
		r, err := scanRecording(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Segments, err = m.segments(out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListAll returns every recording on the server, for admins.
func (m *Manager) ListAll(limit int) ([]Recording, error) {
	return m.list(``, limit)
}

// IsParticipant reports whether the user started the recording or has a
// track in it. Such a user keeps access when the channel is gone or they
// are no longer its member.
func (m *Manager) IsParticipant(recordingID, userID int64) (bool, error) {
	var one int
	err := m.db.QueryRow(
		`SELECT 1 FROM recordings r WHERE r.id = ? AND `+participantSQL,
		recordingID, userID, userID, userID,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (m *Manager) segments(recordingID int64) ([]Segment, error) {
	rows, err := m.db.Query(
		`SELECT id, user_id, display_name, started_at_ms, duration_ms, format, storage_key, audio_deleted
		 FROM recording_segments WHERE recording_id = ? AND stored = 1 ORDER BY started_at_ms, id`,
		recordingID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	segs := []Segment{}
	for rows.Next() {
		var s Segment
		if err := rows.Scan(&s.ID, &s.UserID, &s.Name, &s.StartedAt, &s.DurationMs, &s.Format, &s.key, &s.AudioDeleted); err != nil {
			return nil, err
		}
		segs = append(segs, s)
	}
	return segs, rows.Err()
}

// SegmentChannel returns the channel a stored segment belongs to, for the
// access check before OpenSegment.
func (m *Manager) SegmentChannel(recordingID, segmentID int64) (int64, error) {
	var channelID int64
	err := m.db.QueryRow(
		`SELECT r.channel_id FROM recording_segments s JOIN recordings r ON r.id = s.recording_id
		 WHERE s.id = ? AND s.recording_id = ? AND s.stored = 1 AND s.audio_deleted = 0`,
		segmentID, recordingID,
	).Scan(&channelID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return channelID, err
}

// OpenSegment returns the segment's audio and its format (ogg, webm, mp4).
func (m *Manager) OpenSegment(ctx context.Context, recordingID, segmentID int64) (io.ReadCloser, string, error) {
	var key, format string
	err := m.db.QueryRow(
		`SELECT storage_key, format FROM recording_segments WHERE id = ? AND recording_id = ? AND stored = 1 AND audio_deleted = 0`,
		segmentID, recordingID,
	).Scan(&key, &format)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	rc, err := m.blobs.Open(ctx, key)
	return rc, format, err
}

// Cleanup deletes finished recordings older than retentionDays, files first.
func (m *Manager) Cleanup(retentionDays int) (int, error) {
	m.maintenance.Lock()
	defer m.maintenance.Unlock()
	cutoff := time.Now().AddDate(0, 0, -retentionDays).UnixMilli()
	ids, err := m.recordingIDs(`SELECT id FROM recordings WHERE started_at_ms < ? AND status != ?`, cutoff, StatusRecording)
	if err != nil {
		return 0, err
	}

	removed := 0
	for _, id := range ids {
		if err := m.delete(id); err != nil {
			logger.Error("recording: cleanup %d: %v", id, err)
			continue
		}
		removed++
	}
	return removed, nil
}

func (m *Manager) delete(recordingID int64) error {
	keys, err := scanColumn[string](m.db, `SELECT storage_key FROM recording_segments WHERE recording_id = ? AND storage_key != '' AND audio_deleted = 0`, recordingID)
	if err != nil {
		return err
	}
	// The fixed key, not the column: a mix being stored right now is not in
	// the column yet.
	keys = append(keys, mixKey(recordingID))
	// The fixed key, not the column: a transcript being stored right now
	// is not in the column yet.
	keys = append(keys, transcriptKey(recordingID))
	for _, k := range keys {
		ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
		err := m.blobs.Delete(ctx, k)
		cancel()
		if err != nil {
			return err
		}
	}
	_ = os.RemoveAll(m.sessionTmpDir(recordingID))
	return m.deleteRows(recordingID)
}

// deleteRows removes a recording and its segments from the database at
// once: a half-deleted recording would show up without its audio.
func (m *Manager) deleteRows(recordingID int64) error {
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM recording_segments WHERE recording_id = ?`, recordingID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM recordings WHERE id = ?`, recordingID); err != nil {
		return err
	}
	return tx.Commit()
}

// RecoverInterrupted finishes recordings that were running when the server
// stopped without StopAll (crash, kill). Their segment files are complete up
// to the last written page; the file's modification time stands in for the
// end, since the RTP timestamps died with the process. Call it before the
// server accepts connections, or split it: InterruptedRecordings first,
// then RecoverRecordings in the background.
func (m *Manager) RecoverInterrupted() error {
	ids, err := m.InterruptedRecordings()
	if err != nil {
		return err
	}
	return m.RecoverRecordings(ids)
}

// InterruptedRecordings lists the recordings a stopped server left running.
// It must run before new recordings can start: those are "recording" too.
func (m *Manager) InterruptedRecordings() ([]int64, error) {
	return m.recordingIDs(`SELECT id FROM recordings WHERE status = ?`, StatusRecording)
}

// RecoverRecordings stores what interrupted recordings left on disk. A
// recording that fails does not hold up the others.
func (m *Manager) RecoverRecordings(ids []int64) error {
	return m.settleAll(ids, true)
}

func (m *Manager) settleAll(ids []int64, interrupted bool) error {
	m.maintenance.Lock()
	defer m.maintenance.Unlock()
	var errs []error
	for _, id := range ids {
		if err := m.settle(id, interrupted); err != nil {
			errs = append(errs, fmt.Errorf("recording %d: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// RetryFailedUploads uploads segments that a storage outage left on the
// local disk, for recordings that ended as failed. Safe to run any time:
// running recordings are never "failed".
func (m *Manager) RetryFailedUploads() error {
	ids, err := m.recordingIDs(
		`SELECT DISTINCT r.id FROM recordings r JOIN recording_segments s ON s.recording_id = r.id
		 WHERE r.status = ? AND s.stored = 0 AND s.audio_deleted = 0`, StatusFailed)
	if err != nil {
		return err
	}
	return m.settleAll(ids, false)
}

func (m *Manager) recordingIDs(query string, args ...any) ([]int64, error) {
	return scanColumn[int64](m.db, query, args...)
}

func scanColumn[T any](db *sql.DB, query string, args ...any) ([]T, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var v T
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// settle moves a recording's unstored segments to storage and records the
// outcome. For an interrupted recording the end time is taken from the
// files (interrupted = true); a failed one keeps its end time.
func (m *Manager) settle(id int64, interrupted bool) error {
	var channelID, startedAt, endedAt int64
	err := m.db.QueryRow(`SELECT channel_id, started_at_ms, ended_at_ms FROM recordings WHERE id = ?`, id).
		Scan(&channelID, &startedAt, &endedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // removed by retention since it was listed
	}
	if err != nil {
		return err
	}
	segRows, err := m.db.Query(`SELECT id, started_at_ms, storage_key, format FROM recording_segments WHERE recording_id = ? AND stored = 0`, id)
	if err != nil {
		return err
	}
	type seg struct {
		id, startedAt int64
		key, format   string
	}
	var segs []seg
	for segRows.Next() {
		var s seg
		if err := segRows.Scan(&s.id, &s.startedAt, &s.key, &s.format); err != nil {
			segRows.Close()
			return err
		}
		segs = append(segs, s)
	}
	segRows.Close()
	if err := segRows.Err(); err != nil {
		return err
	}

	ended := max(startedAt, endedAt)
	failed := false
	for _, s := range segs {
		switch rec, err := m.recoverSegment(id, s.id, s.startedAt, s.key, s.format); {
		case err != nil:
			logger.Error("recording: recover segment %d: %v", s.id, err)
			failed = true
		case interrupted && rec.end > 0:
			ended = max(ended, rec.end)
		}
	}
	if !failed {
		var stored int
		if err := m.db.QueryRow(`SELECT COUNT(*) FROM recording_segments WHERE recording_id = ? AND stored = 1`, id).
			Scan(&stored); err != nil {
			return err
		}
		if stored == 0 {
			// Nothing survived the crash: removed like a recording stopped
			// without audio, instead of an empty card until retention.
			_ = os.RemoveAll(m.sessionTmpDir(id))
			logger.Info("recording: %d recovered without audio, removed", id)
			return m.deleteRows(id)
		}
	}
	status := StatusReady
	if failed {
		status = StatusFailed
	}
	// Ended stays at max(started, last segment) — never "now", which
	// could be hours after the crash.
	if _, err := m.db.Exec(`UPDATE recordings SET ended_at_ms = ?, status = ? WHERE id = ?`, ended, status, id); err != nil {
		return err
	}
	if failed {
		logger.Warn("recording: %d still has segments that could not be stored; will retry", id)
		return nil
	}
	_ = os.Remove(m.sessionTmpDir(id))
	logger.Info("recording: %d recovered (%s)", id, status)
	m.recorded(channelID, id)
	return nil
}

type recovered struct{ end int64 }

// recoverSegment moves a segment left in the temporary directory to storage.
// Without a temporary file the crash may have come after the move but
// before the database noted it: the segment is kept if storage has it.
func (m *Manager) recoverSegment(recordingID, segmentID, startedAt int64, key, format string) (recovered, error) {
	if key == "" {
		_, err := m.db.Exec(`DELETE FROM recording_segments WHERE id = ?`, segmentID)
		return recovered{}, err
	}
	tmp := m.tmpPath(recordingID, segmentID, format)
	fi, err := os.Stat(tmp)
	if err != nil {
		ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
		defer cancel()
		rc, openErr := m.blobs.Open(ctx, key)
		switch {
		case errors.Is(openErr, storage.ErrNotFound):
			// Neither on disk nor in storage: the segment is gone.
			_, err := m.db.Exec(`DELETE FROM recording_segments WHERE id = ?`, segmentID)
			return recovered{}, err
		case openErr != nil:
			// The storage could not answer: keep the row and try later.
			return recovered{}, openErr
		}
		rc.Close()
		_, err := m.db.Exec(`UPDATE recording_segments SET stored = 1 WHERE id = ?`, segmentID)
		return recovered{}, err
	}
	end := fi.ModTime().UnixMilli()
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	if err := m.blobs.PutFile(ctx, key, tmp); err != nil {
		return recovered{}, err
	}
	// The file's age only estimates the length; the exact one, saved
	// before a failed upload, stays.
	_, err = m.db.Exec(`UPDATE recording_segments SET stored = 1,
		duration_ms = CASE WHEN duration_ms = 0 THEN ? ELSE duration_ms END WHERE id = ?`, max(0, end-startedAt), segmentID)
	return recovered{end: end}, err
}
