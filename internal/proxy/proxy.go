// Package proxy fetches per-module metadata from proxy.golang.org: the
// version list, each version's commit time, and the latest go.mod (which
// carries deprecation notices and retract directives).
package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"

	"godecay/internal/fetch"
)

const base = "https://proxy.golang.org/"

// cacheOnly asks the proxy to answer from its cache instead of fetching
// from origin. Every studied module came from the proxy's own index, so
// its data is cached; without this, probing a path that does not exist
// (such as a missing /v2) makes the proxy clone the upstream repository,
// which can take minutes for very large repositories.
var cacheOnly = map[string]string{"Disable-Module-Fetch": "true"}

// Version is one tagged version and its commit time.
type Version struct {
	Version    string
	Time       time.Time
	Prerelease bool
}

// Origin is where the proxy says a version's source came from.
type Origin struct {
	VCS    string
	URL    string
	Subdir string
}

// Module is everything the proxy stage learns about one module.
type Module struct {
	Path            string
	Status          string // ok | not_found | error
	Err             string
	TaggedCount     int
	ReleaseCount    int
	FirstVersion    string
	FirstTime       time.Time
	LatestVersion   string
	LatestTime      time.Time
	InfosComplete   bool
	Versions        []Version
	Deprecated      bool
	DeprecationMsg  string
	RetractCount    int
	LatestRetracted bool
	GoDirective     string
	RequireCount    int
	Major           int
	SuccessorPath   string
	Origin          *Origin
}

type info struct {
	Version string
	Time    time.Time
	Origin  *Origin
}

func escapedURL(path, suffix string) (string, error) {
	esc, err := module.EscapePath(path)
	if err != nil {
		return "", err
	}
	return base + esc + suffix, nil
}

func getInfo(ctx context.Context, path, version string) (*info, error) {
	ev, err := module.EscapeVersion(version)
	if err != nil {
		return nil, err
	}
	u, err := escapedURL(path, "/@v/"+ev+".info")
	if err != nil {
		return nil, err
	}
	resp, err := fetch.Get(ctx, u, cacheOnly)
	if err != nil {
		return nil, err
	}
	if resp.Status == 404 || resp.Status == 410 {
		return nil, nil // listed but not servable
	}
	if resp.Status != 200 {
		return nil, fmt.Errorf("%s@%s .info: HTTP %d", path, version, resp.Status)
	}
	var in info
	if err := json.Unmarshal(resp.Body, &in); err != nil {
		return nil, err
	}
	return &in, nil
}

// infoConcurrency bounds parallel .info requests within one module.
const infoConcurrency = 6

// getInfos fetches .info for each version concurrently. A nil map value
// means the proxy lists the version but cannot serve it.
func getInfos(ctx context.Context, path string, versions []string) (map[string]*info, error) {
	out := make(map[string]*info, len(versions))
	var mu sync.Mutex
	var firstErr error
	sem := make(chan struct{}, infoConcurrency)
	var wg sync.WaitGroup
	for _, v := range versions {
		wg.Add(1)
		sem <- struct{}{}
		go func(v string) {
			defer wg.Done()
			defer func() { <-sem }()
			in, err := getInfo(ctx, path, v)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			out[v] = in
		}(v)
	}
	wg.Wait()
	return out, firstErr
}

// listVersions returns the tagged versions, or ok=false if the module does
// not resolve on the proxy at all.
func listVersions(ctx context.Context, path string) (versions []string, ok bool, err error) {
	u, err := escapedURL(path, "/@v/list")
	if err != nil {
		return nil, false, err
	}
	resp, err := fetch.Get(ctx, u, cacheOnly)
	if err != nil {
		return nil, false, err
	}
	switch resp.Status {
	case 200:
	case 404, 410:
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("%s list: HTTP %d", path, resp.Status)
	}
	for _, v := range strings.Fields(string(resp.Body)) {
		if semver.IsValid(v) {
			versions = append(versions, v)
		}
	}
	sort.Slice(versions, func(i, j int) bool { return semver.Compare(versions[i], versions[j]) < 0 })
	return versions, true, nil
}

// Fetch gathers proxy metadata for one module. At most maxInfos .info
// requests are made; for modules with more versions, the earliest
// maxInfos-1 versions and the highest one are fetched.
func Fetch(ctx context.Context, path string, maxInfos int) *Module {
	m := &Module{Path: path}
	if err := fetchInto(ctx, m, maxInfos); err != nil {
		m.Status = "error"
		m.Err = err.Error()
	}
	return m
}

