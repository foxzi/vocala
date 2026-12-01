// Package settings keeps the recording policy an admin changes in the web
// interface (ADR-0002 §0): who may record in which kind of channel, how long
// audio and text are kept, meetings and the API. config.yaml gives the
// defaults and may lock a key; the database holds what the admin changed;
// every change is logged.
package settings

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Kind is the kind of channel a policy applies to.
type Kind string

const (
	KindPublic  Kind = "public"
	KindPrivate Kind = "private"
	KindDM      Kind = "dm"
	KindGroup   Kind = "group"
	KindMeeting Kind = "meeting"
)

// Kinds lists every kind in the order the admin page shows them.
var Kinds = []Kind{KindPublic, KindPrivate, KindDM, KindGroup, KindMeeting}

// Who may start and stop a recording.
type Who string

const (
	WhoAdmin  Who = "admin"
	WhoMember Who = "member"
	WhoNobody Who = "nobody"
)

// KindPolicy is the recording rule of one kind of channel.
type KindPolicy struct {
	Who  Who
	Auto bool // start recording when the first participant joins the call
}

// Policy is the whole set of settings. Durations: 0 keeps forever (or, for
// tracks, until the transcript and the mix are ready).
type Policy struct {
	Record map[Kind]KindPolicy

	TracksRetentionHours    int
	AudioRetentionDays      int
	TranscriptRetentionDays int
	MixEnabled              bool
	MinSpeechSeconds        int

	MeetingsEnabled bool
	MeetingGuests   bool
	MeetingLinkDays int

	APIEnabled      bool
	APITokenMaxDays int

	// RetentionArmed is false on a server that had recordings before
	// ADR-0002: the first cleanup waits for the admin to see what it
	// deletes and confirm.
	RetentionArmed bool
}

// Defaults are the settings of a fresh server (ADR-0002).
func Defaults() Policy {
	return Policy{
		Record: map[Kind]KindPolicy{
			KindPublic:  {Who: WhoAdmin},
			KindPrivate: {Who: WhoMember},
			KindDM:      {Who: WhoMember},
			KindGroup:   {Who: WhoMember},
			KindMeeting: {Who: WhoMember},
		},
		TracksRetentionHours:    24,
		AudioRetentionDays:      7,
		TranscriptRetentionDays: 0,
		MixEnabled:              true,
		MinSpeechSeconds:        30,
		MeetingsEnabled:         true,
		MeetingGuests:           true,
		MeetingLinkDays:         7,
		APIEnabled:              true,
		APITokenMaxDays:         365,
		RetentionArmed:          true,
	}
}

func (p Policy) clone() Policy {
	c := p
	c.Record = make(map[Kind]KindPolicy, len(p.Record))
	for k, v := range p.Record {
		c.Record[k] = v
	}
	return c
}

// field describes one key: how to read it from and write it to a Policy.
type field struct {
	key   string
	label string
	get   func(*Policy) string
	set   func(*Policy, string) error
}

func intField(key, label string, min, max int, ptr func(*Policy) *int) field {
	return field{
		key: key, label: label,
		get: func(p *Policy) string { return strconv.Itoa(*ptr(p)) },
		set: func(p *Policy, v string) error {
			n, err := strconv.Atoi(v)
			if err != nil || n < min || n > max {
				return fmt.Errorf("%s: a whole number from %d to %d", label, min, max)
			}
			*ptr(p) = n
			return nil
		},
	}
}

func boolField(key, label string, ptr func(*Policy) *bool) field {
	return field{
		key: key, label: label,
		get: func(p *Policy) string { return strconv.FormatBool(*ptr(p)) },
		set: func(p *Policy, v string) error {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("%s: true or false", label)
			}
			*ptr(p) = b
			return nil
		},
	}
}

