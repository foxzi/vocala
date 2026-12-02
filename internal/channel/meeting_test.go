package channel

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/foxzi/vocala/internal/database"
	"github.com/foxzi/vocala/internal/settings"
)

func meetingDB(t *testing.T) {
	t.Helper()
	database.Init(filepath.Join(t.TempDir(), "m.db"))
	t.Cleanup(func() { database.DB.Close() })
	database.DB.Exec(`INSERT INTO users (id, username, password_hash, is_active) VALUES (1, 'alice', '-', 1), (2, 'bob', '-', 1)`)
}

func TestMeetingLifecycle(t *testing.T) {
	meetingDB(t)
	ch, err := CreateMeeting("  Планёрка\n по релизу ", 1, 7)
	if err != nil {
		t.Fatal(err)
	}
	if ch.MeetingTitle != "Планёрка по релизу" || ch.Kind() != settings.KindMeeting || ch.DisplayName() != ch.MeetingTitle {
		t.Fatalf("meeting = %+v", ch)
	}
	token := ch.MeetingToken
	if len(token) != 32 {
		t.Fatalf("token %q, want 128 bits in hex", token)
	}
	if _, err := JoinMeeting(token, 2); err != nil || !CanJoin(ch.ID, 2, false) {
		t.Fatalf("bob joins: %v", err)
	}
	if _, _, err := MeetingGuestSession(token, "Гость"); err != nil {
		t.Fatalf("guest: %v", err)
	}
	SetMeetingLocked(ch.ID, true)
	if _, _, err := MeetingGuestSession(token, "Второй"); !errors.Is(err, ErrMeetingLocked) {
		t.Errorf("guest into a locked meeting: %v", err)
	}
	if _, err := JoinMeeting(token, 2); err != nil {
		t.Errorf("a member back into a locked meeting: %v", err)
	}
	SetMeetingLocked(ch.ID, false)
	newToken, err := RotateMeetingToken(ch.ID)
	if err != nil || newToken == token {
		t.Fatalf("rotate: %q, %v", newToken, err)
	}
	if _, err := MeetingByToken(token); !errors.Is(err, ErrMeetingNotFound) {
		t.Errorf("old link: %v, want not found", err)
	}
	if err := EndMeeting(ch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := MeetingByToken(newToken); !errors.Is(err, ErrMeetingEnded) {
		t.Errorf("after end: %v, want ended", err)
	}
	var guests int
	database.DB.QueryRow(`SELECT COUNT(*) FROM guest_sessions WHERE channel_id = ?`, ch.ID).Scan(&guests)
	if guests != 0 {
		t.Errorf("guest sessions left after the end: %d", guests)
	}
}

// An empty meeting stays while its link is valid; then it goes like any
// temporary channel.
func TestEmptyMeetingKeptUntilItExpires(t *testing.T) {
	meetingDB(t)
	live, _ := CreateMeeting("live", 1, 7)
	expired, _ := CreateMeeting("expired", 1, 7)
	old := time.Now().Add(-2 * time.Hour).Unix()
	database.DB.Exec(`UPDATE channels SET ephemeral_empty_since = ?`, old)
	database.DB.Exec(`UPDATE channels SET meeting_expires_at = ? WHERE id = ?`, old, expired.ID)
	if n, err := CleanupEphemeralOlderThan(time.Hour); err != nil || n != 1 {
		t.Fatalf("cleanup removed %d, %v; want only the expired one", n, err)
	}
	if _, err := GetByID(live.ID); err != nil {
		t.Errorf("live meeting removed: %v", err)
	}
}