func fetchInto(ctx context.Context, m *Module, maxInfos int) error {
	versions, ok, err := listVersions(ctx, m.Path)
	if err != nil {
		return err
	}
	if !ok {
		m.Status = "not_found"
		return nil
	}
	m.Status = "ok"
	m.TaggedCount = len(versions)

	if len(versions) == 0 {
		// No tags: the module exists only as pseudo-versions. @latest
		// resolves to the newest commit.
		u, err := escapedURL(m.Path, "/@latest")
		if err != nil {
			return err
		}
		resp, err := fetch.Get(ctx, u, cacheOnly)
		if err != nil {
			return err
		}
		if resp.Status != 200 {
			m.Status = "not_found"
			return nil
		}
		var in info
		if err := json.Unmarshal(resp.Body, &in); err != nil {
			return err
		}
		m.LatestVersion, m.LatestTime = in.Version, in.Time
		m.FirstVersion, m.FirstTime = in.Version, in.Time
		m.Origin = in.Origin
		m.InfosComplete = true
	} else {
		toFetch := versions
		m.InfosComplete = true
		if maxInfos > 0 && len(versions) > maxInfos {
			toFetch = append(append([]string{}, versions[:maxInfos-1]...), versions[len(versions)-1])
			m.InfosComplete = false
		}
		infos, err := getInfos(ctx, m.Path, toFetch)
		if err != nil {
			return err
		}
		// Drop versions the proxy lists but cannot serve (for example a
		// v2.0.0 tag whose go.mod lacks the /v2 suffix). They were never
		// usable releases.
		var served []string
		for _, v := range versions {
			if in, fetched := infos[v]; !fetched || in != nil {
				served = append(served, v)
			}
		}
		if len(served) == 0 {
			m.Status = "not_found"
			return nil
		}
		versions = served
		m.TaggedCount = len(versions)
		var latestInfo *info
		for _, v := range toFetch {
			in := infos[v]
			if in == nil {
				continue
			}
			pre := semver.Prerelease(v) != ""
			m.Versions = append(m.Versions, Version{Version: v, Time: in.Time, Prerelease: pre})
			if m.FirstTime.IsZero() || in.Time.Before(m.FirstTime) {
				m.FirstVersion, m.FirstTime = v, in.Time
			}
			if in.Time.After(m.LatestTime) {
				m.LatestTime = in.Time
			}
			if v == versions[len(versions)-1] {
				latestInfo = in
			}
		}
		for _, v := range versions {
			if semver.Prerelease(v) == "" {
				m.ReleaseCount++
			}
		}
		m.LatestVersion = latestRelease(versions)
		if latestInfo != nil {
			m.Origin = latestInfo.Origin
		}
	}

	if err := fetchGoMod(ctx, m); err != nil {
		return err
	}
	m.Major = majorOf(m.LatestVersion)
	return findSuccessor(ctx, m)
}

// latestRelease mirrors the go command's choice: the highest release
// version, or the highest prerelease if there are no releases.
func latestRelease(sorted []string) string {
	for i := len(sorted) - 1; i >= 0; i-- {
		if semver.Prerelease(sorted[i]) == "" {
			return sorted[i]
		}
	}
	return sorted[len(sorted)-1]
}

func majorOf(v string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(semver.Major(v), "v"))
	if err != nil {
		return 0
	}
	return n
}

func fetchGoMod(ctx context.Context, m *Module) error {
	ev, err := module.EscapeVersion(m.LatestVersion)
	if err != nil {
		return err
	}
	u, err := escapedURL(m.Path, "/@v/"+ev+".mod")
	if err != nil {
		return err
	}
	resp, err := fetch.Get(ctx, u, cacheOnly)
	if err != nil {
		return err
	}
	if resp.Status == 404 || resp.Status == 410 {
		return nil // go.mod unavailable; leave go.mod signals unset
	}
	if resp.Status != 200 {
		return fmt.Errorf("%s .mod: HTTP %d", m.Path, resp.Status)
	}
	f, err := modfile.ParseLax("go.mod", resp.Body, nil)
	if err != nil {
		// A malformed go.mod is data, not a fatal error; record nothing.
		return nil
	}
	if f.Module != nil && f.Module.Deprecated != "" {
		m.Deprecated = true
		m.DeprecationMsg = f.Module.Deprecated
	}
	if f.Go != nil {
		m.GoDirective = f.Go.Version
	}
	m.RequireCount = len(f.Require)
	m.RetractCount = len(f.Retract)
	for _, r := range f.Retract {
		if semver.Compare(m.LatestVersion, r.Low) >= 0 && semver.Compare(m.LatestVersion, r.High) <= 0 {
			m.LatestRetracted = true
		}
	}
	return nil
}

