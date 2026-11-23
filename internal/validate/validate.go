// Package validate builds the manual validation sheet: a random sample of
// modules the study labels "abandoned", each with clues gathered from
// GitHub and a pre-filled guess, so a person can confirm or reject the
// label quickly. It also summarizes the answers once the sheet is filled in.
package validate

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"

	"godecay/internal/fetch"
	"godecay/internal/repo"
)

//go:embed instructions.txt
var instructions string

// SheetName and InstructionsName are the files Build writes into its
// output directory.
const (
	SheetName        = "validation_sheet.csv"
	InstructionsName = "INSTRUCTIONS.txt"
)

// Answer codes the reviewer types into the sheet.
const (
	Abandoned = "A"
	Finished  = "F"
	Active    = "S" // still active: being worked on, just no new release
	Unsure    = "?"
)

// Config controls which modules are sampled.
type Config struct {
	N             int
	Seed          int64
	AsOf          time.Time
	AbandonMonths int
	MinReleases   int
	OutDir        string
	Force         bool // overwrite an existing sheet
}

// Clues is what Build gathers for one repository.
type Clues struct {
	Archived         bool
	PushedAt         time.Time
	OpenCount        int    // open issues + pull requests, as GitHub reports it
	ReadmeQuote      string // text around a phrase like "no longer maintained"
	ReadmeStrong     bool   // the phrase is a clear statement, not just "deprecated"
	RecentIssues     int    // open issues (not PRs) among the newest 10, opened in the last 24 months
	RecentUnanswered int    // of those, how many have no comments
	NewestIssue      time.Time
}

type row struct {
	path, repoURL, latestVersion string
	latestTime                   time.Time
}

