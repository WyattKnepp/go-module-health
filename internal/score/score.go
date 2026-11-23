// Package score turns a module's decay signals into a 0-100 health score
// with the evidence behind each deduction.
package score

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"godecay/internal/proxy"
	"godecay/internal/repo"
)

// Signals is everything the scorer looks at for one module.
type Signals struct {
	Path            string
	OnProxy         bool
	Deprecated      bool
	DeprecationMsg  string
	LatestRetracted bool
	RetractCount    int
	LatestVersion   string
	LatestTime      time.Time
	FirstTime       time.Time
	ReleaseCount    int
	TaggedCount     int
	Major           int
	SuccessorPath   string
	RepoURL         string
	MapStatus       string // mapped | unmappable | vanity_dead
	RepoStatus      string // exists | not_found | host_unreachable | error | skipped
	GHStatus        string // ok | not_found | error | "" (not checked)
	GHArchived      bool
	GHPushedAt      time.Time
}

// Feature names, used to switch signals off for evaluation.
const (
	FDeprecation = "deprecation"
	FRetraction  = "retraction"
	FRepo        = "repo"
	FStaleness   = "staleness"
	FSuccessor   = "successor"
	FReleases    = "releases"
	FMajor       = "major"
)

// AllFeatures lists every feature the scorer uses.
var AllFeatures = []string{FDeprecation, FRetraction, FRepo, FStaleness, FSuccessor, FReleases, FMajor}

// Evidence is one line of explanation: what was observed and what it cost.
type Evidence struct {
	Feature string
	Points  int // negative = deduction, 0 = informational
	Detail  string
}

// Result is a score, a grade, and the evidence behind it.
type Result struct {
	Path     string
	Score    int
	Grade    string
	Evidence []Evidence
}

// Grade buckets.
func grade(s int) string {
	switch {
	case s >= 75:
		return "healthy"
	case s >= 50:
		return "watch"
	case s >= 25:
		return "risky"
	}
	return "decayed"
}

// Score computes the health score as of now, ignoring any features in skip.
func Score(s Signals, now time.Time, skip map[string]bool) Result {
	r := Result{Path: s.Path, Score: 100}
	add := func(feature string, pts int, format string, args ...any) {
		if skip[feature] {
			return
		}
		r.Score += pts
		r.Evidence = append(r.Evidence, Evidence{feature, pts, fmt.Sprintf(format, args...)})
	}

	if !s.OnProxy {
		r.Score = 0
		r.Grade = grade(0)
		r.Evidence = []Evidence{{"proxy", -100, "module does not resolve on proxy.golang.org"}}
		return r
	}

	if s.Deprecated {
		add(FDeprecation, -60, "go.mod marks the module deprecated: %q", s.DeprecationMsg)
	}

	if s.LatestRetracted {
		add(FRetraction, -40, "latest version %s is retracted by its own authors", s.LatestVersion)
	} else if s.RetractCount > 0 {
		add(FRetraction, -5, "%d retract directive(s) in go.mod (earlier versions withdrawn)", s.RetractCount)
	}

	switch {
	case s.MapStatus == "vanity_dead":
		add(FRepo, -40, "vanity import path no longer resolves (domain or server gone)")
	case s.MapStatus == "unmappable":
		add(FRepo, 0, "source repository could not be determined")
	case s.RepoStatus == "not_found":
		add(FRepo, -50, "source repository %s is gone (deleted, renamed, or made private)", s.RepoURL)
	case s.RepoStatus == "host_unreachable":
		add(FRepo, -40, "source host for %s is unreachable", s.RepoURL)
	case s.GHStatus == "ok" && s.GHArchived:
		add(FRepo, -40, "GitHub repository %s is archived (read-only)", s.RepoURL)
	case s.RepoStatus == "exists":
		add(FRepo, 0, "source repository %s exists", s.RepoURL)
	}

	if !s.LatestTime.IsZero() {
		last := s.LatestTime
		src := "release"
		if s.GHStatus == "ok" && s.GHPushedAt.After(last) {
			last, src = s.GHPushedAt, "push"
		}
		months := int(now.Sub(last).Hours() / 24 / 30.44)
		switch {
		case months >= 48:
			add(FStaleness, -35, "no %s in %d months (last %s)", src, months, last.Format("2006-01-02"))
		case months >= 24:
			add(FStaleness, -25, "no %s in %d months (last %s)", src, months, last.Format("2006-01-02"))
		case months >= 12:
			add(FStaleness, -10, "no %s in %d months (last %s)", src, months, last.Format("2006-01-02"))
		default:
			add(FStaleness, 0, "last %s %s (%d months ago)", src, last.Format("2006-01-02"), months)
		}
	}

	if s.SuccessorPath != "" {
		add(FSuccessor, -20, "superseded: newer major version %s exists", s.SuccessorPath)
	}

	switch {
	case s.TaggedCount == 0:
		add(FReleases, -15, "no tagged versions (pseudo-versions only)")
	case s.ReleaseCount == 0:
		add(FReleases, -10, "only prerelease versions tagged (%d)", s.TaggedCount)
	case s.ReleaseCount <= 2:
		add(FReleases, -5, "only %d release(s)", s.ReleaseCount)
	default:
		add(FReleases, 0, "%d releases", s.ReleaseCount)
	}

	if s.Major == 0 && s.TaggedCount > 0 {
		add(FMajor, -5, "never reached v1 (latest %s)", s.LatestVersion)
	}

	if r.Score < 0 {
		r.Score = 0
	}
	r.Grade = grade(r.Score)
	return r
}

