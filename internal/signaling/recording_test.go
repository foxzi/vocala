package signaling

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/foxzi/vocala/internal/channel"
	"github.com/foxzi/vocala/internal/database"
	"github.com/foxzi/vocala/internal/recording"
	"github.com/foxzi/vocala/internal/settings"
	"github.com/foxzi/vocala/internal/storage"
)

func withRecorder(t *testing.T) *recording.Manager {
	t.Helper()
	dir := t.TempDir()
	database.Init(filepath.Join(dir, "test.db"))
	t.Cleanup(func() { database.DB.Close() })
	blobs, err := storage.NewLocal(filepath.Join(dir, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := recording.NewManager(database.DB, blobs, recording.Config{TmpDir: filepath.Join(dir, "tmp"), Policy: keepAll})
	if err != nil {
		t.Fatal(err)
	}
	old, oldGrace := recorder, emptyGrace
	recorder, emptyGrace = m, 400*time.Millisecond
	t.Cleanup(func() {
		emptyTimersMu.Lock()
		for id, w := range emptyTimers {
			w.timer.Stop()
			delete(emptyTimers, id)
		}
		recorder, emptyGrace = old, oldGrace
		emptyTimersMu.Unlock()
		m.StopAll()
		m.Wait()
	})
	return m
}

// The last participant reloading the page does not end the recording.
func TestRecordingSurvivesShortEmptyChannel(t *testing.T) {
	m := withRecorder(t)
	const ch = 501
	channel.Join(ch, 1, "alice")
	if _, err := m.Start(ch, 1, "alice"); err != nil {
		t.Fatal(err)
	}
	channel.Leave(1)
	channelUsersChanged(ch)
	time.Sleep(50 * time.Millisecond)
	channel.Join(ch, 1, "alice") // back within the grace
	channelUsersChanged(ch)
	time.Sleep(600 * time.Millisecond)
	if !m.State(ch).Active {
		t.Fatal("recording stopped although alice came back in time")
	}

	// Leave, come back and leave again within the grace: the wait counts
	// from the last leave, the first one's timer must not stop it.
	firstLeave := time.Now()
	channel.Leave(1)
	channelUsersChanged(ch)
	time.Sleep(100 * time.Millisecond)
	channel.Join(ch, 1, "alice")
	channelUsersChanged(ch)
	time.Sleep(100 * time.Millisecond)
	channel.Leave(1)
	channelUsersChanged(ch)
	time.Sleep(time.Until(firstLeave.Add(emptyGrace + 100*time.Millisecond)))
	if !m.State(ch).Active {
		t.Fatal("the first leave's timer stopped the recording; the wait must restart")
	}
	time.Sleep(500 * time.Millisecond)
	if m.State(ch).Active {
		t.Fatal("recording still running in a channel empty for longer than the grace")
	}
}

// The last participant left while the recording was being created: their
// leave saw no recording. The start arms the stop itself.
func TestRecordingStartedAsChannelEmptiedStops(t *testing.T) {
	m := withRecorder(t)
	const ch = 502
	if _, err := m.Start(ch, 1, "alice"); err != nil {
		t.Fatal(err)
	}
	stopWhenEmpty(ch) // what handleRecordingStart does after Start
	time.Sleep(emptyGrace + 300*time.Millisecond)
	if m.State(ch).Active {
		t.Fatal("recording still running in a channel nobody is in")
	}
}

// keepAll is the default policy without the shortest-recording rule:
// test calls last a second.
func keepAll() settings.Policy {
	p := settings.Defaults()
	p.MinSpeechSeconds = 0
	return p
}

func adr2Channels(t *testing.T) (public, private, dm int64) {
	t.Helper()
	database.DB.Exec(`INSERT INTO users (id, username, password_hash, is_active) VALUES (1, 'alice', '-', 1), (2, 'bob', '-', 1)`)
	ins := func(q string, args ...any) int64 {
		res, err := database.DB.Exec(q, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	public = ins(`INSERT INTO channels (name, created_by) VALUES ('general', 1)`)
	private = ins(`INSERT INTO channels (name, created_by, is_private) VALUES ('team', 1, 1)`)
	dm = ins(`INSERT INTO channels (name, created_by, is_private, is_dm, dm_user_a, dm_user_b) VALUES ('dm-1-2', 1, 1, 1, 1, 2)`)
	return
}

// Who may record follows the policy of the channel's kind (ADR-0002 §1).
func TestCanRecordByKind(t *testing.T) {
	withRecorder(t)
	public, private, dm := adr2Channels(t)
	admin := &Client{UserID: 1, IsAdmin: true}
	member := &Client{UserID: 2}
	guest := &Client{UserID: -9, IsGuest: true}
	for _, c := range []struct {
		who  *Client
		ch   int64
		want bool
	}{
		{admin, public, true}, {member, public, false}, {guest, public, false},
		{member, private, true}, {member, dm, true}, {guest, dm, false},
	} {
		if got, _ := canRecord(c.who, c.ch); got != c.want {
			t.Errorf("user %d in channel %d: %v, want %v", c.who.UserID, c.ch, got, c.want)
		}
	}
	old := policy
	t.Cleanup(func() { policy = old })
	policy = func() settings.Policy {
		p := settings.Defaults()
		p.Record[settings.KindPrivate] = settings.KindPolicy{Who: settings.WhoNobody}
		return p
	}
	if got, _ := canRecord(admin, private); got {
		t.Error("an admin records where nobody may")
	}
}

// Auto-record starts with the first participant, from "Vocala".
func TestAutoRecordStartsWithFirstParticipant(t *testing.T) {
	m := withRecorder(t)
	public, _, _ := adr2Channels(t)
	old := policy
	t.Cleanup(func() { policy = old })
	policy = func() settings.Policy {
		p := keepAll()
		p.Record[settings.KindPublic] = settings.KindPolicy{Who: settings.WhoAdmin, Auto: true}
		return p
	}
	channel.Join(public, 2, "bob")
	t.Cleanup(func() { channel.Leave(2) })
	joinedCall(&Client{UserID: 2}, public)
	st := m.State(public)
	if !st.Active || st.StartedBy != autoStarter {
		t.Fatalf("state = %+v, want recorded automatically", st)
	}
}

// The last participant leaving on purpose stops the recording at once.
func TestLeavingOnPurposeStopsAtOnce(t *testing.T) {
	m := withRecorder(t)
	_, private, _ := adr2Channels(t)
	channel.Join(private, 1, "alice")
	if _, err := m.Start(private, 1, "alice"); err != nil {
		t.Fatal(err)
	}
	channel.Leave(1)
	leftCall(private)
	if m.State(private).Active {
		t.Fatal("recording still running after the last participant left on purpose")
	}
}

// A new link or closing the meeting ends the sessions of guests who are
// not in the call; a guest outside can be removed too.
func TestMeetingRevokesAbsentGuests(t *testing.T) {
	withRecorder(t)
	database.DB.Exec(`INSERT INTO users (id, username, password_hash, is_active) VALUES (1, 'alice', '-', 1)`)
	ch, err := channel.CreateMeeting("standup", 1, 7)
	if err != nil {
		t.Fatal(err)
	}
	inside, _, _ := channel.MeetingGuestSession(ch.MeetingToken, "in")
	left, _, _ := channel.MeetingGuestSession(ch.MeetingToken, "out")
	channel.Join(ch.ID, guestIDFromToken(inside), "in (guest)")
	t.Cleanup(func() { channel.Leave(guestIDFromToken(inside)) })
	channel.RotateMeetingToken(ch.ID)
	RevokeAbsentMeetingGuests(ch.ID)
	if _, err := channel.ValidateGuestSession(left); err == nil {
		t.Error("the absent guest's session survived a new link")
	}
	if _, err := channel.ValidateGuestSession(inside); err != nil {
		t.Errorf("the guest in the call lost the session: %v", err)
	}
	KickFromMeeting(ch.ID, guestIDFromToken(inside))
	if _, err := channel.ValidateGuestSession(inside); err == nil {
		t.Error("a removed guest keeps the session")
	}
}