// Build samples cfg.N abandoned study-set modules on GitHub (at most one
// per repository, so a big monorepo cannot fill the sheet), looks each one
// up, and writes the sheet and instructions into cfg.OutDir.
func Build(ctx context.Context, db *sql.DB, cfg Config) error {
	sheet := filepath.Join(cfg.OutDir, SheetName)
	if _, err := os.Stat(sheet); err == nil && !cfg.Force {
		return fmt.Errorf("%s already exists; it may hold answers. Use -force to replace it", sheet)
	}
	cutoff := cfg.AsOf.Add(-time.Duration(float64(cfg.AbandonMonths) * 30.44 * 24 * float64(time.Hour)))
	rows, err := db.Query(`SELECT path, repo_url, latest_version, latest_time FROM modules
		WHERE proxy_status = 'ok' AND release_count >= ? AND repo_host = 'github.com' AND gh_status = 'ok'
		  AND first_time >= '1990' AND latest_time < ?
		ORDER BY path`, cfg.MinReleases, cutoff.Format(time.RFC3339))
	if err != nil {
		return err
	}
	var all []row
	for rows.Next() {
		var r row
		var lt string
		if err := rows.Scan(&r.path, &r.repoURL, &r.latestVersion, &lt); err != nil {
			rows.Close()
			return err
		}
		r.latestTime, _ = time.Parse(time.RFC3339, lt)
		all = append(all, r)
	}
	rows.Close()
	rand.New(rand.NewSource(cfg.Seed)).Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })

	seen := map[string]bool{}
	var picked []row
	for _, r := range all {
		if len(picked) == cfg.N {
			break
		}
		if !seen[r.repoURL] {
			seen[r.repoURL] = true
			picked = append(picked, r)
		}
	}
	log.Printf("validate: %d abandoned modules on GitHub to choose from; sampled %d", len(all), len(picked))

	if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
		return err
	}
	// Write to a temporary file and rename at the end, so a failed run
	// never leaves a partial sheet that looks finished.
	f, err := os.Create(sheet + ".tmp")
	if err != nil {
		return err
	}
	defer os.Remove(sheet + ".tmp")
	defer f.Close()
	w := csv.NewWriter(f)
	w.Write([]string{"row", "module", "github_link", "latest_version", "last_release", "years_since_release",
		"last_code_push", "archived", "readme_says", "open_issues_and_prs", "recent_issues_unanswered",
		"newest_open_issue", "tool_guess", "why_the_tool_guessed_that", "YOUR_ANSWER", "YOUR_NOTES"})
	for i, r := range picked {
		c, err := gather(ctx, r.repoURL)
		if err != nil {
			return fmt.Errorf("%s: %w", r.repoURL, err)
		}
		guess, why := Guess(c, cfg.AsOf)
		w.Write([]string{
			fmt.Sprint(i + 1), r.path, r.repoURL, r.latestVersion, day(r.latestTime),
			fmt.Sprintf("%.1f", cfg.AsOf.Sub(r.latestTime).Hours()/24/365.25),
			day(c.PushedAt), yesNo(c.Archived), c.ReadmeQuote, fmt.Sprint(c.OpenCount),
			fmt.Sprintf("%d of %d", c.RecentUnanswered, c.RecentIssues), day(c.NewestIssue),
			guess, why, "", "",
		})
		if (i+1)%10 == 0 {
			log.Printf("validate: %d/%d", i+1, len(picked))
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(sheet+".tmp", sheet); err != nil {
		return err
	}
	text := strings.ReplaceAll(instructions, "{{N}}", fmt.Sprint(len(picked)))
	text = strings.ReplaceAll(text, "{{ASOF}}", day(cfg.AsOf))
	if err := os.WriteFile(filepath.Join(cfg.OutDir, InstructionsName), []byte(text), 0o644); err != nil {
		return err
	}
	log.Printf("validate: wrote %s and %s", sheet, filepath.Join(cfg.OutDir, InstructionsName))
	return nil
}

// strongPhrases are clear statements that a project is over. A bare
// "deprecated" is checked separately because READMEs often use it about
// a single function or option.
var strongPhrases = []string{
	"no longer maintained", "no longer being maintained", "not maintained", "unmaintained",
	"not actively maintained", "no longer actively maintained", "no longer supported",
	"no longer under active development", "no longer developed", "not under active development",
	"looking for a new maintainer", "looking for maintainers", "maintainers wanted", "maintainer wanted",
	"this project is archived", "this repository is archived", "this project is deprecated",
	"this repository is deprecated", "this package is deprecated", "this library is deprecated",
	"this module is deprecated", "this project has been abandoned", "end of life", "end-of-life",
	"this project has moved", "this repository has moved", "has been superseded",
}

// findPhrase returns a short quote around the first known phrase in text,
// and whether that phrase is a strong one.
func findPhrase(text string) (quote string, strong bool) {
	lower := strings.ToLower(text)
	at, n := -1, 0
	for _, p := range strongPhrases {
		if i := strings.Index(lower, p); i >= 0 && (at < 0 || i < at) {
			at, n, strong = i, len(p), true
		}
	}
	if at < 0 {
		if at = strings.Index(lower, "deprecated"); at < 0 {
			return "", false
		}
		n = len("deprecated")
	}
	lo, hi := max(0, at-60), min(len(lower), at+n+60)
	return "..." + strings.Join(strings.Fields(lower[lo:hi]), " ") + "...", strong
}

// gather collects the clues for one repository: three API calls (repo,
// README, newest open issues).
func gather(ctx context.Context, repoURL string) (Clues, error) {
	var c Clues
	or := repo.OwnerRepo(repoURL)

	resp, err := retryNetwork(ctx, "/repos/"+or, "")
	if err != nil {
		return c, err
	}
	var info struct {
		Archived    bool   `json:"archived"`
		PushedAt    string `json:"pushed_at"`
		OpenIssues  int    `json:"open_issues_count"`
		Description string `json:"description"`
	}
	if resp.Status == 200 {
		json.Unmarshal(resp.Body, &info)
	}
	c.Archived, c.OpenCount = info.Archived, info.OpenIssues
	c.PushedAt, _ = time.Parse(time.RFC3339, info.PushedAt)

	resp, err = retryNetwork(ctx, "/repos/"+or+"/readme", "application/vnd.github.raw")
	if err != nil {
		return c, err
	}
	text := info.Description
	if resp.Status == 200 {
		text += "\n" + string(resp.Body)
	}
	c.ReadmeQuote, c.ReadmeStrong = findPhrase(text)

	resp, err = retryNetwork(ctx, "/repos/"+or+"/issues?state=open&sort=created&direction=desc&per_page=30", "")
	if err != nil {
		return c, err
	}
	if resp.Status == 200 {
		var issues []struct {
			CreatedAt   string           `json:"created_at"`
			Comments    int              `json:"comments"`
			PullRequest *json.RawMessage `json:"pull_request"`
		}
		json.Unmarshal(resp.Body, &issues)
		seen := 0
		for _, is := range issues {
			if is.PullRequest != nil || seen == 10 {
				continue
			}
			seen++
			t, _ := time.Parse(time.RFC3339, is.CreatedAt)
			if c.NewestIssue.IsZero() {
				c.NewestIssue = t
			}
			if time.Since(t) < 2*365*24*time.Hour {
				c.RecentIssues++
				if is.Comments == 0 {
					c.RecentUnanswered++
				}
			}
		}
	}
	return c, nil
}

// retryNetwork waits for the network to come back instead of failing,
// like the github stage does.
func retryNetwork(ctx context.Context, path, accept string) (*fetch.Response, error) {
	for {
		resp, err := repo.GitHubAPI(ctx, path, accept)
		if !errors.Is(err, repo.ErrNetwork) {
			return resp, err
		}
		log.Printf("%v; retrying in 1m", err)
		select {
		case <-time.After(time.Minute):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Guess is the tool's first guess for a reviewer to confirm or overrule,
// with a plain-language reason. Rules are checked in order.
func Guess(c Clues, asOf time.Time) (guess, why string) {
	switch {
	case c.Archived:
		return Abandoned, "the owner archived the repository on GitHub"
	case c.ReadmeStrong:
		return Abandoned, "the README says the project is over (see readme_says)"
	case c.RecentUnanswered >= 3:
		return Abandoned, fmt.Sprintf("%d issues opened in the last 2 years got no reply", c.RecentUnanswered)
	case !c.PushedAt.IsZero() && asOf.Sub(c.PushedAt) < 365*24*time.Hour:
		return Active, "code was pushed in the last 12 months (check it is not only automatic bot updates)"
	case c.ReadmeQuote != "":
		return Unsure, "the README mentions \"deprecated\"; read the quote to see if it means the whole project"
	case c.OpenCount <= 2:
		return Finished, "no recent code changes, but almost no open issues or complaints"
	}
	return Unsure, "no clear sign either way"
}

// Summary is the result of a filled-in sheet.
type Summary struct {
	Rows, Answered       int
	Counts               map[string]int
	Judged               int     // answered A, F, or S
	AbandonedShare       float64 // A / Judged
	Lo, Hi               float64 // 95% Wilson interval for AbandonedShare
	GuessChecked, Agreed int     // rows with a definite tool guess and an answer
	Invalid              []string
}

// Summarize reads a filled-in sheet.
func Summarize(path string) (Summary, error) {
	s := Summary{Counts: map[string]int{}}
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer f.Close()
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return s, err
	}
	if len(recs) < 2 {
		return s, errors.New("sheet has no rows")
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[strings.TrimSpace(h)] = i
	}
	ai, ok1 := col["YOUR_ANSWER"]
	gi, ok2 := col["tool_guess"]
	if !ok1 || !ok2 {
		return s, errors.New("sheet is missing the YOUR_ANSWER or tool_guess column")
	}
	for _, r := range recs[1:] {
		if len(r) <= ai || len(r) <= gi {
			continue
		}
		s.Rows++
		a := strings.ToUpper(strings.TrimSpace(r[ai]))
		if a == "" {
			continue
		}
		switch a {
		case Abandoned, Finished, Active, Unsure:
		default:
			s.Invalid = append(s.Invalid, fmt.Sprintf("row %s: %q", r[0], r[ai]))
			continue
		}
		s.Answered++
		s.Counts[a]++
		if g := r[gi]; g != Unsure && a != Unsure {
			s.GuessChecked++
			if g == a {
				s.Agreed++
			}
		}
	}
	s.Judged = s.Counts[Abandoned] + s.Counts[Finished] + s.Counts[Active]
	if s.Judged > 0 {
		s.AbandonedShare = float64(s.Counts[Abandoned]) / float64(s.Judged)
		s.Lo, s.Hi = wilson(s.Counts[Abandoned], s.Judged)
	}
	return s, nil
}

// wilson is the 95% Wilson score interval for k successes out of n.
func wilson(k, n int) (lo, hi float64) {
	const z = 1.96
	p, nf := float64(k)/float64(n), float64(n)
	d := 1 + z*z/nf
	c := (p + z*z/(2*nf)) / d
	h := z * math.Sqrt(p*(1-p)/nf+z*z/(4*nf*nf)) / d
	return math.Max(0, c-h), math.Min(1, c+h)
}

func day(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02")
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
