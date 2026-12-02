package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/foxzi/vocala/internal/auth"
	"github.com/foxzi/vocala/internal/channel"
	"github.com/foxzi/vocala/internal/logger"
	"github.com/foxzi/vocala/internal/signaling"
)

// Meetings by link (ADR-0002 §7): a temporary room with a title and a link
// that lets signed-in people in under their name and guests under the name
// they give, until the link expires or the meeting is ended.

// validGuestName: 1–30 characters, no line breaks, control or invisible
// format characters (bidi overrides), and no colon — a name must not forge
// a "Name: text" line of a transcript.
func validGuestName(name string) bool {
	n := 0
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || r == ':' {
			return false
		}
		n++
	}
	return n >= 1 && n <= 30
}

type meetingJSON struct {
	ChannelID int64  `json:"channel_id"`
	Name      string `json:"name"`
	Title     string `json:"title"`
	URL       string `json:"url"`
	ExpiresAt int64  `json:"expires_at"` // unix seconds
	Locked    bool   `json:"locked"`
	CanManage bool   `json:"can_manage"`
}

func meetingInfo(ch *channel.Channel, user *auth.User) meetingJSON {
	return meetingJSON{
		ChannelID: ch.ID, Name: ch.Name, Title: ch.MeetingTitle, URL: channel.MeetingURL(ch.MeetingToken),
		ExpiresAt: ch.MeetingExpiresAt, Locked: ch.MeetingLocked,
		CanManage: user.IsAdmin || ch.CreatedBy == user.ID,
	}
}

// handleMeetingCreate: POST /api/meetings title=…
func handleMeetingCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p := policyStore.Get()
	if !p.MeetingsEnabled {
		http.Error(w, "meetings are turned off", http.StatusForbidden)
		return
	}
	user := userFromContext(r)
	ch, err := channel.CreateMeeting(r.FormValue("title"), user.ID, p.MeetingLinkDays)
	if err != nil {
		logger.Error("create meeting: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	logger.Info("meeting %d %q created by %s", ch.ID, ch.MeetingTitle, user.Username)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(meetingInfo(ch, user))
}

// meetingForMember loads a meeting the user belongs to.
func meetingForMember(w http.ResponseWriter, r *http.Request, user *auth.User) (*channel.Channel, bool) {
	chID, err := strconv.ParseInt(r.FormValue("channel_id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid channel_id", http.StatusBadRequest)
		return nil, false
	}
	ch, err := channel.GetByID(chID)
	if err != nil || !ch.IsMeeting() || !channel.CanJoin(chID, user.ID, user.IsAdmin) {
		http.NotFound(w, r)
		return nil, false
	}
	return ch, true
}

// handleMeetingInfo: GET /api/meetings/info?channel_id=N
func handleMeetingInfo(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r)
	ch, ok := meetingForMember(w, r, user)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(meetingInfo(ch, user))
}

