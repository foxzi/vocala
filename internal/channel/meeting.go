package channel

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/foxzi/vocala/internal/database"
)

var (
	ErrMeetingNotFound = errors.New("meeting not found")
	ErrMeetingEnded    = errors.New("meeting has ended")
	ErrMeetingLocked   = errors.New("meeting is closed to new participants")
)

// meetingToken is 128 random bits: the link is the only key a guest needs.
func meetingToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// CleanMeetingTitle trims a title to one line of at most 80 characters.
func CleanMeetingTitle(title string) string {
	title = strings.Join(strings.Fields(title), " ")
	for utf8.RuneCountInString(title) > 80 {
		_, size := utf8.DecodeLastRuneInString(title)
		title = title[:len(title)-size]
	}
	return title
}

// CreateMeeting makes a meeting: a temporary private channel with a title
// and a link valid for linkDays (ADR-0002 §7). The creator is its member.
func CreateMeeting(title string, createdBy int64, linkDays int) (*Channel, error) {
	title = CleanMeetingTitle(title)
	if title == "" {
		title = "Meeting " + time.Now().Format("2006-01-02 15:04")
	}
	token, err := meetingToken()
	if err != nil {
		return nil, err
	}
	ch, err := CreateEphemeral("meet", createdBy, 0, true)
	if err != nil {
		return nil, err
	}
	expires := time.Now().Add(time.Duration(linkDays) * 24 * time.Hour).Unix()
	// Empty from the start: once the link expires, an unused meeting is
	// cleaned up like any temporary channel.
	if _, err := database.DB.Exec(`UPDATE channels SET meeting_title = ?, meeting_token = ?, meeting_expires_at = ?,
		ephemeral_empty_since = ? WHERE id = ?`, title, token, expires, time.Now().Unix(), ch.ID); err != nil {
		Delete(ch.ID)
		return nil, err
	}
	return GetByID(ch.ID)
}

// MeetingByToken returns the meeting a link opens, if it still lets people
// in. A rotated token is not found.
func MeetingByToken(token string) (*Channel, error) {
	if token == "" {
		return nil, ErrMeetingNotFound
	}
	var id int64
	// The != '' repeats the partial index's condition so SQLite uses it.
	err := database.DB.QueryRow(`SELECT id FROM channels WHERE meeting_token = ? AND meeting_token != ''`, token).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMeetingNotFound
	}
	if err != nil {
		return nil, err
	}
	ch, err := GetByID(id)
	if err != nil {
		return nil, err
	}
	if ch.MeetingEnded() {
		return ch, ErrMeetingEnded
	}
	return ch, nil
}

// MeetingEnded reports whether the meeting was ended or its link expired.
func (ch *Channel) MeetingEnded() bool {
	return ch.IsMeeting() && (ch.MeetingClosedAt > 0 || time.Now().Unix() > ch.MeetingExpiresAt)
}

// JoinMeeting admits a signed-in user through the link: they become a
// member (so the call and its recordings are theirs too). A locked meeting
// admits only its members.
func JoinMeeting(token string, userID int64) (*Channel, error) {
	ch, err := MeetingByToken(token)
	if err != nil {
		return ch, err
	}
	if ch.MeetingLocked && !IsMember(ch.ID, userID) && ch.CreatedBy != userID {
		return ch, ErrMeetingLocked
	}
	if err := AddMember(ch.ID, userID); err != nil {
		return ch, err
	}
	return ch, nil
}

// MeetingGuestSession admits a guest through the link, until it expires.
func MeetingGuestSession(token, guestName string) (string, *Channel, error) {
	ch, err := MeetingByToken(token)
	if err != nil {
		return "", ch, err
	}
	if ch.MeetingLocked {
		return "", ch, ErrMeetingLocked
	}
	session, err := CreateGuestSession(guestName, ch.ID, "meeting:"+token, ch.MeetingExpiresAt)
	return session, ch, err
}

// RotateMeetingToken gives the meeting a new link; the old one stops
// letting people in (those inside stay).
func RotateMeetingToken(channelID int64) (string, error) {
	token, err := meetingToken()
	if err != nil {
		return "", err
	}
	res, err := database.DB.Exec(`UPDATE channels SET meeting_token = ? WHERE id = ? AND meeting_token != '' AND meeting_closed_at = 0`,
		token, channelID)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrMeetingNotFound
	}
	return token, nil
}

// SetMeetingLocked closes or reopens the meeting to new participants.
func SetMeetingLocked(channelID int64, locked bool) error {
	_, err := database.DB.Exec(`UPDATE channels SET meeting_locked = ? WHERE id = ? AND meeting_token != ''`, locked, channelID)
	return err
}

// EndMeeting closes the meeting for good: the link stops working and the
// guests' sessions end. The channel is cleaned up an hour later, like any
// empty temporary channel; its recordings keep a snapshot of the title.
func EndMeeting(channelID int64) error {
	now := time.Now().Unix()
	res, err := database.DB.Exec(`UPDATE channels SET meeting_closed_at = ?, ephemeral_empty_since = ? WHERE id = ? AND meeting_token != '' AND meeting_closed_at = 0`,
		now, now, channelID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrMeetingNotFound
	}
	if _, err = database.DB.Exec(`DELETE FROM guest_sessions WHERE channel_id = ?`, channelID); err != nil {
		return err
	}
	_, err = database.DB.Exec(`DELETE FROM guest_invites WHERE channel_id = ?`, channelID)
	return err
}

// GuestSessionTokens lists the guest sessions of a channel.
func GuestSessionTokens(channelID int64) []string {
	rows, err := database.DB.Query(`SELECT token FROM guest_sessions WHERE channel_id = ?`, channelID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil {
			out = append(out, t)
		}
	}
	return out
}

// ExpiredOpenMeetings lists meetings whose link expired but that were not
// ended.
func ExpiredOpenMeetings() []int64 {
	rows, err := database.DB.Query(`SELECT id FROM channels WHERE meeting_token != '' AND meeting_closed_at = 0 AND meeting_expires_at < ?`,
		time.Now().Unix())
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// DeleteGuestSession ends one guest's session (kicked out of a meeting).
func DeleteGuestSession(token string) {
	database.DB.Exec(`DELETE FROM guest_sessions WHERE token = ?`, token)
}

// MeetingURL is the path of the meeting's link.
func MeetingURL(token string) string {
	return fmt.Sprintf("/m/%s", token)
}

// GetByName returns a channel by its (unique) name.
func GetByName(name string) (*Channel, error) {
	var id int64
	if err := database.DB.QueryRow(`SELECT id FROM channels WHERE name = ?`, name).Scan(&id); err != nil {
		return nil, err
	}
	return GetByID(id)
}
