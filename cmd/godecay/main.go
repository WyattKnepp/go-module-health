// Command godecay measures abandonment and decay in the Go module ecosystem
// and scores the health of individual modules.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"time"

	"godecay/internal/analysis"
	"godecay/internal/index"
	"godecay/internal/proxy"
	"godecay/internal/repo"
	"godecay/internal/score"
	"godecay/internal/store"
	"godecay/internal/validate"
)

const usage = `godecay: measure decay in the Go module ecosystem.

Usage: godecay [-db file] <command> [flags]

Pipeline (run in order, each step is resumable):
  crawl     read the module index (sampled by default, or --full)
  select    pick a random sample of module paths to study
  fetch     fetch versions, timestamps, and go.mod from proxy.golang.org
  map       map module paths to source repositories
  check     check that each repository still exists (git ls-remote)
  github    archived/pushed_at from the GitHub API (needs GITHUB_TOKEN)
  analyze   write report.md and CSVs

  pilot     run crawl, select, fetch, map, check, analyze with pilot defaults

Tool:
  score     score one or more modules; use --live for modules not in the database
  save-scores
            score every fetched module and store the results in the scores table
  validate  write a hand-check sheet of sampled "abandoned" modules, or
            summarize a filled-in one with -summarize

Run 'godecay <command> -h' for flags.
`

