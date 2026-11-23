package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// migrations are applied in order; PRAGMA user_version tracks how many ran.
// Never edit an existing entry — append a new one instead.
var migrations = []string{
	`
	CREATE TABLE tasks (
		id         INTEGER PRIMARY KEY,
		parent_id  INTEGER REFERENCES tasks(id) ON DELETE SET NULL,
		title      TEXT    NOT NULL,
		notes      TEXT    NOT NULL DEFAULT '',
		status     TEXT    NOT NULL DEFAULT 'todo' CHECK (status IN ('todo','doing','done')),
		priority   INTEGER NOT NULL DEFAULT 0,      -- 0 none, 1 low, 2 medium, 3 high
		deadline   TEXT,                            -- YYYY-MM-DD
		position   REAL    NOT NULL DEFAULT 0,
		collapsed  INTEGER NOT NULL DEFAULT 0,
		archived   INTEGER NOT NULL DEFAULT 0,
		created_at TEXT    NOT NULL DEFAULT CURRENT_TIMESTAMP,
		done_at    TEXT
	);
	CREATE INDEX tasks_parent   ON tasks(parent_id);
	CREATE INDEX tasks_deadline ON tasks(deadline);

	CREATE TABLE tags (
		id   INTEGER PRIMARY KEY,
		name TEXT NOT NULL UNIQUE COLLATE NOCASE
	);
	CREATE TABLE task_tags (
		task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
		tag_id  INTEGER NOT NULL REFERENCES tags(id)  ON DELETE CASCADE,
		PRIMARY KEY (task_id, tag_id)
	);

	CREATE TABLE events (
		id   INTEGER PRIMARY KEY,
		date TEXT NOT NULL,                -- YYYY-MM-DD
		time TEXT NOT NULL DEFAULT '',     -- HH:MM or empty
		note TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX events_date ON events(date);

	CREATE TABLE bookmark_groups (
		id       INTEGER PRIMARY KEY,
		name     TEXT NOT NULL,
		position REAL NOT NULL DEFAULT 0
	);
	CREATE TABLE bookmarks (
		id       INTEGER PRIMARY KEY,
		group_id INTEGER NOT NULL REFERENCES bookmark_groups(id) ON DELETE CASCADE,
		title    TEXT NOT NULL,
		url      TEXT NOT NULL,
		position REAL NOT NULL DEFAULT 0
	);
	`,
	// 2: pictures pinned on the page
	`
	CREATE TABLE pins (
		id         INTEGER PRIMARY KEY,
		mime       TEXT    NOT NULL,
		data       BLOB    NOT NULL,
		x          REAL    NOT NULL,           -- center, fraction of page width
		y          REAL    NOT NULL,           -- center, px from page top
		w          REAL    NOT NULL,           -- photo width, px
		rot        REAL    NOT NULL DEFAULT 0, -- degrees
		z          INTEGER NOT NULL DEFAULT 0,
		created_at TEXT    NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	`,
	// 3: pins get a random image key (cache-busting: SQLite reuses the id of a deleted
	// last row, so /pins/{id}/img alone could serve a stale cached picture) and an
	// anchor element they are positioned relative to.
	`
	ALTER TABLE pins ADD COLUMN img_key TEXT NOT NULL DEFAULT '';
	ALTER TABLE pins ADD COLUMN anchor  TEXT NOT NULL DEFAULT '';
	UPDATE pins SET img_key = lower(hex(randomblob(8)));
	`,
	// 4: named tag groups for one-click filtering
	`
	CREATE TABLE filter_groups (
		id       INTEGER PRIMARY KEY,
		name     TEXT NOT NULL UNIQUE COLLATE NOCASE,
		tags     TEXT NOT NULL DEFAULT '[]', -- JSON array of lowercase tag names
		position REAL NOT NULL DEFAULT 0
	);
	`,
}

// querier is satisfied by both *sql.DB and *sql.Tx.
type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func openDB(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Single user, single writer: one connection keeps things simple and safe.
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func migrate(db *sql.DB) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	for i := version; i < len(migrations); i++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
