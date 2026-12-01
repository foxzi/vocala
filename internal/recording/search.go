package recording

import (
	"bufio"
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/foxzi/vocala/internal/logger"
)

// TranscriptLine is one line of a transcript: who said what, when (ms from
// the start of the recording). These rows are the primary data of search
// and of the API; transcript.md is rendered from the same lines.
type TranscriptLine struct {
	AtMs    int64  `json:"at_ms"`
	Speaker string `json:"speaker"`
	Guest   bool   `json:"guest"`
	Text    string `json:"text"`
}

// guestSuffix marks a guest's name (signaling adds it): a guest names
// themselves, so the name is not a confirmed identity.
const guestSuffix = " (guest)"

// IsGuestName reports whether a speaker name belongs to a guest.
func IsGuestName(name string) bool { return strings.HasSuffix(name, guestSuffix) }

// StoreTranscriptLines replaces the recording's transcript lines.
func (m *Manager) StoreTranscriptLines(recordingID int64, lines []TranscriptLine) error {
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM transcript_lines WHERE recording_id = ?`, recordingID); err != nil {
		return err
	}
	for _, l := range lines {
		if _, err := tx.Exec(`INSERT INTO transcript_lines (recording_id, at_ms, speaker, guest, text) VALUES (?, ?, ?, ?, ?)`,
			recordingID, l.AtMs, l.Speaker, l.Guest, l.Text); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TranscriptLines returns the recording's lines in time order.
func (m *Manager) TranscriptLines(recordingID int64) ([]TranscriptLine, error) {
	rows, err := m.db.Query(`SELECT at_ms, speaker, guest, text FROM transcript_lines WHERE recording_id = ? AND text != '' ORDER BY at_ms, id`, recordingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TranscriptLine{}
	for rows.Next() {
		var l TranscriptLine
		if err := rows.Scan(&l.AtMs, &l.Speaker, &l.Guest, &l.Text); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// SearchHit is a transcript line that matched, with its recording.
type SearchHit struct {
	RecordingID int64  `json:"recording_id"`
	StartedAt   int64  `json:"recording_started_at"` // unix ms
	ChannelName string `json:"channel_name"`
	TranscriptLine
}

var ErrQuery = errors.New("recording: the search needs at least 3 characters")

// Search finds transcript lines containing the query (a substring, any
// case) in the recordings the user may see as a non-admin, newest first.
// The access filter runs inside the query, before any text leaves it.
func (m *Manager) Search(userID int64, query string, from, to int64, limit, offset int) ([]SearchHit, error) {
	query = strings.TrimSpace(query)
	if len([]rune(query)) < 3 {
		return nil, ErrQuery
	}
	if r := []rune(query); len(r) > 200 {
		query = string(r[:200])
	}
	// A quoted FTS5 string: the user's text is matched as is, none of the
	// query syntax (AND, NEAR, *, column filters) gets through.
	match := `"` + strings.ReplaceAll(query, `"`, `""`) + `"`
	where := `transcript_fts MATCH ? AND ` + accessSQL
	args := append([]any{match}, accessArgs(userID)...)
	if from > 0 {
		where += ` AND r.started_at_ms >= ?`
		args = append(args, from)
	}
	if to > 0 {
		where += ` AND r.started_at_ms < ?`
		args = append(args, to)
	}
	rows, err := m.db.Query(`SELECT r.id, r.started_at_ms, COALESCE(NULLIF(c.meeting_title, ''), c.name, r.channel_name),
			l.at_ms, l.speaker, l.guest, l.text
		FROM transcript_fts f
		JOIN transcript_lines l ON l.id = f.rowid
		JOIN recordings r ON r.id = l.recording_id
		LEFT JOIN channels c ON c.id = r.channel_id
		WHERE `+where+` ORDER BY r.started_at_ms DESC, r.id DESC, l.at_ms, l.id LIMIT ? OFFSET ?`,
		append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SearchHit{}
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.RecordingID, &h.StartedAt, &h.ChannelName, &h.AtMs, &h.Speaker, &h.Guest, &h.Text); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// transcriptLine is "[01:02:03] Name: text" as Render writes it.
var transcriptLine = regexp.MustCompile(`^\[(\d+):(\d{2}):(\d{2})\] (.+?): (.*)$`)

// BackfillTranscriptLines fills the lines of transcripts made before they
// were stored (0.8), a few recordings at a time; a restart continues where
// it stopped, since each recording is done in one transaction.
func (m *Manager) BackfillTranscriptLines(ctx context.Context) {
	for ctx.Err() == nil {
		ids, err := m.recordingIDs(`SELECT r.id FROM recordings r WHERE r.transcript_status = ? AND r.transcript_key != ''
			AND NOT EXISTS (SELECT 1 FROM transcript_lines l WHERE l.recording_id = r.id) ORDER BY r.id LIMIT 20`, TranscriptReady)
		if err != nil {
			logger.Error("recording: backfill transcript lines: %v", err)
			return
		}
		if len(ids) == 0 {
			return
		}
		for _, id := range ids {
			lines, unparsed, err := m.parseTranscript(ctx, id)
			if err == nil && len(lines) == 0 && unparsed == 0 {
				// Nothing was recognized: one empty marker line keeps the
				// recording from being picked again.
				lines = []TranscriptLine{{Speaker: "", Text: ""}}
			}
			if err == nil && unparsed > 0 {
				logger.Warn("recording: backfill of %d: %d lines not understood", id, unparsed)
			}
			if err == nil {
				err = m.StoreTranscriptLines(id, lines)
			}
			if err != nil {
				logger.Warn("recording: backfill transcript lines of %d: %v", id, err)
				return // the storage may be down; next start tries again
			}
		}
		logger.Info("recording: indexed %d older transcripts for search", len(ids))
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

// parseTranscript reads the lines of a transcript.md. A name may hold ": "
// itself (a guest picks it), so the recording's own speaker names are
// tried first, longest first; the regular expression is the fallback.
func (m *Manager) parseTranscript(ctx context.Context, id int64) (lines []TranscriptLine, unparsed int, err error) {
	names, err := scanColumn[string](m.db, `SELECT DISTINCT display_name FROM recording_segments WHERE recording_id = ? ORDER BY length(display_name) DESC`, id)
	if err != nil {
		return nil, 0, err
	}
	rc, err := m.OpenTranscript(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	defer rc.Close()
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		mt := transcriptLine.FindStringSubmatch(line)
		if mt == nil {
			if strings.HasPrefix(line, "[") {
				unparsed++
			}
			continue
		}
		speaker, text := mt[4], mt[5]
		rest := line[strings.Index(line, "] ")+2:]
		for _, n := range names {
			if strings.HasPrefix(rest, n+": ") {
				speaker, text = n, strings.TrimPrefix(rest, n+": ")
				break
			}
		}
		h, _ := strconv.Atoi(mt[1])
		mi, _ := strconv.Atoi(mt[2])
		se, _ := strconv.Atoi(mt[3])
		lines = append(lines, TranscriptLine{
			AtMs:    int64((h*3600 + mi*60 + se) * 1000),
			Speaker: speaker,
			Guest:   IsGuestName(speaker),
			Text:    text,
		})
	}
	return lines, unparsed, sc.Err()
}
