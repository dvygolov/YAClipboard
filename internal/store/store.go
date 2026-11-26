// Package store keeps the clipboard history in a small SQLite database.
//
// The history is deliberately bounded: at most MaxItems unpinned entries are
// kept, plus every pinned entry. A copy of something already in the history
// moves that entry to the top instead of adding a duplicate, which is how the
// file stays a few megabytes instead of growing forever like Ditto's.
package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// MaxItems is the number of unpinned entries the history keeps.
const MaxItems = 100

const schema = `
CREATE TABLE IF NOT EXISTS items (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	hash       TEXT NOT NULL UNIQUE,
	kind       TEXT NOT NULL,
	text       TEXT NOT NULL DEFAULT '',
	search     TEXT NOT NULL DEFAULT '',
	html       TEXT NOT NULL DEFAULT '',
	rtf        TEXT NOT NULL DEFAULT '',
	png        BLOB,
	files      TEXT NOT NULL DEFAULT '',
	width      INTEGER NOT NULL DEFAULT 0,
	height     INTEGER NOT NULL DEFAULT 0,
	pinned     INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL DEFAULT 0,
	seq        INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS items_seq ON items(pinned DESC, seq DESC);
`

// Item is one clipboard entry with every format it carried.
type Item struct {
	ID        int64
	Kind      string // text, rich, image, files
	Text      string // plain text, also the searchable body
	HTML      string // CF_HTML fragment, when present
	RTF       string // RTF source, when present
	Image     []byte // PNG, when present
	Files     []string
	Width     int
	Height    int
	Pinned    bool
	CreatedAt time.Time
}

// Meta is a row without the heavy payloads: what the list needs to render.
type Meta struct {
	ID        int64
	Kind      string
	Text      string
	Search    string
	Files     []string
	Width     int
	Height    int
	Pinned    bool
	CreatedAt time.Time
	ImageSize int
}

type Store struct {
	db *sql.DB
}

// Open opens or creates the database file.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// One connection keeps an in-memory WAL honest and avoids SQLITE_BUSY on
	// the rare parallel read while a goroutine writes.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA busy_timeout=3000",
		"PRAGMA auto_vacuum=INCREMENTAL",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("%s: %w", pragma, err)
		}
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// hash identifies an entry by its full content, so copying the same text twice
// does not create a second row.
func (it *Item) hash() string {
	h := sha256.New()
	fmt.Fprintf(h, "k=%s\x00w=%d\x00h=%d\x00", it.Kind, it.Width, it.Height)
	h.Write([]byte(it.Text))
	h.Write([]byte{0})
	h.Write([]byte(it.HTML))
	h.Write([]byte{0})
	h.Write([]byte(it.RTF))
	h.Write([]byte{0})
	h.Write(it.Image)
	h.Write([]byte{0})
	for _, f := range it.Files {
		h.Write([]byte(f))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func encodeFiles(files []string) string {
	if len(files) == 0 {
		return ""
	}
	raw, _ := json.Marshal(files)
	return string(raw)
}

func decodeFiles(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	_ = json.Unmarshal([]byte(s), &out)
	return out
}

// Add stores an entry and returns its id. If the same content is already in
// the history, it is moved to the top (and stays pinned if it was pinned).
func (s *Store) Add(it *Item) (int64, error) {
	if it == nil {
		return 0, errors.New("store: nil item")
	}
	hash := it.hash()
	if it.CreatedAt.IsZero() {
		it.CreatedAt = time.Now()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var id int64
	err = tx.QueryRow(`SELECT id FROM items WHERE hash = ?`, hash).Scan(&id)
	if err == nil {
		var seq int64
		if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) + 1 FROM items`).Scan(&seq); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`UPDATE items SET seq = ?, created_at = ? WHERE id = ?`, seq, it.CreatedAt.UnixMilli(), id); err != nil {
			return 0, err
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}

	var seq int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) + 1 FROM items`).Scan(&seq); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`INSERT INTO items
		(hash, kind, text, search, html, rtf, png, files, width, height, pinned, created_at, seq)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		hash, it.Kind, it.Text, strings.ToLower(it.Search()), it.HTML, it.RTF, it.Image,
		encodeFiles(it.Files), it.Width, it.Height, it.CreatedAt.UnixMilli(), seq)
	if err != nil {
		return 0, err
	}
	id, err = res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := prune(tx); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	it.ID = id
	return id, nil
}

// Search returns the lower-cased haystack used by the filter.
func (it *Item) Search() string {
	s := it.Text
	for _, f := range it.Files {
		s += "\n" + f
	}
	return s
}

// prune drops the oldest unpinned entries beyond MaxItems. Pinned entries are
// never removed.
func prune(tx *sql.Tx) error {
	_, err := tx.Exec(`DELETE FROM items WHERE pinned = 0 AND id NOT IN (
		SELECT id FROM items WHERE pinned = 0 ORDER BY seq DESC LIMIT ?)`, MaxItems)
	return err
}

// List returns every entry, pinned first, then newest first.
func (s *Store) List() ([]Meta, error) {
	rows, err := s.db.Query(`SELECT id, kind, text, search, files, width, height,
		pinned, created_at, COALESCE(length(png), 0)
		FROM items ORDER BY pinned DESC, seq DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Meta
	for rows.Next() {
		var m Meta
		var files string
		var pinned int
		var created int64
		if err := rows.Scan(&m.ID, &m.Kind, &m.Text, &m.Search, &files, &m.Width,
			&m.Height, &pinned, &created, &m.ImageSize); err != nil {
			return nil, err
		}
		m.Files = decodeFiles(files)
		m.Pinned = pinned != 0
		m.CreatedAt = time.UnixMilli(created)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Get returns one complete entry.
func (s *Store) Get(id int64) (*Item, error) {
	var it Item
	var files string
	var pinned int
	var created int64
	err := s.db.QueryRow(`SELECT id, kind, text, html, rtf, png, files, width, height,
		pinned, created_at FROM items WHERE id = ?`, id).
		Scan(&it.ID, &it.Kind, &it.Text, &it.HTML, &it.RTF, &it.Image, &files,
			&it.Width, &it.Height, &pinned, &created)
	if err != nil {
		return nil, err
	}
	it.Files = decodeFiles(files)
	it.Pinned = pinned != 0
	it.CreatedAt = time.UnixMilli(created)
	return &it, nil
}

// SetPinned toggles the pin of an entry.
func (s *Store) SetPinned(id int64, pinned bool) error {
	v := 0
	if pinned {
		v = 1
	}
	_, err := s.db.Exec(`UPDATE items SET pinned = ? WHERE id = ?`, v, id)
	return err
}

func (s *Store) Delete(id int64) error {
	_, err := s.db.Exec(`DELETE FROM items WHERE id = ?`, id)
	return err
}

// Clear removes the history. Pinned entries survive unless keepPinned is false.
func (s *Store) Clear(keepPinned bool) error {
	if keepPinned {
		_, err := s.db.Exec(`DELETE FROM items WHERE pinned = 0`)
		return err
	}
	_, err := s.db.Exec(`DELETE FROM items`)
	return err
}

func (s *Store) Count() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&n)
	return n, err
}

// Vacuum repackages the file after large deletions. Cheap here because the
// history is at most a few hundred rows.
func (s *Store) Vacuum() error {
	_, err := s.db.Exec(`PRAGMA incremental_vacuum`)
	return err
}
