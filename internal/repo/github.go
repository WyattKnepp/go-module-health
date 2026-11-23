package repo

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"godecay/internal/fetch"
)

// GitHubInfo is what the GitHub REST API adds beyond `git ls-remote`:
// whether the repo is archived and when it was last pushed to.
type GitHubInfo struct {
	Status   string // ok | not_found | error
	Archived bool
	PushedAt string
	Err      string
}

// ErrNetwork means the API could not be reached at all (for example, the
// machine is offline), as opposed to GitHub answering with an error.
var ErrNetwork = errors.New("github: network unreachable")

// ErrNoToken means no GitHub token was found.
var ErrNoToken = errors.New("no GitHub token: set GITHUB_TOKEN or write it to ~/.config/godecay/token")

// token returns $GITHUB_TOKEN, or the contents of ~/.config/godecay/token.
func token() string {
	if t := os.Getenv("GITHUB_TOKEN"); t != "" {
		return t
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(home, ".config", "godecay", "token"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// OwnerRepo turns a github.com repository URL into "owner/repo".
func OwnerRepo(repoURL string) string {
	return strings.TrimSuffix(strings.TrimPrefix(repoURL, "https://github.com/"), ".git")
}

// GitHubAPI sends an authenticated GET to api.github.com (path starts with
// "/"). accept overrides the default JSON media type when non-empty. It
// waits out the rate limit when the quota is exhausted, and returns an
// error for a rejected token (HTTP 401) so callers stop instead of
// recording bad data.
func GitHubAPI(ctx context.Context, path, accept string) (*fetch.Response, error) {
	tok := token()
	if tok == "" {
		return nil, ErrNoToken
	}
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	resp, err := fetch.Get(ctx, "https://api.github.com"+path, map[string]string{
		"Authorization":        "Bearer " + tok,
		"Accept":               accept,
		"X-GitHub-Api-Version": "2022-11-28",
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrNetwork, err)
	}
	waitForQuota(ctx, resp.Header.Get("X-RateLimit-Remaining"), resp.Header.Get("X-RateLimit-Reset"))
	if resp.Status == 401 {
		// Bad or expired token: stop rather than mark every repo as an error.
		return nil, errors.New("github: token rejected (HTTP 401); check ~/.config/godecay/token")
	}
	return resp, nil
}

// GitHub looks up one github.com repository URL. It waits out the rate
// limit when the API says the quota is exhausted.
func GitHub(ctx context.Context, repoURL string) (GitHubInfo, error) {
	resp, err := GitHubAPI(ctx, "/repos/"+OwnerRepo(repoURL), "")
	if err != nil {
		return GitHubInfo{}, err
	}
	switch resp.Status {
	case 200:
		var body struct {
			Archived bool   `json:"archived"`
			PushedAt string `json:"pushed_at"`
		}
		if err := json.Unmarshal(resp.Body, &body); err != nil {
			return GitHubInfo{Status: "error", Err: err.Error()}, nil
		}
		return GitHubInfo{Status: "ok", Archived: body.Archived, PushedAt: body.PushedAt}, nil
	case 404, 451:
		return GitHubInfo{Status: "not_found"}, nil
	}
	return GitHubInfo{Status: "error", Err: "HTTP " + strconv.Itoa(resp.Status)}, nil
}

func waitForQuota(ctx context.Context, remaining, reset string) {
	if remaining != "0" {
		return
	}
	epoch, err := strconv.ParseInt(reset, 10, 64)
	if err != nil {
		return
	}
	d := time.Until(time.Unix(epoch, 0)) + 5*time.Second
	if d <= 0 {
		return
	}
	log.Printf("github: rate limit exhausted, sleeping %s", d.Round(time.Second))
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

// GitHubPending queries the API for each distinct github.com repository not
// yet looked up, or whose lookup failed. It runs sequentially to stay well
// inside rate limits and is resumable: rerunning skips repositories already
// looked up. If the network goes away, it waits for it to come back instead
// of recording failures.
func GitHubPending(ctx context.Context, db *sql.DB, limit int) error {
	if token() == "" {
		return ErrNoToken
	}
	// Repositories behind study-set modules (3+ releases) come first, so a
	// partial run still covers the modules the report analyzes.
	q := `SELECT repo_url FROM modules WHERE repo_host = 'github.com' AND (gh_status IS NULL OR gh_status = 'error')
		GROUP BY repo_url ORDER BY MAX(COALESCE(release_count, 0) >= 3) DESC, repo_url`
	if limit > 0 {
		q += " LIMIT " + strconv.Itoa(limit)
	}
	rows, err := db.Query(q)
	if err != nil {
		return err
	}
	var urls []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			rows.Close()
			return err
		}
		urls = append(urls, u)
	}
	rows.Close()
	log.Printf("github: %d repositories to look up", len(urls))
	for i, u := range urls {
		info, err := GitHub(ctx, u)
		for errors.Is(err, ErrNetwork) {
			log.Printf("%v; retrying in 1m", err)
			select {
			case <-time.After(time.Minute):
			case <-ctx.Done():
				return ctx.Err()
			}
			info, err = GitHub(ctx, u)
		}
		if err != nil {
			return err
		}
		if _, err := db.Exec(`UPDATE modules SET gh_status = ?, gh_archived = ?, gh_pushed_at = ? WHERE repo_url = ?`,
			info.Status, info.Archived, nz(info.PushedAt), u); err != nil {
			return err
		}
		if (i+1)%250 == 0 {
			log.Printf("github: %d/%d", i+1, len(urls))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}
