package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/foxzi/vocala/internal/auth"
	"github.com/foxzi/vocala/internal/database"
	"github.com/foxzi/vocala/internal/logger"
	"github.com/foxzi/vocala/internal/recording"
	"github.com/foxzi/vocala/internal/settings"
)

func formatMs(ms int64) string {
	return time.UnixMilli(ms).Format(time.RFC3339)
}

// policyStore holds the admin's recording settings (ADR-0002 §0).
var policyStore *settings.Store

// openPolicy loads the settings: defaults from config.yaml (recording.settings
// and the pre-0.9 retention_days), what the admin saved, locked keys.
func openPolicy() {
	defaults := settings.Defaults()
	for key, value := range cfg.Recording.Settings {
		applyDefault(&defaults, key, value)
	}
	if days := cfg.Recording.RetentionDays; days > 0 {
		logger.Warn("config: recording.retention_days is from before 0.9; read as transcript_retention_days = %d (audio is now kept separately, see the admin page)", days)
		applyDefault(&defaults, "transcript_retention_days", strconv.Itoa(days))
	}
	// A server with recordings from before ADR-0002 confirms its first
	// retention pass: it may delete audio kept so far. Decided once, at the
	// first start of 0.9, and kept: a fresh server stays armed after its
	// first recordings.
	if _, inConfig := cfg.Recording.Settings["retention_armed"]; !inConfig {
		var n int
		database.DB.QueryRow(`SELECT COUNT(*) FROM recordings`).Scan(&n)
		defaults.RetentionArmed = n == 0
	}
	store, err := settings.Open(database.DB, defaults, cfg.Recording.Locked)
	if err != nil {
		logger.Fatal("settings:", err)
	}
	if err := store.Persist("retention_armed", 0); err != nil {
		logger.Error("settings: %v", err)
	}
	policyStore = store
}

func applyDefault(p *settings.Policy, key, value string) {
	tmp, err := settings.Apply(*p, key, value)
	if err != nil {
		logger.Warn("config: recording.settings.%s: %v", key, err)
		return
	}
	*p = tmp
}

type settingRow struct {
	Key, Label, Value string
	Locked            bool
	Bool              bool
}

func settingRows(keys ...string) []settingRow {
	out := make([]settingRow, 0, len(keys))
	for _, k := range keys {
		v := policyStore.Value(k)
		out = append(out, settingRow{Key: k, Label: settings.Label(k), Value: v, Locked: policyStore.Locked(k),
			Bool: v == "true" || v == "false"})
	}
	return out
}

type kindRow struct {
	Kind, Title   string
	Who           string
	Auto          bool
	WhoLocked     bool
	AutoLocked    bool
	WhoKey, AutoK string
}

var kindTitles = map[settings.Kind]string{
	settings.KindPublic:  "Public channels",
	settings.KindPrivate: "Private channels",
	settings.KindDM:      "Direct calls",
	settings.KindGroup:   "Group calls",
	settings.KindMeeting: "Meetings by link",
}

// handleAdminRecording: GET /admin/recording — the recording settings.
func handleAdminRecording(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	renderAdminRecording(w, r, nil, "")
}

