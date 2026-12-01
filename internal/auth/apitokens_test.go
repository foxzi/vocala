package auth

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/foxzi/vocala/internal/database"
)

func TestAPITokens(t *testing.T) {
	database.Init(filepath.Join(t.TempDir(), "a.db"))
	t.Cleanup(func() { database.DB.Close() })
	database.DB.Exec(`INSERT INTO users (id, username, password_hash, is_admin, is_active) VALUES (1, 'root', '-', 1, 1)`)

	secret, err := CreateAPIToken(1, "agent", 30)
	if err != nil {
		t.Fatal(err)
	}
	u, id, err := UserFromAPIToken(secret)
	if err != nil || u.ID != 1 || id == 0 {
		t.Fatalf("token: %+v %d %v", u, id, err)
	}
	if u.IsAdmin {
		t.Error("a token carries admin rights")
	}
	var stored string
	database.DB.QueryRow(`SELECT hash FROM api_tokens WHERE id = ?`, id).Scan(&stored)
	if stored == secret || stored == "" {
		t.Error("the secret itself is stored")
	}
	for i := 0; i < 4; i++ {
		CreateAPIToken(1, "more", 30)
	}
	if _, err := CreateAPIToken(1, "sixth", 30); !errors.Is(err, ErrTooManyTokens) {
		t.Errorf("sixth token: %v", err)
	}
	RevokeAPIToken(1, id)
	if _, _, err := UserFromAPIToken(secret); !errors.Is(err, ErrBadToken) {
		t.Errorf("revoked token: %v", err)
	}
	other, _ := CreateAPIToken(1, "x", 30) // a slot freed by the revoke
	database.DB.Exec(`UPDATE api_tokens SET expires_at_ms = 1 WHERE revoked_at_ms = 0 AND label = 'x'`)
	if _, _, err := UserFromAPIToken(other); !errors.Is(err, ErrBadToken) {
		t.Errorf("expired token: %v", err)
	}
	live, _ := ListAPITokens(1)
	alive := ""
	for _, tk := range live {
		if !tk.Revoked && tk.Label == "more" {
			alive = tk.Label
		}
	}
	if alive == "" {
		t.Fatal("no live token left for the deactivation check")
	}
	third, _ := CreateAPIToken(1, "y", 30)
	_ = third
	SetUserActive(1, false)
	var left int
	database.DB.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE revoked_at_ms = 0`).Scan(&left)
	if left != 0 {
		t.Errorf("tokens alive after deactivation: %d", left)
	}
	if _, _, err := UserFromAPIToken("not-a-token"); !errors.Is(err, ErrBadToken) {
		t.Errorf("garbage: %v", err)
	}
}