var fields = func() []field {
	fs := []field{
		intField("tracks_retention_hours", "Participant tracks, hours", 0, 24*365, func(p *Policy) *int { return &p.TracksRetentionHours }),
		intField("audio_retention_days", "Recording audio, days", 0, 3650, func(p *Policy) *int { return &p.AudioRetentionDays }),
		intField("transcript_retention_days", "Transcripts, days", 0, 36500, func(p *Policy) *int { return &p.TranscriptRetentionDays }),
		boolField("mix_enabled", "Mix tracks into one file", func(p *Policy) *bool { return &p.MixEnabled }),
		intField("min_speech_seconds", "Shortest recording kept, seconds", 0, 3600, func(p *Policy) *int { return &p.MinSpeechSeconds }),
		boolField("meetings_enabled", "Meetings by link", func(p *Policy) *bool { return &p.MeetingsEnabled }),
		boolField("meeting_guests", "Guests in meetings", func(p *Policy) *bool { return &p.MeetingGuests }),
		intField("meeting_link_days", "Meeting link, days", 1, 365, func(p *Policy) *int { return &p.MeetingLinkDays }),
		boolField("api_enabled", "API and MCP for the platform", func(p *Policy) *bool { return &p.APIEnabled }),
		intField("api_token_max_days", "API token lifetime, days", 1, 3650, func(p *Policy) *int { return &p.APITokenMaxDays }),
		boolField("retention_armed", "Retention cleanup confirmed", func(p *Policy) *bool { return &p.RetentionArmed }),
	}
	for _, k := range Kinds {
		k := k
		fs = append(fs,
			field{
				key: "record." + string(k) + ".who", label: "Who records in " + string(k) + " channels",
				get: func(p *Policy) string { return string(p.Record[k].Who) },
				set: func(p *Policy, v string) error {
					switch Who(v) {
					case WhoAdmin, WhoMember, WhoNobody:
					default:
						return fmt.Errorf("who records in %s channels: admin, member or nobody", k)
					}
					kp := p.Record[k]
					kp.Who = Who(v)
					p.Record[k] = kp
					return nil
				},
			},
			field{
				key: "record." + string(k) + ".auto", label: "Record " + string(k) + " calls automatically",
				get: func(p *Policy) string { return strconv.FormatBool(p.Record[k].Auto) },
				set: func(p *Policy, v string) error {
					b, err := strconv.ParseBool(v)
					if err != nil {
						return fmt.Errorf("record %s calls automatically: true or false", k)
					}
					kp := p.Record[k]
					kp.Auto = b
					p.Record[k] = kp
					return nil
				},
			},
		)
	}
	return fs
}()

func lookup(key string) (field, bool) {
	for _, f := range fields {
		if f.key == key {
			return f, true
		}
	}
	return field{}, false
}

// Keys lists every setting key.
func Keys() []string {
	out := make([]string, len(fields))
	for i, f := range fields {
		out[i] = f.key
	}
	return out
}

// Store holds the current policy.
type Store struct {
	db       *sql.DB
	defaults Policy
	locked   map[string]bool
	mu       sync.Mutex // serializes Set
	cur      atomic.Pointer[Policy]
}

var ErrLocked = errors.New("settings: locked in config.yaml")

