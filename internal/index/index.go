// Package index crawls index.golang.org, the feed of every module version
// the Go module proxy has seen since April 2019.
package index

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"time"

	"godecay/internal/fetch"
	"godecay/internal/store"
)

// Start is the earliest timestamp in the index feed.
var Start = time.Date(2019, 4, 10, 0, 0, 0, 0, time.UTC)

const pageLimit = 2000 // the index's maximum page size

type entry struct {
	Path      string
	Version   string
	Timestamp time.Time
}

// fetchPage returns up to pageLimit entries at or after since.
func fetchPage(ctx context.Context, since time.Time) ([]entry, error) {
	u := "https://index.golang.org/index?limit=" + fmt.Sprint(pageLimit) +
		"&since=" + url.QueryEscape(since.UTC().Format(time.RFC3339Nano))
	resp, err := fetch.Get(ctx, u, nil)
	if err != nil {
		return nil, err
	}
	if resp.Status != 200 {
		return nil, fmt.Errorf("index: HTTP %d", resp.Status)
	}
	var out []entry
	sc := bufio.NewScanner(bytes.NewReader(resp.Body))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var e entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("index: decode line: %w", err)
		}
		out = append(out, e)
	}
	return out, sc.Err()
}

// record upserts a page of entries into index_seen in one transaction.
func record(db *sql.DB, entries []entry) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO index_seen (path, versions_seen, first_ts, last_ts)
		VALUES (?, 1, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
			versions_seen = versions_seen + 1,
			first_ts = min(first_ts, excluded.first_ts),
			last_ts  = max(last_ts, excluded.last_ts)`)
	if err != nil {
		tx.Rollback()
		return err
	}
	defer stmt.Close()
	for _, e := range entries {
		ts := e.Timestamp.UTC().Format(time.RFC3339Nano)
		if _, err := stmt.Exec(e.Path, ts, ts); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// Sample reads pagesPerSlice consecutive pages starting at each of `slices`
// evenly spaced points between Start and now. It is a cheap way to collect
// a time-spread set of module paths without reading the whole feed.
// Slices already completed (tracked in crawl_state) are skipped on rerun.
func Sample(ctx context.Context, db *sql.DB, slices, pagesPerSlice int) error {
	now := time.Now().UTC()
	step := now.Sub(Start) / time.Duration(slices)
	for i := 0; i < slices; i++ {
		key := fmt.Sprintf("sample:%d/%d:%d", i, slices, pagesPerSlice)
		if done, _ := store.GetState(db, key); done == "done" {
			continue
		}
		since := Start.Add(step * time.Duration(i))
		var last *entry
		for p := 0; p < pagesPerSlice; p++ {
			page, err := fetchPage(ctx, since)
			if err != nil {
				return err
			}
			page = dropBoundaryDup(page, last)
			if len(page) == 0 {
				break
			}
			if err := record(db, page); err != nil {
				return err
			}
			last = &page[len(page)-1]
			since = last.Timestamp
		}
		if err := store.SetState(db, key, "done"); err != nil {
			return err
		}
		log.Printf("index sample: slice %d/%d done (from %s)", i+1, slices, Start.Add(step*time.Duration(i)).Format("2006-01-02"))
	}
	return nil
}

// Full reads the entire feed from the saved cursor (or Start) to the end.
// It is resumable: the cursor is saved after every page.
func Full(ctx context.Context, db *sql.DB) error {
	since := Start
	if s, _ := store.GetState(db, "full:cursor"); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return fmt.Errorf("bad saved cursor %q: %w", s, err)
		}
		since = t
	}
	var last *entry
	pages := 0
	for {
		page, err := fetchPage(ctx, since)
		if err != nil {
			return err
		}
		full := len(page) == pageLimit
		page = dropBoundaryDup(page, last)
		if len(page) == 0 {
			break
		}
		if err := record(db, page); err != nil {
			return err
		}
		last = &page[len(page)-1]
		since = last.Timestamp
		if err := store.SetState(db, "full:cursor", since.Format(time.RFC3339Nano)); err != nil {
			return err
		}
		pages++
		if pages%50 == 0 {
			log.Printf("index full: %d pages, cursor %s", pages, since.Format(time.RFC3339))
		}
		if !full {
			break
		}
	}
	log.Printf("index full: reached end after %d pages", pages)
	return nil
}

// dropBoundaryDup removes leading entries that repeat the last entry of the
// previous page. The feed's since parameter is inclusive, so the boundary
// entry would otherwise be counted twice.
func dropBoundaryDup(page []entry, last *entry) []entry {
	if last == nil {
		return page
	}
	for len(page) > 0 && page[0].Timestamp.Equal(last.Timestamp) &&
		page[0].Path == last.Path && page[0].Version == last.Version {
		page = page[1:]
	}
	return page
}