func renderAdminRecording(w http.ResponseWriter, r *http.Request, preview *pendingChange, errMsg string) {
	p := policyStore.Get()
	var kinds []kindRow
	for _, k := range settings.Kinds {
		wk, ak := "record."+string(k)+".who", "record."+string(k)+".auto"
		kinds = append(kinds, kindRow{
			Kind: string(k), Title: kindTitles[k], Who: string(p.Record[k].Who), Auto: p.Record[k].Auto,
			WhoKey: wk, AutoK: ak, WhoLocked: policyStore.Locked(wk), AutoLocked: policyStore.Locked(ak),
		})
	}
	log, err := policyStore.Log(30)
	if err != nil {
		logger.Error("settings log: %v", err)
	}
	data := map[string]any{
		"CSRFToken":       setCSRFCookie(w, r),
		"Flash":           r.URL.Query().Get("flash"),
		"Error":           errMsg,
		"Enabled":         recorder != nil,
		"Kinds":           kinds,
		"Retention":       settingRows("tracks_retention_hours", "audio_retention_days", "transcript_retention_days", "min_speech_seconds", "mix_enabled"),
		"Meetings":        settingRows("meetings_enabled", "meeting_guests", "meeting_link_days"),
		"API":             settingRows("api_enabled", "api_token_max_days"),
		"Log":             log,
		"Preview":         preview,
		"Armed":           p.RetentionArmed,
		"Transcription":   transcriber != nil,
		"SearchAvailable": database.SearchAvailable,
		"BaseURL":         publicBaseURL(r),
		"MaxHours":        cfg.Recording.MaxHours,
	}
	if recorder != nil {
		data["Mixing"] = recorder.Mixing()
		data["FFmpeg"] = ffmpegPath != ""
		data["MixQueue"] = recorder.MixQueueLength()
		data["TranscriptQueue"] = recorder.TranscriptQueueLength()
		if !p.RetentionArmed {
			if would, err := recorder.Retain(p, time.Now(), true); err == nil {
				data["FirstCleanup"] = would.String()
			}
		}
		if cfg.Storage.Backend == "" || cfg.Storage.Backend == "local" {
			data["DiskUsage"] = humanBytes(dirSize(storageDir()))
		}
	}
	if errMsg != "" {
		w.WriteHeader(http.StatusBadRequest)
	}
	templates["admin_recording.html"].ExecuteTemplate(w, "layout.html", data)
}

// pendingChange is a save that shortens retention: shown first, with what
// it would delete, and saved only when confirmed.
type pendingChange struct {
	Fields map[string]string
	Effect string
}

// handleAdminRecordingSave: POST /admin/recording — save the settings.
func handleAdminRecordingSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	user := userFromContext(r)
	switch r.FormValue("action") {
	case "arm":
		if _, err := policyStore.Set(map[string]string{"retention_armed": "true"}, user.ID); err != nil {
			renderAdminRecording(w, r, nil, err.Error())
			return
		}
		logger.Info("settings: retention cleanup confirmed by %s", user.Username)
		go runRetention()
		http.Redirect(w, r, "/admin/recording?flash="+url.QueryEscape("Cleanup confirmed and started"), http.StatusSeeOther)
		return
	case "check":
		msg := "Speech service: not configured"
		if speechCheck != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			if err := speechCheck(ctx); err != nil {
				msg = "Speech service: " + err.Error()
			} else {
				msg = "Speech service answers"
			}
		}
		http.Redirect(w, r, "/admin/recording?flash="+url.QueryEscape(msg), http.StatusSeeOther)
		return
	}

	changes := map[string]string{}
	for _, key := range settings.Keys() {
		if key == "retention_armed" {
			continue
		}
		if strings.HasSuffix(key, ".auto") || isBoolKey(key) {
			// An unchecked checkbox is not sent at all.
			if r.PostForm.Has(key + "__present") {
				changes[key] = strconv.FormatBool(r.PostForm.Get(key) == "on" || r.PostForm.Get(key) == "true")
			}
			continue
		}
		if r.PostForm.Has(key) {
			changes[key] = strings.TrimSpace(r.PostForm.Get(key))
		}
	}
	next, err := policyStore.Validate(changes)
	if err != nil {
		renderAdminRecording(w, r, nil, err.Error())
		return
	}
	prev := policyStore.Get()
	if recorder != nil && r.FormValue("confirm") != "1" && shortens(prev, next) && next.RetentionArmed {
		before, err1 := recorder.Retain(prev, time.Now(), true)
		after, err2 := recorder.Retain(next, time.Now(), true)
		if err := errors.Join(err1, err2); err != nil {
			logger.Error("settings preview: %v", err)
		}
		effect := recording.Retention{
			Recordings: after.Recordings - before.Recordings,
			Tracks:     after.Tracks - before.Tracks,
			Mixes:      after.Mixes - before.Mixes,
		}
		if !effect.Empty() {
			renderAdminRecording(w, r, &pendingChange{Fields: changes, Effect: effect.String()}, "")
			return
		}
	}
	done, err := policyStore.Set(changes, user.ID)
	if err != nil {
		renderAdminRecording(w, r, nil, err.Error())
		return
	}
	for _, c := range done {
		logger.Info("settings: %s changed %s: %s -> %s", user.Username, c.Key, c.Old, c.New)
	}
	if len(done) > 0 {
		go runRetention()
	}
	http.Redirect(w, r, "/admin/recording?flash="+url.QueryEscape(strconv.Itoa(len(done))+" settings changed"), http.StatusSeeOther)
}