// Open creates the tables and loads the policy: defaults from config
// overridden by what the admin saved, except for locked keys.
func Open(db *sql.DB, defaults Policy, locked []string) (*Store, error) {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at_ms INTEGER NOT NULL,
			updated_by INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS settings_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			key TEXT NOT NULL,
			old_value TEXT NOT NULL,
			new_value TEXT NOT NULL,
			changed_by INTEGER NOT NULL,
			changed_at_ms INTEGER NOT NULL
		)`,
	} {
		if _, err := db.Exec(q); err != nil {
			return nil, err
		}
	}
	s := &Store{db: db, defaults: defaults.clone(), locked: map[string]bool{}}
	for _, k := range locked {
		if _, ok := lookup(k); !ok {
			return nil, fmt.Errorf("settings: unknown locked key %q", k)
		}
		s.locked[k] = true
	}
	if err := s.reload(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) reload() error {
	p := s.defaults.clone()
	rows, err := s.db.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return err
		}
		f, ok := lookup(key)
		if !ok || s.locked[key] {
			continue // a key from a newer version, or locked in the config
		}
		var v string
		if json.Unmarshal([]byte(raw), &v) != nil || f.set(&p, v) != nil {
			continue // stays at the default
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.cur.Store(&p)
	return nil
}

// Get returns the current policy. Callers must not modify Record.
func (s *Store) Get() Policy {
	return *s.cur.Load()
}

// Locked reports whether config.yaml fixes the key.
func (s *Store) Locked(key string) bool { return s.locked[key] }

// Value returns the current value of a key as text.
func (s *Store) Value(key string) string {
	f, ok := lookup(key)
	if !ok {
		return ""
	}
	p := s.Get()
	return f.get(&p)
}

// Label returns the human name of a key.
func Label(key string) string {
	if f, ok := lookup(key); ok {
		return f.label
	}
	return key
}

// Validate applies changes to a copy of the current policy, so a form can
// be checked (and its effect previewed) before Set.
func (s *Store) Validate(changes map[string]string) (Policy, error) {
	p := s.Get().clone()
	for _, key := range sortedKeys(changes) {
		f, ok := lookup(key)
		if !ok {
			return p, fmt.Errorf("settings: unknown key %q", key)
		}
		if s.locked[key] {
			if changes[key] != f.get(&p) {
				return p, fmt.Errorf("%s: %w", f.label, ErrLocked)
			}
			continue
		}
		if err := f.set(&p, changes[key]); err != nil {
			return p, err
		}
	}
	return p, nil
}

// Apply sets one key on a copy of p, for defaults from config.yaml.
func Apply(p Policy, key, value string) (Policy, error) {
	f, ok := lookup(key)
	if !ok {
		return p, fmt.Errorf("unknown setting %q", key)
	}
	c := p.clone()
	err := f.set(&c, value)
	return c, err
}

// Change is one logged change.
type Change struct {
	Key, Old, New string
}

// Set saves changes made by userID and returns what actually changed.
func (s *Store) Set(changes map[string]string, userID int64) ([]Change, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := s.Validate(changes)
	if err != nil {
		return nil, err
	}
	prev := s.Get()
	now := time.Now().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var done []Change
	for _, key := range sortedKeys(changes) {
		f, _ := lookup(key)
		old, nv := f.get(&prev), f.get(&next)
		if old == nv || s.locked[key] {
			continue
		}
		raw, _ := json.Marshal(nv)
		if _, err := tx.Exec(`INSERT INTO settings (key, value, updated_at_ms, updated_by) VALUES (?, ?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at_ms = excluded.updated_at_ms, updated_by = excluded.updated_by`,
			key, string(raw), now, userID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`INSERT INTO settings_log (key, old_value, new_value, changed_by, changed_at_ms) VALUES (?, ?, ?, ?, ?)`,
			key, old, nv, userID, now); err != nil {
			return nil, err
		}
		done = append(done, Change{Key: key, Old: old, New: nv})
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.cur.Store(&next)
	return done, nil
}

// LogEntry is a past change for the admin page.
type LogEntry struct {
	Key, Old, New string
	By            string
	At            time.Time
}

// Log returns the latest changes, newest first, with the admin's name.
func (s *Store) Log(limit int) ([]LogEntry, error) {
	rows, err := s.db.Query(`SELECT l.key, l.old_value, l.new_value, COALESCE(u.username, '#' || l.changed_by), l.changed_at_ms
		FROM settings_log l LEFT JOIN users u ON u.id = l.changed_by ORDER BY l.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LogEntry
	for rows.Next() {
		var e LogEntry
		var at int64
		if err := rows.Scan(&e.Key, &e.Old, &e.New, &e.By, &at); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Persist saves the key's current value even if it equals the default, so
// a decision made at first start (RetentionArmed) outlives restarts.
func (s *Store) Persist(key string, userID int64) error {
	f, ok := lookup(key)
	if !ok {
		return fmt.Errorf("settings: unknown key %q", key)
	}
	p := s.Get()
	raw, _ := json.Marshal(f.get(&p))
	_, err := s.db.Exec(`INSERT INTO settings (key, value, updated_at_ms, updated_by) VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO NOTHING`, key, string(raw), time.Now().UnixMilli(), userID)
	return err
}

// HasSaved reports whether the admin ever saved the key.
func (s *Store) HasSaved(key string) (bool, error) {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM settings WHERE key = ?`, key).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
