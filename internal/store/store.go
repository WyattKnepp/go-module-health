// Package store owns the SQLite database that every pipeline stage reads
// from and writes to.
package store

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

const schema = `
-- Module paths discovered in the module index, with how often we saw them.
CREATE TABLE IF NOT EXISTS index_seen (
	path          TEXT PRIMARY KEY,
	versions_seen INTEGER NOT NULL,
	first_ts      TEXT NOT NULL,
	last_ts       TEXT NOT NULL
);

-- Key/value progress markers so long crawls can resume.
CREATE TABLE IF NOT EXISTS crawl_state (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

-- One row per module selected for study. Columns are filled in by
-- successive stages (proxy -> repo mapping -> repo check -> github).
CREATE TABLE IF NOT EXISTS modules (
	path             TEXT PRIMARY KEY,
	proxy_status     TEXT NOT NULL DEFAULT 'pending', -- pending | ok | not_found | error
	proxy_error      TEXT,
	fetched_at       TEXT,

	tagged_count     INTEGER, -- every tagged version in @v/list
	release_count    INTEGER, -- tagged versions that are not prereleases
	first_version    TEXT,
	first_time       TEXT,
	latest_version   TEXT,
	latest_time      TEXT,
	infos_complete   INTEGER, -- 1 if every tagged version's .info was fetched

	deprecated       INTEGER,
	deprecation_msg  TEXT,
	retract_count    INTEGER,
	latest_retracted INTEGER,
	go_directive     TEXT,
	require_count    INTEGER,

	major            INTEGER, -- major version of the latest version (v0, v1, v2, ...)
	successor_path   TEXT,    -- path/v(N+1) if it exists on the proxy

	origin_vcs       TEXT,
	origin_url       TEXT,
	origin_subdir    TEXT,

	repo_url         TEXT,
	repo_subdir      TEXT,
	repo_host        TEXT,
	map_method       TEXT, -- origin | known-host | gopkg.in | go-get | none
	map_status       TEXT, -- mapped | unmappable | vanity_dead
	map_note         TEXT,

	repo_status      TEXT, -- exists | not_found | error | skipped
	repo_error       TEXT,
	repo_checked_at  TEXT,

	gh_status        TEXT, -- ok | not_found | error
	gh_archived      INTEGER,
	gh_pushed_at     TEXT
);

-- Every tagged version of every studied module, with its commit time.
CREATE TABLE IF NOT EXISTS versions (
	path       TEXT NOT NULL,
	version    TEXT NOT NULL,
	time       TEXT,
	prerelease INTEGER NOT NULL,
	PRIMARY KEY (path, version)
);

-- Health score of every fetched module, written by 'godecay save-scores'.
-- Each feature column holds that feature's points (0 or negative), so
-- SUM-style queries work without parsing the evidence JSON.
CREATE TABLE IF NOT EXISTS scores (
	path        TEXT PRIMARY KEY,
	score       INTEGER NOT NULL,
	grade       TEXT NOT NULL, -- healthy | watch | risky | decayed
	as_of       TEXT NOT NULL, -- date the staleness signal was measured against
	deprecation INTEGER NOT NULL,
	retraction  INTEGER NOT NULL,
	repo        INTEGER NOT NULL,
	staleness   INTEGER NOT NULL,
	successor   INTEGER NOT NULL,
	releases    INTEGER NOT NULL,
	major       INTEGER NOT NULL,
	evidence    TEXT NOT NULL  -- JSON array of {Feature, Points, Detail}
);
`

// Open opens (creating if needed) the database at path and applies the schema.
func Open(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(on)")
	if err != nil {
		return nil, err
	}
	// SQLite allows one writer at a time; a single connection avoids
	// SQLITE_BUSY churn when worker goroutines write concurrently.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return db, nil
}

// GetState returns a crawl_state value, or "" if unset.
func GetState(db *sql.DB, key string) (string, error) {
	var v string
	err := db.QueryRow(`SELECT value FROM crawl_state WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// SetState records a crawl_state value.
func SetState(db *sql.DB, key, value string) error {
	_, err := db.Exec(`INSERT INTO crawl_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}
