package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/foxzi/vocala/internal/auth"
	"github.com/foxzi/vocala/internal/database"
	"github.com/foxzi/vocala/internal/logger"
	"github.com/foxzi/vocala/internal/recording"
	"golang.org/x/time/rate"
)

// The read-only API and MCP server for the platform's agent (ADR-0002 §8).
// A personal token gives its owner's access as a non-admin: an admin's
// token does not open other people's direct calls to an agent.

type apiCtxKey struct{}

type apiCaller struct {
	user    *auth.User
	tokenID int64
}

var (
	apiLimitersMu sync.Mutex
	apiLimiters   = map[int64]*rate.Limiter{}
)

// apiLimiter allows 60 requests a minute per token, in bursts of 20.
func apiLimiter(tokenID int64) *rate.Limiter {
	apiLimitersMu.Lock()
	defer apiLimitersMu.Unlock()
	l := apiLimiters[tokenID]
	if l == nil {
		l = rate.NewLimiter(rate.Every(time.Second), 20)
		apiLimiters[tokenID] = l
	}
	return l
}

func apiError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// requireAPIToken authenticates a Bearer token.
func requireAPIToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !policyStore.Get().APIEnabled || recorder == nil {
			apiError(w, http.StatusNotFound, "the API is turned off on this server")
			return
		}
		secret, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			apiError(w, http.StatusUnauthorized, "a Vocala API token is required: Authorization: Bearer vcl_…")
			return
		}
		user, tokenID, err := auth.UserFromAPIToken(strings.TrimSpace(secret))
		if errors.Is(err, auth.ErrBadToken) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			apiError(w, http.StatusUnauthorized, "the token is unknown, expired or revoked")
			return
		}
		if err != nil {
			logger.Error("api: token: %v", err)
			apiError(w, http.StatusInternalServerError, "internal error")
			return
		}
		if !apiLimiter(tokenID).Allow() {
			apiError(w, http.StatusTooManyRequests, "too many requests, at most 60 a minute")
			return
		}
		logger.Info("api: %s %s by user %d (token %d)", r.Method, r.URL.Path, user.ID, tokenID)
		next(w, r.WithContext(context.WithValue(r.Context(), apiCtxKey{}, apiCaller{user: user, tokenID: tokenID})))
	}
}

func callerOf(r *http.Request) apiCaller {
	c, _ := r.Context().Value(apiCtxKey{}).(apiCaller)
	return c
}

// recordingAPI is a recording as the API and the agent see it.
type recordingAPI struct {
	ID               int64    `json:"id"`
	Channel          string   `json:"channel"`
	ChannelKind      string   `json:"channel_kind"`
	StartedAt        string   `json:"started_at"`
	DurationSeconds  int64    `json:"duration_seconds"`
	Participants     []string `json:"participants"`
	TranscriptStatus string   `json:"transcript_status"`
	Incomplete       []string `json:"incomplete,omitempty"`
}

func toAPI(r recording.Recording) recordingAPI {
	seen := map[string]bool{}
	names := []string{}
	for _, s := range r.Segments {
		if !seen[s.Name] {
			seen[s.Name] = true
			names = append(names, s.Name)
		}
	}
	dur := int64(0)
	if r.EndedAt > r.StartedAt {
		dur = (r.EndedAt - r.StartedAt) / 1000
	}
	status := r.TranscriptStatus
	if status == "" {
		status = "none"
	}
	return recordingAPI{
		ID: r.ID, Channel: r.ChannelName, ChannelKind: r.ChannelKind,
		StartedAt:       time.UnixMilli(r.StartedAt).Format(time.RFC3339),
		DurationSeconds: dur, Participants: names, TranscriptStatus: status, Incomplete: r.Incomplete,
	}
}

// parseTime accepts 2026-12-01, RFC 3339 or unix milliseconds; "" is 0.
func parseTime(v string) (int64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, nil
	}
	if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
		return ms, nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, v, time.Local); err == nil {
			return t.UnixMilli(), nil
		}
	}
	return 0, fmt.Errorf("time %q: use 2026-12-01, RFC 3339 or unix milliseconds", v)
}

func clampLimit(v string, def, max int) int {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return min(n, max)
}

type listQuery struct {
	from, to, channelID int64
	participant         string
	limit, offset       int
}

func listRecordings(c apiCaller, q listQuery) ([]recordingAPI, error) {
	list, err := recorder.ListAccessible(c.user.ID, q.from, q.to, q.channelID, q.participant, q.limit, q.offset)
	if err != nil {
		return nil, err
	}
	out := make([]recordingAPI, 0, len(list))
	for _, r := range list {
		out = append(out, toAPI(r))
	}
	return out, nil
}

