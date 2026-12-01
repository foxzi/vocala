package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/foxzi/vocala/internal/database"
)

// Personal API tokens (ADR-0002 §8): read-only access to the recordings a
// user may see, for the platform's agent. Only a hash is stored; the secret
// is shown once.

const (
	apiTokenPrefix   = "vcl_"
	maxLiveAPITokens = 5
)

var (
	ErrTooManyTokens = errors.New("auth: at most 5 active API tokens")
	ErrBadToken      = errors.New("auth: invalid API token")
)

// APIToken is a token as its owner sees it in the list.
type APIToken struct {
	ID         int64
	Label      string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	LastUsedAt time.Time // zero: never used
	Revoked    bool
}

func hashToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

const base62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// newSecret is vcl_ and 43 base62 characters: 256 random bits.
func newSecret() (string, error) {
	var b strings.Builder
	b.WriteString(apiTokenPrefix)
	limit := big.NewInt(int64(len(base62)))
	for i := 0; i < 43; i++ {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", err
		}
		b.WriteByte(base62[n.Int64()])
	}
	return b.String(), nil
}

// createMu makes counting the live tokens and adding one a single step.
var createMu sync.Mutex

// CreateAPIToken issues a token valid for days and returns its secret.
func CreateAPIToken(userID int64, label string, days int) (string, error) {
	createMu.Lock()
	defer createMu.Unlock()
	label = strings.Join(strings.Fields(label), " ")
	for utf8.RuneCountInString(label) > 60 {
		_, size := utf8.DecodeLastRuneInString(label)
		label = label[:len(label)-size]
	}
	if label == "" {
		label = "API token"
	}
	now := time.Now()
	var live int
	if err := database.DB.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE user_id = ? AND revoked_at_ms = 0 AND expires_at_ms > ?`,
		userID, now.UnixMilli()).Scan(&live); err != nil {
		return "", err
	}
	if live >= maxLiveAPITokens {
		return "", ErrTooManyTokens
	}
	secret, err := newSecret()
	if err != nil {
		return "", err
	}
	_, err = database.DB.Exec(`INSERT INTO api_tokens (user_id, label, hash, created_at_ms, expires_at_ms) VALUES (?, ?, ?, ?, ?)`,
		userID, label, hashToken(secret), now.UnixMilli(), now.AddDate(0, 0, days).UnixMilli())
	if err != nil {
		return "", err
	}
	return secret, nil
}

// ListAPITokens returns the user's tokens, newest first.
func ListAPITokens(userID int64) ([]APIToken, error) {
	rows, err := database.DB.Query(`SELECT id, label, created_at_ms, expires_at_ms, last_used_at_ms, revoked_at_ms
		FROM api_tokens WHERE user_id = ? ORDER BY id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		var t APIToken
		var created, expires, used, revoked int64
		if err := rows.Scan(&t.ID, &t.Label, &created, &expires, &used, &revoked); err != nil {
			return nil, err
		}
		t.CreatedAt, t.ExpiresAt = time.UnixMilli(created), time.UnixMilli(expires)
		if used > 0 {
			t.LastUsedAt = time.UnixMilli(used)
		}
		t.Revoked = revoked > 0
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeAPIToken revokes one of the user's tokens.
func RevokeAPIToken(userID, tokenID int64) error {
	_, err := database.DB.Exec(`UPDATE api_tokens SET revoked_at_ms = ? WHERE id = ? AND user_id = ? AND revoked_at_ms = 0`,
		time.Now().UnixMilli(), tokenID, userID)
	return err
}

// revokeUserAPITokens revokes every token of a user (deactivated).
func revokeUserAPITokens(userID int64) {
	database.DB.Exec(`UPDATE api_tokens SET revoked_at_ms = ? WHERE user_id = ? AND revoked_at_ms = 0`, time.Now().UnixMilli(), userID)
}

// UserFromAPIToken returns the owner of a live token and the token's id.
// The user's admin flag is dropped: a token never carries admin rights.
func UserFromAPIToken(secret string) (*User, int64, error) {
	if !strings.HasPrefix(secret, apiTokenPrefix) {
		return nil, 0, ErrBadToken
	}
	var u User
	var tokenID, used int64
	now := time.Now().UnixMilli()
	err := database.DB.QueryRow(`SELECT u.id, u.username, u.is_active, t.id, t.last_used_at_ms
		FROM api_tokens t JOIN users u ON u.id = t.user_id
		WHERE t.hash = ? AND t.revoked_at_ms = 0 AND t.expires_at_ms > ?`, hashToken(secret), now).
		Scan(&u.ID, &u.Username, &u.IsActive, &tokenID, &used)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !u.IsActive) {
		return nil, 0, ErrBadToken
	}
	if err != nil {
		return nil, 0, err
	}
	if now-used > int64(time.Minute/time.Millisecond) { // a write per minute at most
		database.DB.Exec(`UPDATE api_tokens SET last_used_at_ms = ? WHERE id = ?`, now, tokenID)
	}
	return &u, tokenID, nil
}
