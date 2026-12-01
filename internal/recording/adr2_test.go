package recording

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/foxzi/vocala/internal/database"
	"github.com/foxzi/vocala/internal/settings"
	"github.com/foxzi/vocala/internal/storage"
)

// ADR-0002: short recordings, attendees, retention, deletion, search, mix.

func policyFixture(t *testing.T, p settings.Policy) *Manager {
	t.Helper()
	dir := t.TempDir()
	database.Init(filepath.Join(dir, "test.db"))
	t.Cleanup(func() { database.DB.Close() })
	blobs, err := storage.NewLocal(filepath.Join(dir, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(database.DB, blobs, Config{TmpDir: filepath.Join(dir, "storage", "tmp"), Policy: func() settings.Policy { return p }})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestShortRecordingIsRemoved(t *testing.T) {
	p := settings.Defaults() // 30 s of audio at least
	m := policyFixture(t, p)
	if _, err := m.Start(1, 1, "alice"); err != nil {
		t.Fatal(err)
	}
	talk(t, m, 1, 1, "alice", "a", 0, 50) // 1 s
	if list := stopAndList(t, m, 1); len(list) != 0 {
		t.Fatalf("recordings = %+v, want the 1 s one removed", list)
	}
}

func TestAttendeesKeepAccess(t *testing.T) {
	m := policyFixture(t, keepAll())
	if _, err := m.Start(1, 1, "alice"); err != nil {
		t.Fatal(err)
	}
	m.AddAttendees(1, []int64{1, 3, -5}) // a guest (negative id) is skipped
	talk(t, m, 1, 1, "alice", "a", 0, 50)
	list := stopAndList(t, m, 1)
	if ok, err := m.IsParticipant(list[0].ID, 3); !ok || err != nil {
		t.Fatalf("silent attendee: participant = %v, %v", ok, err)
	}
	if mine, _ := m.ListForUser(3, 10); len(mine) != 1 {
		t.Fatalf("My recordings of the silent attendee = %d, want 1", len(mine))
	}
	var guests int
	database.DB.QueryRow(`SELECT COUNT(*) FROM recording_attendees WHERE user_id < 0`).Scan(&guests)
	if guests != 0 {
		t.Fatal("a guest was noted as an attendee")
	}
}

// finished makes a ready recording that ended `ago`, with one stored track,
// the given transcript and mix states.
func finished(t *testing.T, m *Manager, ago time.Duration, transcript, mix string) Recording {
	t.Helper()
	if _, err := m.Start(1, 1, "alice"); err != nil {
		t.Fatal(err)
	}
	talk(t, m, 1, 1, "alice", "a", 0, 50)
	list := stopAndList(t, m, 1)
	r := list[0]
	ended := time.Now().Add(-ago).UnixMilli()
	database.DB.Exec(`UPDATE recordings SET ended_at_ms = ?, started_at_ms = ?, transcript_status = ?, mix_status = ? WHERE id = ?`,
		ended, ended-1000, transcript, mix, r.ID)
	if mix == MixReady {
		f := filepath.Join(t.TempDir(), "mix.ogg")
		os.WriteFile(f, []byte("OggS"), 0o600)
		if err := m.blobs.PutFile(context.Background(), mixKey(r.ID), f); err != nil {
			t.Fatal(err)
		}
		database.DB.Exec(`UPDATE recordings SET mix_key = ? WHERE id = ?`, mixKey(r.ID), r.ID)
	}
	time.Sleep(startCooldown) // the next Start in the same channel
	return r
}

func TestRetentionOfTracksAndMix(t *testing.T) {
	p := keepAll()
	p.TracksRetentionHours, p.AudioRetentionDays = 24, 7
	m := policyFixture(t, p)
	m.SetFFmpeg("ffmpeg") // mixing on, as far as retention is concerned
	m.SetTranscribing(true)

	waiting := finished(t, m, 48*time.Hour, TranscriptPending, MixReady) // transcript not ready: tracks stay
	done := finished(t, m, 48*time.Hour, TranscriptReady, MixReady)      // tracks go, mix stays
	expired := finished(t, m, 8*24*time.Hour, TranscriptPending, MixReady)

	would, err := m.Retain(p, time.Now(), true)
	if err != nil || would.Tracks != 2 || would.Mixes != 1 || would.Recordings != 0 {
		t.Fatalf("dry run = %+v, %v; want 2 tracks, 1 mix", would, err)
	}
	if _, err := m.Retain(p, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	check := func(r Recording, tracksGone, audioGone bool) {
		t.Helper()
		got, _ := m.Get(r.ID)
		if got.Segments[0].AudioDeleted != tracksGone || got.AudioDeleted != audioGone {
			t.Errorf("recording %d: tracks deleted %v, audio deleted %v; want %v, %v",
				r.ID, got.Segments[0].AudioDeleted, got.AudioDeleted, tracksGone, audioGone)
		}
		_, _, err := m.OpenSegment(context.Background(), r.ID, got.Segments[0].ID)
		if tracksGone != errors.Is(err, ErrNotFound) {
			t.Errorf("recording %d: open track: %v", r.ID, err)
		}
	}
	check(waiting, false, false)
	check(done, true, false)
	check(expired, true, true)
	if _, err := m.OpenMix(context.Background(), done.ID); err != nil {
		t.Errorf("mix of a kept recording: %v", err)
	}
	if _, err := m.OpenMix(context.Background(), expired.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("mix after the audio days: %v, want gone", err)
	}
	// A track without audio cannot be transcribed again.
	if queued, _ := m.QueueTranscript(expired.ID); queued {
		t.Error("a recording without audio was queued for transcription")
	}
}

func TestTranscriptRetentionRemovesRecordings(t *testing.T) {
	p := keepAll()
	p.TranscriptRetentionDays = 30
	m := policyFixture(t, p)
	old := finished(t, m, 40*24*time.Hour, TranscriptReady, MixNone)
	recent := finished(t, m, time.Hour, TranscriptReady, MixNone)
	if _, err := m.Retain(p, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get(old.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("old recording: %v, want removed", err)
	}
	if _, err := m.Get(recent.ID); err != nil {
		t.Errorf("recent recording: %v", err)
	}
}

func TestDeleteRecording(t *testing.T) {
	m := policyFixture(t, keepAll())
	st, _ := m.Start(1, 1, "alice")
	if err := m.DeleteRecording(st.RecordingID); !errors.Is(err, ErrActive) {
		t.Fatalf("delete while recording = %v, want ErrActive", err)
	}
	talk(t, m, 1, 1, "alice", "a", 0, 50)
	list := stopAndList(t, m, 1)
	m.StoreTranscriptLines(list[0].ID, []TranscriptLine{{AtMs: 0, Speaker: "alice", Text: "зеркало nginx"}})
	if err := m.DeleteRecording(list[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get(list[0].ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("after delete: %v", err)
	}
	var lines int
	database.DB.QueryRow(`SELECT COUNT(*) FROM transcript_lines`).Scan(&lines)
	if lines != 0 {
		t.Errorf("transcript lines left: %d", lines)
	}
}

// Search finds a piece of a word in any case, only in recordings the user
// may see without admin rights, and the user's text is no query syntax.
func TestSearch(t *testing.T) {
	m := policyFixture(t, keepAll())
	if !database.SearchAvailable {
		t.Skip("built without sqlite_fts5")
	}
	database.DB.Exec(`INSERT INTO users (id, username, password_hash) VALUES (1, 'alice', '-'), (2, 'bob', '-'), (3, 'carol', '-')`)
	database.DB.Exec(`INSERT INTO channels (id, name, created_by) VALUES (1, 'general', 1)`)                                  // public
	database.DB.Exec(`INSERT INTO channels (id, name, created_by, is_dm, dm_user_a, dm_user_b) VALUES (2, 'dm', 1, 1, 1, 2)`) // alice–bob
	pub := finishedIn(t, m, 1, "Обсудили ЗЕРКАЛО nginx для звонилки")
	dm := finishedIn(t, m, 2, "Зеркалом займёмся завтра")

	hits, err := m.Search(3, "зеркал", 0, 0, 10, 0)
	if err != nil || len(hits) != 1 || hits[0].RecordingID != pub {
		t.Fatalf("carol: %+v, %v; want only the public channel", hits, err)
	}
	if hits, _ := m.Search(2, "зеркал", 0, 0, 10, 0); len(hits) != 2 {
		t.Fatalf("bob: %d hits, want both", len(hits))
	}
	_ = dm
	if _, err := m.Search(2, "зе", 0, 0, 10, 0); !errors.Is(err, ErrQuery) {
		t.Errorf("2 characters: %v, want ErrQuery", err)
	}
	if hits, err := m.Search(2, `nginx" OR "завтра`, 0, 0, 10, 0); err != nil || len(hits) != 0 {
		t.Errorf("query syntax got through: %+v, %v", hits, err)
	}
}

func finishedIn(t *testing.T, m *Manager, channelID int64, text string) int64 {
	t.Helper()
	if _, err := m.Start(channelID, 1, "alice"); err != nil {
		t.Fatal(err)
	}
	talk(t, m, channelID, 1, "alice", "a", 0, 50)
	list := stopAndList(t, m, channelID)
	if err := m.StoreTranscriptLines(list[0].ID, []TranscriptLine{{AtMs: 1000, Speaker: "alice", Text: text}}); err != nil {
		t.Fatal(err)
	}
	return list[0].ID
}

// Two speakers, the second a second later: the mix is a valid Ogg file.
func TestMixWithFFmpeg(t *testing.T) {
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	m := policyFixture(t, keepAll())
	m.SetFFmpeg(path)
	if _, err := m.Start(1, 1, "alice"); err != nil {
		t.Fatal(err)
	}
	talk(t, m, 1, 1, "alice", "a", 0, 100)
	time.Sleep(50 * time.Millisecond)
	talk(t, m, 1, 2, "bob", "b", 0, 100)
	list := stopAndList(t, m, 1)
	if list[0].MixStatus != MixPending {
		t.Fatalf("mix status = %q, want pending", list[0].MixStatus)
	}
	id, ok, err := m.nextMix()
	if !ok || err != nil || id != list[0].ID {
		t.Fatalf("nextMix = %d, %v, %v", id, ok, err)
	}
	if err := m.mix(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	rc, err := m.OpenMix(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 4)
	rc.Read(head)
	rc.Close()
	if string(head) != "OggS" {
		t.Fatalf("mix starts with %q, want an Ogg file", head)
	}
}

// A WebSocket track of garbage bytes is left out; the others are mixed.
func TestMixSkipsUnreadableTrack(t *testing.T) {
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	m := policyFixture(t, keepAll())
	m.SetFFmpeg(path)
	if _, err := m.Start(1, 1, "alice"); err != nil {
		t.Fatal(err)
	}
	talk(t, m, 1, 1, "alice", "a", 0, 100)
	m.MediaStreamStarted(1, "ws-5", "webm")
	m.MediaChunk(1, 5, "phone", "ws-5", []byte("#EXTM3U\n/etc/passwd\n"))
	time.Sleep(50 * time.Millisecond)
	list := stopAndList(t, m, 1)
	if err := m.mix(context.Background(), list[0].ID); err != nil {
		t.Fatalf("mix with a bad track: %v", err)
	}
	r, _ := m.Get(list[0].ID)
	if r.MixStatus != MixReady || len(r.Incomplete) == 0 {
		t.Fatalf("mix %q, incomplete %v; want ready with mix_skipped", r.MixStatus, r.Incomplete)
	}
}

// failingDelete is storage that cannot delete (an outage).
type failingDelete struct{ storage.Blobs }

func (failingDelete) Delete(context.Context, string) error { return errors.New("connection refused") }

// A track that could not be deleted keeps the recording in retention.
func TestRetentionFailureKeepsRecordingForNextPass(t *testing.T) {
	p := keepAll()
	p.AudioRetentionDays = 7
	m := policyFixture(t, p)
	old := finished(t, m, 8*24*time.Hour, TranscriptReady, MixNone)
	m.blobs = failingDelete{m.blobs}
	if _, err := m.Retain(p, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	if r, _ := m.Get(old.ID); r.AudioDeleted || r.Segments[0].AudioDeleted {
		t.Fatalf("marked as deleted although the delete failed: %+v", r)
	}
}