// handleAPIRecordings: GET /api/v1/recordings?from=&to=&channel=&participant=&limit=&offset=
func handleAPIRecordings(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, err1 := parseTime(q.Get("from"))
	to, err2 := parseTime(q.Get("to"))
	if err := errors.Join(err1, err2); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	chID, _ := strconv.ParseInt(q.Get("channel"), 10, 64)
	offset, _ := strconv.Atoi(q.Get("offset"))
	list, err := listRecordings(callerOf(r), listQuery{from, to, chID, q.Get("participant"), clampLimit(q.Get("limit"), 50, 200), max(0, offset)})
	if err != nil {
		logger.Error("api: list recordings: %v", err)
		apiError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeAPI(w, list)
}

func writeAPI(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

// transcriptFor returns a recording's lines if the caller may see it.
func transcriptFor(c apiCaller, id int64) (recording.Recording, []recording.TranscriptLine, error) {
	ok, err := recorder.CanAccess(id, c.user.ID)
	if err != nil {
		return recording.Recording{}, nil, err
	}
	if !ok {
		return recording.Recording{}, nil, recording.ErrNotFound
	}
	rec, err := recorder.Get(id)
	if err != nil {
		return rec, nil, err
	}
	lines, err := recorder.TranscriptLines(id)
	return rec, lines, err
}

// handleAPITranscript: GET /api/v1/recordings/{id}/transcript[?format=json]
func handleAPITranscript(w http.ResponseWriter, r *http.Request, id int64) {
	rec, lines, err := transcriptFor(callerOf(r), id)
	if errors.Is(err, recording.ErrNotFound) {
		apiError(w, http.StatusNotFound, "no such recording")
		return
	}
	if err != nil {
		logger.Error("api: transcript %d: %v", id, err)
		apiError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if rec.TranscriptStatus != recording.TranscriptReady {
		apiError(w, http.StatusConflict, "the transcript is not ready (status: "+rec.TranscriptStatus+")")
		return
	}
	if r.URL.Query().Get("format") == "json" {
		writeAPI(w, map[string]any{"recording": toAPI(rec), "lines": lines})
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, transcriptText(rec, lines))
}

func clock(ms int64) string {
	s := ms / 1000
	return fmt.Sprintf("%02d:%02d:%02d", s/3600, s/60%60, s%60)
}

// transcriptText renders the lines for a reader or an agent.
func transcriptText(rec recording.Recording, lines []recording.TranscriptLine) string {
	var b strings.Builder
	a := toAPI(rec)
	fmt.Fprintf(&b, "# %s, %s\n\nParticipants: %s.\n\n", a.Channel, a.StartedAt, strings.Join(a.Participants, ", "))
	for _, l := range lines {
		fmt.Fprintf(&b, "[%s] %s: %s\n", clock(l.AtMs), l.Speaker, l.Text)
	}
	return b.String()
}

// handleAPISearch: GET /api/v1/search?q=&from=&to=&limit=&offset=
func handleAPISearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, err1 := parseTime(q.Get("from"))
	to, err2 := parseTime(q.Get("to"))
	if err := errors.Join(err1, err2); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	hits, err := searchTranscripts(callerOf(r), q.Get("q"), from, to, clampLimit(q.Get("limit"), 50, 200), max(0, offset))
	if errors.Is(err, recording.ErrQuery) || errors.Is(err, errSearchOff) {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		logger.Error("api: search: %v", err)
		apiError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeAPI(w, hits)
}

var errSearchOff = errors.New("search is not available on this server (built without full-text search)")

func searchTranscripts(c apiCaller, query string, from, to int64, limit, offset int) ([]recording.SearchHit, error) {
	if !database.SearchAvailable {
		return nil, errSearchOff
	}
	return recorder.Search(c.user.ID, query, from, to, limit, offset)
}

// handleAPIv1 routes /api/v1/.
func handleAPIv1(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		apiError(w, http.StatusMethodNotAllowed, "only GET")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	switch {
	case path == "/recordings":
		handleAPIRecordings(w, r)
	case path == "/search":
		handleAPISearch(w, r)
	case strings.HasPrefix(path, "/recordings/") && strings.HasSuffix(path, "/transcript"):
		id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/recordings/"), "/transcript"), 10, 64)
		if err != nil {
			apiError(w, http.StatusNotFound, "no such recording")
			return
		}
		handleAPITranscript(w, r, id)
	default:
		apiError(w, http.StatusNotFound, "not found")
	}
}
