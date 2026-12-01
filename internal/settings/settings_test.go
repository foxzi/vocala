package settings

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.Exec(`CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT)`)
	db.Exec(`INSERT INTO users VALUES (7, 'root')`)
	return db
}

func TestSetValidateAndReload(t *testing.T) {
	db := openDB(t)
	s, err := Open(db, Defaults(), []string{"meeting_guests"})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Get().Record[KindPublic].Who; got != WhoAdmin {
		t.Fatalf("default public = %q", got)
	}
	changed, err := s.Set(map[string]string{"record.public.who": "member", "record.public.auto": "true", "audio_retention_days": "3"}, 7)
	if err != nil || len(changed) != 3 {
		t.Fatalf("Set = %v, %v", changed, err)
	}
	if _, err := s.Set(map[string]string{"audio_retention_days": "-1"}, 7); err == nil {
		t.Error("a negative number was accepted")
	}
	if _, err := s.Set(map[string]string{"record.dm.who": "everyone"}, 7); err == nil {
		t.Error("an unknown 'who' was accepted")
	}
	if _, err := s.Set(map[string]string{"meeting_guests": "false"}, 7); !errors.Is(err, ErrLocked) {
		t.Errorf("locked key: %v, want ErrLocked", err)
	}
	// A restart reads what was saved.
	s2, err := Open(db, Defaults(), nil)
	if err != nil {
		t.Fatal(err)
	}
	p := s2.Get()
	if p.Record[KindPublic].Who != WhoMember || !p.Record[KindPublic].Auto || p.AudioRetentionDays != 3 {
		t.Fatalf("after reload: %+v", p)
	}
	log, err := s2.Log(10)
	if err != nil || len(log) != 3 || log[0].By != "root" {
		t.Fatalf("log = %+v, %v", log, err)
	}
}

// A locked key keeps the config's value even if the database has another.
func TestLockedKeyIgnoresSavedValue(t *testing.T) {
	db := openDB(t)
	s, _ := Open(db, Defaults(), nil)
	s.Set(map[string]string{"mix_enabled": "false"}, 7)
	locked, err := Open(db, Defaults(), []string{"mix_enabled"})
	if err != nil {
		t.Fatal(err)
	}
	if !locked.Get().MixEnabled {
		t.Fatal("the saved value overrode a key locked in config.yaml")
	}
	if _, err := Open(db, Defaults(), []string{"no_such_key"}); err == nil {
		t.Error("an unknown locked key was accepted")
	}
}
