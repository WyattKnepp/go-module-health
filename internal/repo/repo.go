// Package repo maps module paths to source repositories and checks whether
// those repositories still exist.
package repo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"log"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/module"

	"godecay/internal/fetch"
)

// Mapping is where a module's source lives, and how we found out.
type Mapping struct {
	URL    string // clone URL, e.g. https://github.com/owner/repo
	VCS    string // git, hg, svn, ...
	Subdir string // directory of the module within the repo (monorepos)
	Host   string // github.com, gitlab.com, go.googlesource.com, ...
	Method string // origin | known-host | gopkg.in | go-get | none
	Status string // mapped | unmappable | vanity_dead
	Note   string
}

// Map resolves a module path to a repository. originVCS/originURL/originSubdir
// come from the proxy's .info Origin field when it was present; that is the
// most authoritative source because it is what the proxy actually fetched.
func Map(ctx context.Context, path, originVCS, originURL, originSubdir string) Mapping {
	if originURL != "" {
		return finish(Mapping{URL: originURL, VCS: originVCS, Subdir: originSubdir, Method: "origin", Status: "mapped"})
	}
	if m, ok := knownHost(path); ok {
		return finish(m)
	}
	return finish(goGet(ctx, path))
}

func finish(m Mapping) Mapping {
	if m.URL != "" {
		if u, err := url.Parse(m.URL); err == nil {
			m.Host = strings.ToLower(u.Host)
		}
	}
	return m
}

// stripMajor removes a trailing /vN major-version element from a subdir.
func stripMajor(sub string) string {
	parts := strings.Split(sub, "/")
	if n := len(parts); n > 0 {
		if _, pathMajor, ok := module.SplitPathVersion("x/" + parts[n-1]); ok && pathMajor != "" && pathMajor == "/"+parts[n-1] {
			parts = parts[:n-1]
		}
	}
	return strings.Join(parts, "/")
}

// knownHost handles hosts whose path layout is fixed and documented.
func knownHost(path string) (Mapping, bool) {
	el := strings.Split(path, "/")
	switch {
	case (el[0] == "github.com" || el[0] == "bitbucket.org") && len(el) >= 3:
		return Mapping{
			URL: "https://" + strings.Join(el[:3], "/"), VCS: "git",
			Subdir: stripMajor(strings.Join(el[3:], "/")),
			Method: "known-host", Status: "mapped",
		}, true
	case el[0] == "gitlab.com" && len(el) >= 3:
		// GitLab allows nested groups, so gitlab.com/a/b/c may be repo a/b/c
		// or repo a/b with subdir c. Assume the shortest and flag it.
		m := Mapping{
			URL: "https://" + strings.Join(el[:3], "/"), VCS: "git",
			Subdir: stripMajor(strings.Join(el[3:], "/")),
			Method: "known-host", Status: "mapped",
		}
		if m.Subdir != "" {
			m.Note = "gitlab nested-group ambiguity: assumed shortest repo path"
		}
		return m, true
	case el[0] == "golang.org" && len(el) >= 3 && el[1] == "x":
		return Mapping{
			URL: "https://go.googlesource.com/" + el[2], VCS: "git",
			Subdir: stripMajor(strings.Join(el[3:], "/")),
			Method: "known-host", Status: "mapped",
		}, true
	case el[0] == "gopkg.in" && len(el) >= 2:
		return gopkgIn(el)
	}
	return Mapping{}, false
}

var gopkgVersion = regexp.MustCompile(`^(.+)\.v\d+(-unstable)?$`)