func main() {
	log.SetFlags(log.Ltime)
	dbPath := flag.String("db", "godecay.db", "SQLite database file")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	if flag.NArg() < 1 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	cmd, args := flag.Arg(0), flag.Args()[1:]
	// score --live needs no database.
	if cmd == "score" {
		if err := cmdScore(ctx, *dbPath, args); err != nil {
			log.Fatal(err)
		}
		return
	}
	db, err := store.Open(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	var runErr error
	switch cmd {
	case "crawl":
		runErr = cmdCrawl(ctx, db, args)
	case "select":
		runErr = cmdSelect(db, args)
	case "fetch":
		runErr = cmdFetch(ctx, db, args)
	case "map":
		runErr = cmdMap(ctx, db, args)
	case "check":
		runErr = cmdCheck(ctx, db, args)
	case "github":
		runErr = cmdGitHub(ctx, db, args)
	case "analyze":
		runErr = cmdAnalyze(db, args)
	case "pilot":
		runErr = cmdPilot(ctx, db, args)
	case "validate":
		runErr = cmdValidate(ctx, db, args)
	case "save-scores":
		runErr = cmdSaveScores(db, args)
	default:
		flag.Usage()
		os.Exit(2)
	}
	if runErr != nil {
		log.Fatal(runErr)
	}
}

func cmdCrawl(ctx context.Context, db *sql.DB, args []string) error {
	fs := flag.NewFlagSet("crawl", flag.ExitOnError)
	full := fs.Bool("full", false, "read the entire index instead of sampling")
	slices := fs.Int("slices", 150, "number of evenly spaced start points (sample mode)")
	pages := fs.Int("pages", 1, "consecutive 2000-entry pages per start point (sample mode)")
	fs.Parse(args)
	if *full {
		return index.Full(ctx, db)
	}
	return index.Sample(ctx, db, *slices, *pages)
}

func cmdSelect(db *sql.DB, args []string) error {
	fs := flag.NewFlagSet("select", flag.ExitOnError)
	n := fs.Int("n", 5000, "number of module paths to add to the study")
	seed := fs.Int64("seed", 445, "random seed (for reproducibility)")
	fs.Parse(args)
	added, err := proxy.Select(db, *n, *seed)
	if err == nil {
		log.Printf("select: added %d modules", added)
	}
	return err
}

func cmdFetch(ctx context.Context, db *sql.DB, args []string) error {
	fs := flag.NewFlagSet("fetch", flag.ExitOnError)
	workers := fs.Int("workers", 12, "concurrent proxy requests")
	maxInfos := fs.Int("max-infos", 60, "max .info requests per module (0 = all)")
	retry := fs.Bool("retry-errors", false, "also retry modules that previously failed")
	fs.Parse(args)
	return proxy.FetchPending(ctx, db, *workers, *maxInfos, *retry)
}

func cmdMap(ctx context.Context, db *sql.DB, args []string) error {
	fs := flag.NewFlagSet("map", flag.ExitOnError)
	workers := fs.Int("workers", 12, "concurrent go-get lookups")
	fs.Parse(args)
	return repo.MapPending(ctx, db, *workers)
}

func cmdCheck(ctx context.Context, db *sql.DB, args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	workers := fs.Int("workers", 8, "concurrent git ls-remote processes")
	fs.Parse(args)
	return repo.CheckPending(ctx, db, *workers)
}

func cmdGitHub(ctx context.Context, db *sql.DB, args []string) error {
	fs := flag.NewFlagSet("github", flag.ExitOnError)
	limit := fs.Int("limit", 0, "max repositories to look up (0 = all)")
	fs.Parse(args)
	return repo.GitHubPending(ctx, db, *limit)
}

func analysisFlags(fs *flag.FlagSet) func() analysis.Config {
	out := fs.String("out", "reports", "output directory")
	abandon := fs.Int("abandon-months", 24, "months without a release that count as abandoned")
	minRel := fs.Int("min-releases", 3, "minimum releases for the study set")
	asOf := fs.String("as-of", "", "as-of date YYYY-MM-DD or RFC 3339 time (default now)")
	return func() analysis.Config {
		t := time.Now().UTC()
		if *asOf != "" {
			var err error
			if t, err = time.Parse("2006-01-02", *asOf); err != nil {
				if t, err = time.Parse(time.RFC3339, *asOf); err != nil {
					log.Fatalf("bad -as-of: %v", err)
				}
			}
		}
		return analysis.Config{
			AsOf: t, AbandonMonths: *abandon, MinReleases: *minRel,
			EarlyMonths: 12, DiedYoungMonths: 24, EarlyMinAgeYears: 4, OutDir: *out,
		}
	}
}

func cmdAnalyze(db *sql.DB, args []string) error {
	fs := flag.NewFlagSet("analyze", flag.ExitOnError)
	cfg := analysisFlags(fs)
	fs.Parse(args)
	c := cfg()
	if err := analysis.Run(db, c); err != nil {
		return err
	}
	log.Printf("analyze: wrote %s/report.md", c.OutDir)
	return nil
}

func cmdValidate(ctx context.Context, db *sql.DB, args []string) error {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	n := fs.Int("n", 50, "modules to put on the sheet")
	seed := fs.Int64("seed", 445, "random seed (for reproducibility)")
	abandon := fs.Int("abandon-months", 24, "months without a release that count as abandoned")
	minRel := fs.Int("min-releases", 3, "minimum releases for the study set")
	out := fs.String("out", "validation", "output directory")
	force := fs.Bool("force", false, "replace an existing sheet (it may hold answers)")
	summarize := fs.String("summarize", "", "summarize this filled-in sheet instead of building one")
	fs.Parse(args)
	if *summarize != "" {
		s, err := validate.Summarize(*summarize)
		if err != nil {
			return err
		}
		fmt.Printf("Rows: %d, answered: %d\n", s.Rows, s.Answered)
		fmt.Printf("  A abandoned     %d\n  F finished      %d\n  S still active  %d\n  ? can't tell    %d\n",
			s.Counts[validate.Abandoned], s.Counts[validate.Finished], s.Counts[validate.Active], s.Counts[validate.Unsure])
		for _, bad := range s.Invalid {
			fmt.Printf("  not A/F/S/?, skipped: %s\n", bad)
		}
		if s.Judged > 0 {
			fmt.Printf("\nOf %d modules judged (A, F, or S), %.0f%% were truly abandoned (95%% CI %.0f-%.0f%%).\n",
				s.Judged, 100*s.AbandonedShare, 100*s.Lo, 100*s.Hi)
		}
		if s.GuessChecked > 0 {
			fmt.Printf("The tool's guess matched the reviewer on %d of %d rows where both gave a definite answer.\n",
				s.Agreed, s.GuessChecked)
		}
		return nil
	}
	return validate.Build(ctx, db, validate.Config{
		N: *n, Seed: *seed, AsOf: time.Now().UTC(), AbandonMonths: *abandon,
		MinReleases: *minRel, OutDir: *out, Force: *force,
	})
}

func cmdSaveScores(db *sql.DB, args []string) error {
	fs := flag.NewFlagSet("save-scores", flag.ExitOnError)
	asOf := fs.String("as-of", "", "as-of date YYYY-MM-DD (default today)")
	fs.Parse(args)
	t := time.Now().UTC()
	if *asOf != "" {
		var err error
		if t, err = time.Parse("2006-01-02", *asOf); err != nil {
			return fmt.Errorf("bad -as-of: %v", err)
		}
	}
	n, err := score.SaveAll(db, t)
	if err == nil {
		log.Printf("save-scores: scored %d modules as of %s", n, t.Format("2006-01-02"))
	}
	return err
}

func cmdPilot(ctx context.Context, db *sql.DB, args []string) error {
	fs := flag.NewFlagSet("pilot", flag.ExitOnError)
	n := fs.Int("n", 5000, "modules to study")
	cfg := analysisFlags(fs)
	fs.Parse(args)
	steps := []struct {
		name string
		run  func() error
	}{
		{"crawl", func() error { return index.Sample(ctx, db, 150, 1) }},
		{"select", func() error {
			var have int
			db.QueryRow(`SELECT COUNT(*) FROM modules`).Scan(&have)
			if have >= *n {
				return nil
			}
			_, err := proxy.Select(db, *n-have, 445)
			return err
		}},
		{"fetch", func() error { return proxy.FetchPending(ctx, db, 12, 60, true) }},
		{"map", func() error { return repo.MapPending(ctx, db, 12) }},
		{"check", func() error { return repo.CheckPending(ctx, db, 8) }},
		{"github", func() error {
			err := repo.GitHubPending(ctx, db, 0)
			if errors.Is(err, repo.ErrNoToken) {
				log.Printf("github: skipped (GITHUB_TOKEN not set)")
				return nil
			}
			return err
		}},
		{"analyze", func() error { return analysis.Run(db, cfg()) }},
	}
	for _, s := range steps {
		start := time.Now()
		log.Printf("== %s", s.name)
		if err := s.run(); err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
		log.Printf("== %s done in %s", s.name, time.Since(start).Round(time.Second))
	}
	return nil
}

func cmdScore(ctx context.Context, dbPath string, args []string) error {
	fs := flag.NewFlagSet("score", flag.ExitOnError)
	live := fs.Bool("live", false, "fetch signals from the network instead of the database")
	asJSON := fs.Bool("json", false, "print JSON")
	without := fs.String("without", "", "comma-separated features to ignore: "+strings.Join(score.AllFeatures, ","))
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: godecay score [--live] [--json] [--without f1,f2] module/path ...\n")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if fs.NArg() == 0 {
		fs.Usage()
		os.Exit(2)
	}
	skip := map[string]bool{}
	for _, f := range strings.Split(*without, ",") {
		if f = strings.TrimSpace(f); f != "" {
			skip[f] = true
		}
	}
	var db *sql.DB
	if !*live {
		var err error
		if db, err = store.Open(dbPath); err != nil {
			return err
		}
		defer db.Close()
	}
	var results []score.Result
	for _, path := range fs.Args() {
		var s score.Signals
		var err error
		if *live {
			s, err = score.Live(ctx, path)
		} else {
			s, err = score.FromDB(db, path)
			if errors.Is(err, sql.ErrNoRows) {
				err = fmt.Errorf("%s is not in the database; use --live", path)
			}
		}
		if err != nil {
			return err
		}
		results = append(results, score.Score(s, time.Now().UTC(), skip))
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(results)
	}
	for _, r := range results {
		fmt.Printf("%s\n  score %d/100  (%s)\n", r.Path, r.Score, r.Grade)
		for _, e := range r.Evidence {
			pts := "    "
			if e.Points != 0 {
				pts = fmt.Sprintf("%4d", e.Points)
			}
			fmt.Printf("  %s  %-11s %s\n", pts, e.Feature, e.Detail)
		}
		fmt.Println()
	}
	return nil
}
