//go:build sqlite_fts5

package database

import (
	"path/filepath"
	"testing"
)

// The release is built with sqlite_fts5: transcript search must work.
func TestSearchIndexAvailable(t *testing.T) {
	Init(filepath.Join(t.TempDir(), "f.db"))
	defer DB.Close()
	if !SearchAvailable {
		t.Fatal("the full-text index of transcripts was not created")
	}
}