// gopkgIn implements gopkg.in's documented rules:
//
//	gopkg.in/pkg.v3      -> github.com/go-pkg/pkg
//	gopkg.in/user/pkg.v3 -> github.com/user/pkg
func gopkgIn(el []string) (Mapping, bool) {
	if mm := gopkgVersion.FindStringSubmatch(el[1]); mm != nil {
		return Mapping{
			URL: "https://github.com/go-" + mm[1] + "/" + mm[1], VCS: "git",
			Subdir: strings.Join(el[2:], "/"), Method: "gopkg.in", Status: "mapped",
		}, true
	}
	if len(el) >= 3 {
		if mm := gopkgVersion.FindStringSubmatch(el[2]); mm != nil {
			return Mapping{
				URL: "https://github.com/" + el[1] + "/" + mm[1], VCS: "git",
				Subdir: strings.Join(el[3:], "/"), Method: "gopkg.in", Status: "mapped",
			}, true
		}
	}
	return Mapping{Method: "gopkg.in", Status: "unmappable", Note: "unrecognized gopkg.in path"}, true
}

var (
	metaTag  = regexp.MustCompile(`(?is)<meta\s[^>]*>`)
	nameAttr = regexp.MustCompile(`(?is)name\s*=\s*["']go-import["']`)
	content  = regexp.MustCompile(`(?is)content\s*=\s*["']([^"']*)["']`)
)

// goGet resolves a vanity import path the same way the go command does:
// fetch https://<path>?go-get=1 and read the go-import meta tag.
func goGet(ctx context.Context, path string) Mapping {
	resp, err := fetch.Get(ctx, "https://"+path+"?go-get=1", nil)
	if err != nil {
		return Mapping{Method: "go-get", Status: "vanity_dead", Note: shorten(err.Error())}
	}
	if resp.Status != 200 {
		return Mapping{Method: "go-get", Status: "vanity_dead", Note: fmt.Sprintf("HTTP %d", resp.Status)}
	}
	best := ""
	var bestFields []string
	for _, tag := range metaTag.FindAllString(string(resp.Body), -1) {
		if !nameAttr.MatchString(tag) {
			continue
		}
		c := content.FindStringSubmatch(tag)
		if c == nil {
			continue
		}
		f := strings.Fields(html.UnescapeString(c[1]))
		if len(f) != 3 {
			continue
		}
		prefix := f[0]
		if (path == prefix || strings.HasPrefix(path, prefix+"/")) && len(prefix) > len(best) {
			best, bestFields = prefix, f
		}
	}
	if bestFields == nil {
		return Mapping{Method: "go-get", Status: "unmappable", Note: "no matching go-import meta tag"}
	}
	if bestFields[1] == "mod" {
		return Mapping{Method: "go-get", Status: "unmappable", Note: "served by a module proxy (vcs=mod), no source repo"}
	}
	return Mapping{
		URL: bestFields[2], VCS: bestFields[1],
		Subdir: stripMajor(strings.TrimPrefix(strings.TrimPrefix(path, best), "/")),
		Method: "go-get", Status: "mapped",
	}
}

func shorten(s string) string {
	if len(s) > 200 {
		return s[:200]
	}
	return s
}

// Check reports whether a repository still exists: exists | not_found |
// host_unreachable | error | skipped. It uses `git ls-remote`, which needs
// no API token and works on any git host. Credential prompts and helpers
// are disabled so a missing (or private) repository fails fast instead of
// prompting; GitHub cannot distinguish deleted from private this way.
func Check(ctx context.Context, repoURL, vcs string) (status, detail string) {
	if vcs != "git" {
		return "skipped", "vcs " + vcs + " not checked"
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git",
		"-c", "credential.helper=", "-c", "core.askPass=",
		"ls-remote", repoURL, "HEAD")
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=")
	out, err := cmd.CombinedOutput()
	if err == nil {
		return "exists", ""
	}
	msg := strings.ToLower(string(out))
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "error", "timeout"
	case strings.Contains(msg, "could not resolve host"),
		strings.Contains(msg, "failed to connect"),
		strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "ssl certificate problem"),
		strings.Contains(msg, "no route to host"):
		return "host_unreachable", shorten(strings.TrimSpace(string(out)))
	case strings.Contains(msg, "not found"),
		strings.Contains(msg, "does not exist"),
		strings.Contains(msg, "could not read username"),
		strings.Contains(msg, "authentication failed"),
		strings.Contains(msg, "returned error: 403"),
		strings.Contains(msg, "returned error: 404"),
		strings.Contains(msg, "returned error: 410"),
		strings.Contains(msg, "not appear to be a git repository"):
		return "not_found", shorten(strings.TrimSpace(string(out)))
	}
	return "error", shorten(strings.TrimSpace(string(out)))
}

