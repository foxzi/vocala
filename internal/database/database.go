package database

import (
	"database/sql"
	"log"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// ChatMessage represents a stored chat message.
type ChatMessage struct {
	ID        string `json:"id"`
	ChannelID int64  `json:"channel_id"`
	UserID    int64  `json:"user_id"`
	Username  string `json:"username"`
	Text      string `json:"text"`
	CreatedAt int64  `json:"timestamp"`
	Kind      string `json:"kind,omitempty"`
}

var DB *sql.DB

func Init(dbPath string) {
	var err error
	DB, err = sql.Open("sqlite3", dbPath+"?_journal_mode=WAL&_foreign_keys=on")
	if err != nil {
		log.Fatal("failed to open database:", err)
	}

	if err = DB.Ping(); err != nil {
		log.Fatal("failed to ping database:", err)
	}

	migrate()
}

func migrate() {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS users (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			username TEXT UNIQUE NOT NULL,
			password_hash TEXT NOT NULL,
			is_admin INTEGER NOT NULL DEFAULT 0,
			is_active INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS channels (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT UNIQUE NOT NULL,
			created_by INTEGER REFERENCES users(id),
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			token TEXT PRIMARY KEY,
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			expires_at DATETIME NOT NULL DEFAULT (datetime('now', '+30 days'))
		)`,
		`CREATE TABLE IF NOT EXISTS chat_messages (
			id TEXT PRIMARY KEY,
			channel_id INTEGER NOT NULL,
			user_id INTEGER NOT NULL,
			username TEXT NOT NULL,
			text TEXT NOT NULL,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_chat_messages_channel ON chat_messages(channel_id, created_at)`,
		`CREATE TABLE IF NOT EXISTS chat_reactions (
			message_id TEXT NOT NULL,
			user_id INTEGER NOT NULL,
			username TEXT NOT NULL,
			emoji TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			PRIMARY KEY (message_id, user_id, emoji)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_chat_reactions_message ON chat_reactions(message_id)`,
		`CREATE TABLE IF NOT EXISTS channel_members (
			channel_id INTEGER NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			PRIMARY KEY (channel_id, user_id)
		)`,
		`CREATE TABLE IF NOT EXISTS channel_invites (
			token TEXT PRIMARY KEY,
			channel_id INTEGER NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
			created_by INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL,
			max_uses INTEGER NOT NULL DEFAULT 0,
			uses INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS guest_invites (
			token TEXT PRIMARY KEY,
			channel_id INTEGER NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
			created_by INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS guest_sessions (
			token TEXT PRIMARY KEY,
			guest_name TEXT NOT NULL,
			channel_id INTEGER NOT NULL,
			invite_token TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL
		)`,
	}

	for _, q := range queries {
		if _, err := DB.Exec(q); err != nil {
			log.Fatal("migration failed:", err)
		}
	}

	// Migrations for existing databases
	migrations := []string{
		`ALTER TABLE users ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE users ADD COLUMN is_active INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE channels ADD COLUMN is_private INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE users ADD COLUMN oauth_provider TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE users ADD COLUMN oauth_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE users ADD COLUMN email TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE channels ADD COLUMN is_ephemeral INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE channels ADD COLUMN ephemeral_empty_since INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE channels ADD COLUMN is_dm INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE channels ADD COLUMN dm_user_a INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE channels ADD COLUMN dm_user_b INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE channels ADD COLUMN last_huddle_at INTEGER NOT NULL DEFAULT 0`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_channels_dm_pair ON channels(dm_user_a, dm_user_b) WHERE is_dm = 1`,
		`ALTER TABLE channels ADD COLUMN is_group INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE chat_messages ADD COLUMN kind TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS channel_last_read (
			user_id INTEGER NOT NULL,
			channel_id INTEGER NOT NULL,
			last_read_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (user_id, channel_id)
		)`,
		// Call recordings (docs/adr/0001-recording-and-transcription.md).
		// Times are unix milliseconds: segments of different participants
		// are aligned on them.
		`CREATE TABLE IF NOT EXISTS recordings (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			channel_id INTEGER NOT NULL,
			started_by_id INTEGER NOT NULL,
			started_by_name TEXT NOT NULL,
			started_at_ms INTEGER NOT NULL,
			ended_at_ms INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_recordings_channel ON recordings(channel_id, started_at_ms)`,
		`CREATE TABLE IF NOT EXISTS recording_segments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			recording_id INTEGER NOT NULL REFERENCES recordings(id) ON DELETE CASCADE,
			user_id INTEGER NOT NULL,
			display_name TEXT NOT NULL,
			started_at_ms INTEGER NOT NULL,
			duration_ms INTEGER NOT NULL DEFAULT 0,
			storage_key TEXT NOT NULL,
			format TEXT NOT NULL,
			stored INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_recording_segments_recording ON recording_segments(recording_id)`,
		// Transcription queue state lives on the recording row.
		`ALTER TABLE recordings ADD COLUMN transcript_status TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE recordings ADD COLUMN transcript_key TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE recordings ADD COLUMN transcript_attempts INTEGER NOT NULL DEFAULT 0`,
		// My recordings: by who started it, or whose track is in it.
		`CREATE INDEX IF NOT EXISTS idx_recordings_started_by ON recordings(started_by_id)`,
		`CREATE INDEX IF NOT EXISTS idx_recording_segments_user ON recording_segments(user_id)`,
		// ADR-0002: a snapshot of the channel (temporary channels are
		// removed), the mixed file, audio retention, incomplete recordings.
		`ALTER TABLE recordings ADD COLUMN channel_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE recordings ADD COLUMN channel_kind TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE recordings ADD COLUMN mix_key TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE recordings ADD COLUMN mix_status TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE recordings ADD COLUMN mix_attempts INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE recordings ADD COLUMN mix_retry_at_ms INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE recordings ADD COLUMN audio_deleted_at_ms INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE recordings ADD COLUMN incomplete_reasons TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE recording_segments ADD COLUMN audio_deleted INTEGER NOT NULL DEFAULT 0`,
		// Everyone who was in the call while it was recorded, silent too.
		`CREATE TABLE IF NOT EXISTS recording_attendees (
			recording_id INTEGER NOT NULL REFERENCES recordings(id) ON DELETE CASCADE,
			user_id INTEGER NOT NULL,
			joined_at_ms INTEGER NOT NULL,
			PRIMARY KEY (recording_id, user_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_recording_attendees_user ON recording_attendees(user_id)`,
		// Lists are newest first with a LIMIT: walking this index stops early.
		`CREATE INDEX IF NOT EXISTS idx_recordings_started ON recordings(started_at_ms)`,
		`CREATE INDEX IF NOT EXISTS idx_recording_segments_recording_user ON recording_segments(recording_id, user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_recordings_mix_queue ON recordings(mix_attempts, id) WHERE mix_status = 'pending'`,
		// Meetings by link (ADR-0002 §7).
		`ALTER TABLE channels ADD COLUMN meeting_title TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE channels ADD COLUMN meeting_token TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE channels ADD COLUMN meeting_expires_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE channels ADD COLUMN meeting_closed_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE channels ADD COLUMN meeting_locked INTEGER NOT NULL DEFAULT 0`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_channels_meeting_token ON channels(meeting_token) WHERE meeting_token != ''`,
		// Personal API tokens (ADR-0002 §8): only the hash is kept.
		`CREATE TABLE IF NOT EXISTS api_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			label TEXT NOT NULL,
			hash TEXT NOT NULL UNIQUE,
			created_at_ms INTEGER NOT NULL,
			expires_at_ms INTEGER NOT NULL,
			last_used_at_ms INTEGER NOT NULL DEFAULT 0,
			revoked_at_ms INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_api_tokens_user ON api_tokens(user_id)`,
		// Transcript lines are the primary data of search (ADR-0002 §8).
		`CREATE TABLE IF NOT EXISTS transcript_lines (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			recording_id INTEGER NOT NULL REFERENCES recordings(id) ON DELETE CASCADE,
			at_ms INTEGER NOT NULL,
			speaker TEXT NOT NULL,
			guest INTEGER NOT NULL DEFAULT 0,
			text TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_transcript_lines_recording ON transcript_lines(recording_id, at_ms)`,
	}
	for _, q := range migrations {
		DB.Exec(q) // ignore errors if columns already exist
	}
	if err := migrateSearch(); err != nil {
		// Built without the sqlite_fts5 tag: everything works but search.
		log.Printf("[WARN] database: transcript search disabled: %v", err)
	}
}

// SearchAvailable reports whether the full-text index of transcripts exists.
var SearchAvailable bool

// migrateSearch creates the full-text index of transcript lines. trigram
// matches substrings without case: Russian words change their endings, so
// "зеркал" must find "зеркалом" (ADR-0002 §8). The index holds a copy of
// the text, kept in step by triggers.
func migrateSearch() error {
	var existed int
	DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'transcript_fts'`).Scan(&existed)
	for _, q := range []string{
		`CREATE VIRTUAL TABLE IF NOT EXISTS transcript_fts USING fts5(text, content='transcript_lines', content_rowid='id', tokenize='trigram')`,
		`CREATE TRIGGER IF NOT EXISTS transcript_lines_ai AFTER INSERT ON transcript_lines BEGIN
			INSERT INTO transcript_fts(rowid, text) VALUES (new.id, new.text);
		END`,
		`CREATE TRIGGER IF NOT EXISTS transcript_lines_ad AFTER DELETE ON transcript_lines BEGIN
			INSERT INTO transcript_fts(transcript_fts, rowid, text) VALUES ('delete', old.id, old.text);
		END`,
	} {
		if _, err := DB.Exec(q); err != nil {
			return err
		}
	}
	if existed == 0 {
		// Lines stored by a build without full-text search are indexed now.
		if _, err := DB.Exec(`INSERT INTO transcript_fts(transcript_fts) VALUES ('rebuild')`); err != nil {
			return err
		}
	}
	SearchAvailable = true
	return nil
}

// SaveChatMessage stores a chat message in the database.
func SaveChatMessage(msg ChatMessage) error {
	_, err := DB.Exec(
		`INSERT INTO chat_messages (id, channel_id, user_id, username, text, created_at, kind) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.ChannelID, msg.UserID, msg.Username, msg.Text, msg.CreatedAt, msg.Kind,
	)
	return err
}

// GetChatHistory returns the last N messages for a channel, oldest first.
func GetChatHistory(channelID int64, limit int) ([]ChatMessage, error) {
	rows, err := DB.Query(
		`SELECT id, channel_id, user_id, username, text, created_at, IFNULL(kind,'') FROM chat_messages
		 WHERE channel_id = ? ORDER BY created_at DESC LIMIT ?`,
		channelID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []ChatMessage
	for rows.Next() {
		var m ChatMessage
		if err := rows.Scan(&m.ID, &m.ChannelID, &m.UserID, &m.Username, &m.Text, &m.CreatedAt, &m.Kind); err != nil {
			continue
		}
		msgs = append(msgs, m)
	}
	// Reverse to get oldest first
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}

// ClearChannelMessages deletes all messages in a channel.
func ClearChannelMessages(channelID int64) {
	DB.Exec(`DELETE FROM chat_reactions WHERE message_id IN (SELECT id FROM chat_messages WHERE channel_id = ?)`, channelID)
	DB.Exec(`DELETE FROM chat_messages WHERE channel_id = ?`, channelID)
}

// GetMessageChannel returns the channel ID a message belongs to (or 0).
func GetMessageChannel(messageID string) (int64, error) {
	var chID int64
	err := DB.QueryRow(`SELECT channel_id FROM chat_messages WHERE id = ?`, messageID).Scan(&chID)
	if err != nil {
		return 0, err
	}
	return chID, nil
}

// ChatReaction represents a stored reaction.
type ChatReaction struct {
	MessageID string `json:"message_id"`
	UserID    int64  `json:"user_id"`
	Username  string `json:"username"`
	Emoji     string `json:"emoji"`
}

// AddChatReaction inserts a reaction. Returns true if newly inserted, false if it already existed.
func AddChatReaction(r ChatReaction, createdAt int64) (bool, error) {
	res, err := DB.Exec(
		`INSERT OR IGNORE INTO chat_reactions (message_id, user_id, username, emoji, created_at) VALUES (?, ?, ?, ?, ?)`,
		r.MessageID, r.UserID, r.Username, r.Emoji, createdAt,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// RemoveChatReaction removes a single user's reaction.
func RemoveChatReaction(messageID string, userID int64, emoji string) error {
	_, err := DB.Exec(
		`DELETE FROM chat_reactions WHERE message_id = ? AND user_id = ? AND emoji = ?`,
		messageID, userID, emoji,
	)
	return err
}

// GetReactionsForMessages returns all reactions for the given message IDs.
func GetReactionsForMessages(messageIDs []string) ([]ChatReaction, error) {
	if len(messageIDs) == 0 {
		return nil, nil
	}
	placeholders := ""
	args := make([]any, 0, len(messageIDs))
	for i, id := range messageIDs {
		if i > 0 {
			placeholders += ","
		}
		placeholders += "?"
		args = append(args, id)
	}
	rows, err := DB.Query(
		`SELECT message_id, user_id, username, emoji FROM chat_reactions WHERE message_id IN (`+placeholders+`) ORDER BY created_at ASC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatReaction
	for rows.Next() {
		var r ChatReaction
		if err := rows.Scan(&r.MessageID, &r.UserID, &r.Username, &r.Emoji); err != nil {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// CleanupOldMessages removes messages older than the given retention period.
func CleanupOldMessages(retentionDays int) (int64, error) {
	cutoff := time.Now().AddDate(0, 0, -retentionDays).Unix()
	result, err := DB.Exec(`DELETE FROM chat_messages WHERE created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