func isBoolKey(key string) bool {
	v := policyStore.Value(key)
	return v == "true" || v == "false"
}

// shortens reports whether next keeps anything for less time than prev.
// For audio and transcripts 0 is "forever"; for tracks 0 is "as soon as the
// transcript and the mix are ready", the shortest.
func shortens(prev, next settings.Policy) bool {
	days := func(a, b int) bool { return b != 0 && (a == 0 || b < a) }
	return next.TracksRetentionHours < prev.TracksRetentionHours ||
		days(prev.AudioRetentionDays, next.AudioRetentionDays) ||
		days(prev.TranscriptRetentionDays, next.TranscriptRetentionDays) ||
		prev.MixEnabled != next.MixEnabled
}

func dirSize(dir string) int64 {
	var total int64
	filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return strconv.FormatFloat(float64(n)/float64(div), 'f', 1, 64) + " " + string("KMGTPE"[exp]) + "B"
}

// --- Personal API tokens (ADR-0002 §8) ---

// handleAccountTokens: GET /account/tokens
func handleAccountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	renderTokens(w, r, "", "")
}

func renderTokens(w http.ResponseWriter, r *http.Request, secret, errMsg string) {
	user := userFromContext(r)
	tokens, err := auth.ListAPITokens(user.ID)
	if err != nil {
		logger.Error("list api tokens: %v", err)
	}
	p := policyStore.Get()
	templates["account_tokens.html"].ExecuteTemplate(w, "layout.html", map[string]any{
		"CSRFToken": setCSRFCookie(w, r),
		"Tokens":    tokens,
		"Secret":    secret,
		"Error":     errMsg,
		"Enabled":   p.APIEnabled && recorder != nil,
		"MaxDays":   p.APITokenMaxDays,
		"BaseURL":   publicBaseURL(r),
		"MCPURL":    publicBaseURL(r) + "/mcp",
		"Now":       time.Now(),
	})
}

// handleAccountTokensPost: POST /account/tokens action=create|revoke
func handleAccountTokensPost(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	user := userFromContext(r)
	p := policyStore.Get()
	switch r.FormValue("action") {
	case "create":
		if !p.APIEnabled {
			renderTokens(w, r, "", "The API is turned off on this server")
			return
		}
		days, err := strconv.Atoi(r.FormValue("days"))
		if err != nil || days <= 0 || days > p.APITokenMaxDays {
			days = p.APITokenMaxDays
		}
		secret, err := auth.CreateAPIToken(user.ID, r.FormValue("label"), days)
		if errors.Is(err, auth.ErrTooManyTokens) {
			renderTokens(w, r, "", "At most 5 active tokens: revoke one first")
			return
		}
		if err != nil {
			logger.Error("create api token: %v", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		logger.Info("api token created by %s", user.Username)
		w.Header().Set("Cache-Control", "no-store")
		renderTokens(w, r, secret, "")
	case "revoke":
		id, _ := strconv.ParseInt(r.FormValue("token_id"), 10, 64)
		if err := auth.RevokeAPIToken(user.ID, id); err != nil {
			logger.Error("revoke api token: %v", err)
		}
		logger.Info("api token %d revoked by %s", id, user.Username)
		http.Redirect(w, r, "/account/tokens", http.StatusSeeOther)
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
	}
}

// publicBaseURL is this server's address as people reach it: what the
// platform's admin enters as the Vocala address when installing the app.
func publicBaseURL(r *http.Request) string {
	scheme := "https"
	if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}
