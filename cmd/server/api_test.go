package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/foxzi/vocala/internal/auth"
	"github.com/foxzi/vocala/internal/channel"
	"github.com/foxzi/vocala/internal/config"
	"github.com/foxzi/vocala/internal/database"
	"github.com/foxzi/vocala/internal/recording"
	"github.com/foxzi/vocala/internal/settings"
	"github.com/foxzi/vocala/internal/storage"
)

// apiWorld: alice (admin) and bob; a public channel with a recording whose
// transcript mentions nginx, and a direct call of alice and carol.
type apiWorld struct {
	public, dm int64 // recording ids
	aliceToken string
	bobToken   string
}

func newAPIWorld(t *testing.T) apiWorld {
	t.Helper()
	dir := t.TempDir()
	database.Init(filepath.Join(dir, "test.db"))
	t.Cleanup(func() { database.DB.Close() })
	oldCfg, oldPolicy, oldRec := cfg, policyStore, recorder
	t.Cleanup(func() { cfg, policyStore, recorder = oldCfg, oldPolicy, oldRec })
	cfg = config.Default()
	store, err := settings.Open(database.DB, keepAll(), nil)
	if err != nil {
		t.Fatal(err)
	}
	policyStore = store
	blobs, _ := storage.NewLocal(filepath.Join(dir, "storage"))
	m, err := recording.NewManager(database.DB, blobs, recording.Config{TmpDir: filepath.Join(dir, "tmp"), Policy: keepAll})
	if err != nil {
		t.Fatal(err)
	}
	recorder = m
	database.DB.Exec(`INSERT INTO users (id, username, password_hash, is_admin, is_active) VALUES (1, 'alice', '-', 1, 1), (2, 'bob', '-', 0, 1), (3, 'carol', '-', 0, 1)`)
	database.DB.Exec(`INSERT INTO channels (id, name, created_by) VALUES (10, 'general', 1)`)
	database.DB.Exec(`INSERT INTO channels (id, name, created_by, is_private, is_dm, dm_user_a, dm_user_b) VALUES (11, 'dm-1-3', 1, 1, 1, 1, 3)`)
	rec := func(ch int64, text string) int64 {
		st, err := m.Start(ch, 1, "alice")
		if err != nil {
			t.Fatal(err)
		}
		sendTone(m, ch, 1, "alice")
		m.Stop(ch)
		m.Wait()
		database.DB.Exec(`UPDATE recordings SET transcript_status = 'ready' WHERE id = ?`, st.RecordingID)
		m.StoreTranscriptLines(st.RecordingID, []recording.TranscriptLine{{AtMs: 61000, Speaker: "alice", Text: text}})
		return st.RecordingID
	}
	w := apiWorld{public: rec(10, "Делаем зеркало через nginx"), dm: rec(11, "Личное про nginx")}
	w.aliceToken, _ = auth.CreateAPIToken(1, "agent", 30)
	w.bobToken, _ = auth.CreateAPIToken(2, "agent", 30)
	return w
}

func apiGet(token, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	requireAPIToken(handleAPIv1)(w, r)
	return w
}

func TestAPIAccessAndSearch(t *testing.T) {
	w := newAPIWorld(t)
	if r := apiGet("", "/api/v1/recordings"); r.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", r.Code)
	}
	if r := apiGet("vcl_nope", "/api/v1/recordings"); r.Code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", r.Code)
	}
	var list []recordingAPI
	json.Unmarshal(apiGet(w.bobToken, "/api/v1/recordings").Body.Bytes(), &list)
	if len(list) != 1 || list[0].ID != w.public {
		t.Fatalf("bob's list = %+v, want only the public channel's", list)
	}
	// An admin's token is not an admin: alice sees her own DM, not more
	// than a participant would.
	json.Unmarshal(apiGet(w.aliceToken, "/api/v1/recordings").Body.Bytes(), &list)
	if len(list) != 2 {
		t.Fatalf("alice's list = %d recordings, want 2", len(list))
	}
	if r := apiGet(w.bobToken, fmt.Sprintf("/api/v1/recordings/%d/transcript", w.dm)); r.Code != http.StatusNotFound {
		t.Errorf("bob reads alice's DM: %d", r.Code)
	}
	r := apiGet(w.bobToken, fmt.Sprintf("/api/v1/recordings/%d/transcript", w.public))
	if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "[00:01:01] alice: Делаем зеркало") {
		t.Errorf("transcript: %d %q", r.Code, r.Body.String())
	}
	if database.SearchAvailable {
		var hits []recording.SearchHit
		json.Unmarshal(apiGet(w.bobToken, "/api/v1/search?q="+url.QueryEscape("NGINX")).Body.Bytes(), &hits)
		if len(hits) != 1 || hits[0].RecordingID != w.public {
			t.Errorf("bob's search = %+v, want the public line only", hits)
		}
	}
	policyStore.Set(map[string]string{"api_enabled": "false"}, 1)
	if r := apiGet(w.bobToken, "/api/v1/recordings"); r.Code != http.StatusNotFound {
		t.Errorf("API turned off: %d", r.Code)
	}
}