// findSuccessor checks whether the next major version path (path/vN+1)
// has been published. A module whose authors moved to a new major path is
// superseded even if it was never formally deprecated.
func findSuccessor(ctx context.Context, m *Module) error {
	prefix, pathMajor, ok := module.SplitPathVersion(m.Path)
	if !ok || strings.HasPrefix(pathMajor, ".") { // gopkg.in uses .vN; skip
		return nil
	}
	next := m.Major + 1
	if next < 2 {
		next = 2
	}
	candidate := fmt.Sprintf("%s/v%d", prefix, next)
	versions, found, err := listVersions(ctx, candidate)
	if err != nil {
		return err
	}
	if found && len(versions) > 0 {
		m.SuccessorPath = candidate
	}
	return nil
}

// Select copies n randomly chosen index paths that are not yet in modules
// into modules as pending rows. It returns how many were added.
func Select(db *sql.DB, n int, seed int64) (int, error) {
	rows, err := db.Query(`SELECT path FROM index_seen WHERE path NOT IN (SELECT path FROM modules)`)
	if err != nil {
		return 0, err
	}
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return 0, err
		}
		paths = append(paths, p)
	}
	rows.Close()
	sort.Strings(paths) // deterministic order before shuffling
	r := rand.New(rand.NewSource(seed))
	r.Shuffle(len(paths), func(i, j int) { paths[i], paths[j] = paths[j], paths[i] })
	if n > len(paths) {
		n = len(paths)
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	for _, p := range paths[:n] {
		if _, err := tx.Exec(`INSERT INTO modules (path) VALUES (?)`, p); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	return n, tx.Commit()
}

// FetchPending fetches proxy metadata for every pending (or previously
// failed, if retryErrors) module using `workers` concurrent workers.
func FetchPending(ctx context.Context, db *sql.DB, workers, maxInfos int, retryErrors bool) error {
	q := `SELECT path FROM modules WHERE proxy_status = 'pending'`
	if retryErrors {
		q = `SELECT path FROM modules WHERE proxy_status IN ('pending', 'error')`
	}
	rows, err := db.Query(q)
	if err != nil {
		return err
	}
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return err
		}
		paths = append(paths, p)
	}
	rows.Close()
	log.Printf("proxy: %d modules to fetch", len(paths))

	jobs := make(chan string)
	results := make(chan *Module)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				results <- Fetch(ctx, p, maxInfos)
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, p := range paths {
			select {
			case jobs <- p:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()

	done, errs := 0, 0
	for m := range results {
		if err := Save(db, m); err != nil {
			return err
		}
		done++
		if m.Status == "error" {
			errs++
		}
		if done%250 == 0 {
			log.Printf("proxy: %d/%d fetched (%d errors)", done, len(paths), errs)
		}
	}
	log.Printf("proxy: finished %d modules (%d errors)", done, errs)
	return ctx.Err()
}

func ts(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}

// Save writes a fetched module and its versions.
func Save(db *sql.DB, m *Module) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	var ovcs, ourl, osub any
	if m.Origin != nil {
		ovcs, ourl, osub = nullStr(m.Origin.VCS), nullStr(m.Origin.URL), nullStr(m.Origin.Subdir)
	}
	_, err = tx.Exec(`INSERT INTO modules (path) VALUES (?) ON CONFLICT(path) DO NOTHING`, m.Path)
	if err == nil {
		_, err = tx.Exec(`UPDATE modules SET
			proxy_status = ?, proxy_error = ?, fetched_at = ?,
			tagged_count = ?, release_count = ?,
			first_version = ?, first_time = ?, latest_version = ?, latest_time = ?, infos_complete = ?,
			deprecated = ?, deprecation_msg = ?, retract_count = ?, latest_retracted = ?,
			go_directive = ?, require_count = ?, major = ?, successor_path = ?,
			origin_vcs = ?, origin_url = ?, origin_subdir = ?
			WHERE path = ?`,
			m.Status, nullStr(m.Err), time.Now().UTC().Format(time.RFC3339),
			m.TaggedCount, m.ReleaseCount,
			nullStr(m.FirstVersion), ts(m.FirstTime), nullStr(m.LatestVersion), ts(m.LatestTime), m.InfosComplete,
			m.Deprecated, nullStr(m.DeprecationMsg), m.RetractCount, m.LatestRetracted,
			nullStr(m.GoDirective), m.RequireCount, m.Major, nullStr(m.SuccessorPath),
			ovcs, ourl, osub, m.Path)
	}
	if err == nil {
		_, err = tx.Exec(`DELETE FROM versions WHERE path = ?`, m.Path)
	}
	for _, v := range m.Versions {
		if err != nil {
			break
		}
		_, err = tx.Exec(`INSERT INTO versions (path, version, time, prerelease) VALUES (?, ?, ?, ?)`,
			m.Path, v.Version, ts(v.Time), v.Prerelease)
	}
	if err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