// handleMeetingManage: POST /api/meetings/manage channel_id=N action=…
// (lock, unlock, rotate, end, kick user_id=M) — the creator or an admin.
func handleMeetingManage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	user := userFromContext(r)
	ch, ok := meetingForMember(w, r, user)
	if !ok {
		return
	}
	if !user.IsAdmin && ch.CreatedBy != user.ID {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if ch.MeetingClosedAt > 0 {
		http.Error(w, "meeting has ended", http.StatusConflict)
		return
	}
	var err error
	switch action := r.FormValue("action"); action {
	case "lock", "unlock":
		if err = channel.SetMeetingLocked(ch.ID, action == "lock"); err == nil && action == "lock" {
			signaling.RevokeAbsentMeetingGuests(ch.ID)
		}
	case "rotate":
		if _, err = channel.RotateMeetingToken(ch.ID); err == nil {
			signaling.RevokeAbsentMeetingGuests(ch.ID)
		}
	case "end":
		if err = channel.EndMeeting(ch.ID); err == nil {
			signaling.EndMeetingCall(ch.ID)
		}
	case "kick":
		target, perr := strconv.ParseInt(r.FormValue("user_id"), 10, 64)
		if perr != nil || target == user.ID {
			http.Error(w, "invalid user_id", http.StatusBadRequest)
			return
		}
		signaling.KickFromMeeting(ch.ID, target)
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	if err != nil {
		logger.Error("meeting %d %s: %v", ch.ID, r.FormValue("action"), err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	logger.Info("meeting %d: %s by %s", ch.ID, r.FormValue("action"), user.Username)
	if ch, err = channel.GetByID(ch.ID); err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(meetingInfo(ch, user))
}

// handleMeetingLink: GET/POST /m/<token> — the link of a meeting.
func handleMeetingLink(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/m/")
	p := policyStore.Get()
	ch, err := channel.MeetingByToken(token)
	if !p.MeetingsEnabled && err == nil {
		err = channel.ErrMeetingNotFound
	}
	render := func(status int, data map[string]any) {
		data["CSRFToken"] = setCSRFCookie(w, r)
		data["Token"] = token
		data["GuestsAllowed"] = p.MeetingGuests
		data["RecordingEnabled"] = recorder != nil
		if ch != nil {
			data["Title"] = ch.MeetingTitle
			data["Recording"] = recorder != nil && recorder.State(ch.ID).Active
		}
		w.WriteHeader(status)
		templates["meeting.html"].ExecuteTemplate(w, "layout.html", data)
	}
	if errors.Is(err, channel.ErrMeetingNotFound) {
		render(http.StatusNotFound, map[string]any{"Error": "This meeting link is not valid. Ask the organizer for a new one."})
		return
	}
	if errors.Is(err, channel.ErrMeetingEnded) {
		render(http.StatusGone, map[string]any{"Ended": true})
		return
	}
	if err != nil {
		logger.Error("meeting link: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	// A signed-in user joins under their own name — after seeing the
	// recording notice, by a POST: a link opened from elsewhere must not
	// put anyone in a call by itself.
	user := auth.UserFromRequest(r)
	if user != nil && !user.IsActive {
		user = nil
	}
	if r.Method == http.MethodGet {
		data := map[string]any{"Next": "/m/" + token}
		if user != nil {
			data["SignedIn"] = user.Username
		}
		render(http.StatusOK, data)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cookieToken, cerr := r.Cookie("csrf_token")
	if cerr != nil || cookieToken.Value == "" || cookieToken.Value != r.FormValue("csrf_token") {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}
	if user != nil && r.FormValue("action") == "join" {
		if _, err := channel.JoinMeeting(token, user.ID); errors.Is(err, channel.ErrMeetingLocked) {
			render(http.StatusForbidden, map[string]any{"Error": "The organizer closed this meeting to new participants."})
			return
		} else if err != nil {
			logger.Error("join meeting %d: %v", ch.ID, err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, "/channels/"+url.PathEscape(ch.Name), http.StatusSeeOther)
		return
	}
	if !p.MeetingGuests {
		render(http.StatusForbidden, map[string]any{"Next": "/m/" + token, "Error": "Guests cannot join meetings on this server. Sign in."})
		return
	}
	guestName := strings.TrimSpace(r.FormValue("guest_name"))
	if !validGuestName(guestName) {
		render(http.StatusBadRequest, map[string]any{"Next": "/m/" + token, "Error": "Name must be 1-30 characters, on one line, without a colon"})
		return
	}
	session, _, err := channel.MeetingGuestSession(token, guestName)
	if errors.Is(err, channel.ErrMeetingLocked) {
		render(http.StatusForbidden, map[string]any{"Error": "The organizer closed this meeting to new participants."})
		return
	}
	if err != nil {
		logger.Error("meeting guest session: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	maxAge := int(ch.MeetingExpiresAt - time.Now().Unix())
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{
		Name: "guest_session", Value: session, Path: "/", HttpOnly: true,
		Secure: cfg.Auth.CookieSecure, SameSite: http.SameSiteLaxMode, MaxAge: maxAge,
	})
	http.Redirect(w, r, "/guest-app?t="+session, http.StatusSeeOther)
}

// autoJoinMeeting: the app opened at a meeting's channel (from its link)
// joins the call at once, not just its chat.
func autoJoinMeeting(name string, user *auth.User) map[string]any {
	if name == "" {
		return nil
	}
	ch, err := channel.GetByName(name)
	if err != nil || !ch.IsMeeting() || ch.MeetingEnded() || !channel.CanJoin(ch.ID, user.ID, user.IsAdmin) {
		return nil
	}
	return map[string]any{"id": ch.ID, "title": ch.DisplayName()}
}