func mcpCall(t *testing.T, token, body string) map[string]any {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	requireAPIToken(handleMCP)(w, r)
	if w.Code == http.StatusAccepted {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("mcp answer %d %q", w.Code, w.Body.String())
	}
	return out
}

func TestMCP(t *testing.T) {
	w := newAPIWorld(t)
	init := mcpCall(t, w.bobToken, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if res, _ := init["result"].(map[string]any); res["protocolVersion"] != "2025-06-18" {
		t.Fatalf("initialize: %v", init)
	}
	if out := mcpCall(t, w.bobToken, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); out != nil {
		t.Errorf("a notification got an answer: %v", out)
	}
	tools := mcpCall(t, w.bobToken, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if list := tools["result"].(map[string]any)["tools"].([]any); len(list) != 3 {
		t.Fatalf("tools = %d", len(list))
	}
	call := mcpCall(t, w.bobToken, fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_transcript","arguments":{"recording_id":%d}}}`, w.public))
	text := call["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.HasPrefix(text, dataNotice) || !strings.Contains(text, "зеркало") {
		t.Errorf("get_transcript: %q", text)
	}
	denied := mcpCall(t, w.bobToken, fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_transcript","arguments":{"recording_id":%d}}}`, w.dm))
	if denied["result"].(map[string]any)["isError"] != true {
		t.Errorf("bob read a DM through MCP: %v", denied)
	}
}

func post(user *auth.User, h http.HandlerFunc, path string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r = r.WithContext(context.WithValue(r.Context(), userCtxKey, user))
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// Whoever started a recording deletes it; an admin any recording.
func TestDeleteRecordingRights(t *testing.T) {
	w := newAPIWorld(t)
	bob := &auth.User{ID: 2, Username: "bob"}
	form := url.Values{"recording_id": {fmt.Sprint(w.public)}}
	if r := post(bob, handleRecordingDelete, "/api/recordings/delete", form); r.Code != http.StatusForbidden {
		t.Fatalf("bob deletes alice's recording: %d", r.Code)
	}
	if r := post(&auth.User{ID: 1, Username: "alice", IsAdmin: true}, handleRecordingDelete, "/api/recordings/delete", form); r.Code != http.StatusNoContent {
		t.Fatalf("admin delete: %d %s", r.Code, r.Body.String())
	}
	if _, err := recorder.Get(w.public); err == nil {
		t.Error("recording still there")
	}
}

// A guest joins a meeting by its link under the name they give.
func TestMeetingLinkGuest(t *testing.T) {
	newAPIWorld(t)
	oldTpl := templates
	t.Cleanup(func() { templates = oldTpl })
	t.Chdir("../..") // templates are read from web/templates
	templates = loadTemplates()
	ch, err := channel.CreateMeeting("Планёрка", 1, 7)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/m/"+ch.MeetingToken, strings.NewReader("csrf_token=x&guest_name=Иван"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: "csrf_token", Value: "x"})
	w := httptest.NewRecorder()
	handleMeetingLink(w, r)
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/guest-app?t=") {
		t.Fatalf("guest join: %d %q", w.Code, w.Header().Get("Location"))
	}
	bad := httptest.NewRequest(http.MethodPost, "/m/"+ch.MeetingToken, strings.NewReader("csrf_token=x&guest_name="+url.QueryEscape("x\n[00:00:01] Admin")))
	bad.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	bad.AddCookie(&http.Cookie{Name: "csrf_token", Value: "x"})
	w = httptest.NewRecorder()
	handleMeetingLink(w, bad)
	if w.Code != http.StatusBadRequest {
		t.Errorf("a name with a line break: %d", w.Code)
	}
}

// The address shown for the platform's admin is how people reach the
// server: https behind the reverse proxy, without /mcp.
func TestPublicBaseURL(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "http://ch.example.com/account/tokens", nil)
	if got := publicBaseURL(r); got != "http://ch.example.com" {
		t.Errorf("plain: %q", got)
	}
	r.Header.Set("X-Forwarded-Proto", "https")
	if got := publicBaseURL(r); got != "https://ch.example.com" {
		t.Errorf("behind the proxy: %q", got)
	}
}