// MapPending fills in repository mappings for fetched modules that lack one.
func MapPending(ctx context.Context, db *sql.DB, workers int) error {
	type row struct{ path, vcs, url, subdir string }
	rows, err := db.Query(`SELECT path, COALESCE(origin_vcs,''), COALESCE(origin_url,''), COALESCE(origin_subdir,'') FROM modules
		WHERE proxy_status = 'ok' AND map_status IS NULL`)
	if err != nil {
		return err
	}
	var todo []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.path, &r.vcs, &r.url, &r.subdir); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, r)
	}
	rows.Close()
	log.Printf("map: %d modules to map", len(todo))

	type result struct {
		path string
		m    Mapping
	}
	results := make(chan result)
	jobs := make(chan row)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range jobs {
				results <- result{r.path, Map(ctx, r.path, r.vcs, r.url, r.subdir)}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, r := range todo {
			select {
			case jobs <- r:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()
	n := 0
	for r := range results {
		m := r.m
		if _, err := db.Exec(`UPDATE modules SET repo_url = ?, repo_subdir = ?, repo_host = ?,
			map_method = ?, map_status = ?, map_note = ? WHERE path = ?`,
			nz(m.URL), nz(m.Subdir), nz(m.Host), m.Method, m.Status, nz(m.Note), r.path); err != nil {
			return err
		}
		// Repos that cannot be checked get their status settled here.
		if m.Status != "mapped" {
			if _, err := db.Exec(`UPDATE modules SET repo_status = 'skipped', repo_error = ? WHERE path = ?`,
				"not mapped: "+m.Status, r.path); err != nil {
				return err
			}
		}
		if n++; n%250 == 0 {
			log.Printf("map: %d/%d", n, len(todo))
		}
	}
	log.Printf("map: finished %d modules", n)
	return ctx.Err()
}

// CheckPending runs Check once per distinct unchecked repository URL and
// applies the result to every module in that repository.
func CheckPending(ctx context.Context, db *sql.DB, workers int) error {
	rows, err := db.Query(`SELECT repo_url, MIN(COALESCE(origin_vcs, 'git')) FROM modules
		WHERE map_status = 'mapped' AND repo_status IS NULL GROUP BY repo_url`)
	if err != nil {
		return err
	}
	type job struct{ url, vcs string }
	var todo []job
	for rows.Next() {
		var j job
		if err := rows.Scan(&j.url, &j.vcs); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, j)
	}
	rows.Close()
	log.Printf("repo check: %d distinct repositories", len(todo))

	type result struct{ url, status, detail string }
	jobs := make(chan job)
	results := make(chan result)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				s, d := Check(ctx, j.url, j.vcs)
				results <- result{j.url, s, d}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, j := range todo {
			select {
			case jobs <- j:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()
	n := 0
	now := time.Now().UTC().Format(time.RFC3339)
	for r := range results {
		if _, err := db.Exec(`UPDATE modules SET repo_status = ?, repo_error = ?, repo_checked_at = ?
			WHERE repo_url = ? AND repo_status IS NULL`, r.status, nz(r.detail), now, r.url); err != nil {
			return err
		}
		if n++; n%250 == 0 {
			log.Printf("repo check: %d/%d", n, len(todo))
		}
	}
	log.Printf("repo check: finished %d repositories", n)
	return ctx.Err()
}

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}