// FromDB loads signals for one studied module.
func FromDB(db *sql.DB, path string) (Signals, error) {
	rows, err := LoadAll(db, `WHERE path = ?`, path)
	if err != nil {
		return Signals{}, err
	}
	if len(rows) == 0 {
		return Signals{}, sql.ErrNoRows
	}
	return rows[0], nil
}

// LoadAll loads signals for every fetched module matching where.
func LoadAll(db *sql.DB, where string, args ...any) ([]Signals, error) {
	rows, err := db.Query(`SELECT path, proxy_status, COALESCE(deprecated,0), COALESCE(deprecation_msg,''),
		COALESCE(latest_retracted,0), COALESCE(retract_count,0), COALESCE(latest_version,''),
		COALESCE(latest_time,''), COALESCE(first_time,''), COALESCE(release_count,0), COALESCE(tagged_count,0),
		COALESCE(major,0), COALESCE(successor_path,''), COALESCE(repo_url,''), COALESCE(map_status,''),
		COALESCE(repo_status,''), COALESCE(gh_status,''), COALESCE(gh_archived,0), COALESCE(gh_pushed_at,'')
		FROM modules `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Signals
	for rows.Next() {
		var s Signals
		var status, latest, first, pushed string
		if err := rows.Scan(&s.Path, &status, &s.Deprecated, &s.DeprecationMsg, &s.LatestRetracted,
			&s.RetractCount, &s.LatestVersion, &latest, &first, &s.ReleaseCount, &s.TaggedCount,
			&s.Major, &s.SuccessorPath, &s.RepoURL, &s.MapStatus, &s.RepoStatus, &s.GHStatus,
			&s.GHArchived, &pushed); err != nil {
			return nil, err
		}
		s.OnProxy = status == "ok"
		s.LatestTime, _ = time.Parse(time.RFC3339, latest)
		s.FirstTime, _ = time.Parse(time.RFC3339, first)
		s.GHPushedAt, _ = time.Parse(time.RFC3339, pushed)
		out = append(out, s)
	}
	return out, rows.Err()
}

// SaveAll scores every fetched module as of now and writes the results to
// the scores table, replacing any earlier scores. It returns the count saved.
func SaveAll(db *sql.DB, now time.Time) (int, error) {
	all, err := LoadAll(db, `WHERE proxy_status IN ('ok', 'not_found')`)
	if err != nil {
		return 0, err
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM scores`); err != nil {
		return 0, err
	}
	stmt, err := tx.Prepare(`INSERT INTO scores (path, score, grade, as_of, deprecation, retraction,
		repo, staleness, successor, releases, major, evidence) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	asOf := now.Format("2006-01-02")
	for _, s := range all {
		r := Score(s, now, nil)
		pts := map[string]int{}
		for _, e := range r.Evidence {
			pts[e.Feature] += e.Points
		}
		ev, err := json.Marshal(r.Evidence)
		if err != nil {
			return 0, err
		}
		if _, err := stmt.Exec(r.Path, r.Score, r.Grade, asOf, pts[FDeprecation], pts[FRetraction],
			pts[FRepo], pts[FStaleness], pts[FSuccessor], pts[FReleases], pts[FMajor], string(ev)); err != nil {
			return 0, err
		}
	}
	return len(all), tx.Commit()
}

// Live gathers signals for any module path straight from the network, so
// the scorer works on modules outside the study sample.
func Live(ctx context.Context, path string) (Signals, error) {
	m := proxy.Fetch(ctx, path, 2) // first and latest .info are enough to score
	if m.Status == "error" {
		return Signals{}, fmt.Errorf("proxy: %s", m.Err)
	}
	s := Signals{
		Path: path, OnProxy: m.Status == "ok",
		Deprecated: m.Deprecated, DeprecationMsg: m.DeprecationMsg,
		LatestRetracted: m.LatestRetracted, RetractCount: m.RetractCount,
		LatestVersion: m.LatestVersion, LatestTime: m.LatestTime, FirstTime: m.FirstTime,
		ReleaseCount: m.ReleaseCount, TaggedCount: m.TaggedCount,
		Major: m.Major, SuccessorPath: m.SuccessorPath,
	}
	if !s.OnProxy {
		return s, nil
	}
	var ovcs, ourl, osub string
	if m.Origin != nil {
		ovcs, ourl, osub = m.Origin.VCS, m.Origin.URL, m.Origin.Subdir
	}
	mp := repo.Map(ctx, path, ovcs, ourl, osub)
	s.RepoURL, s.MapStatus = mp.URL, mp.Status
	if mp.Status == "mapped" {
		s.RepoStatus, _ = repo.Check(ctx, mp.URL, mp.VCS)
		if mp.Host == "github.com" {
			if gh, err := repo.GitHub(ctx, mp.URL); err == nil {
				s.GHStatus, s.GHArchived = gh.Status, gh.Archived
				s.GHPushedAt, _ = time.Parse(time.RFC3339, gh.PushedAt)
			}
		}
	}
	return s, nil
}
