# godecay: Measuring Abandonment and Decay in the Go Module Ecosystem

COSC 445 final project. `godecay` collects data on Go modules from the public
module index and proxy, maps each module to its source repository, checks
whether that repository still exists, analyzes how modules decay, and scores
the health of any module with the evidence behind the score.

## Quick start

```sh
go build -o godecay ./cmd/godecay

# Score any module straight from the network (no database needed)
./godecay score --live github.com/golang/protobuf go.uber.org/zap

# Run the whole pilot pipeline, then read reports/report.md
# (5,000 modules took about 15 minutes; 20,000 took about 30)
./godecay pilot -n 5000
```

Requires Go 1.25+ and `git` on the PATH. Set `GITHUB_TOKEN` (a token with no
scopes is enough) to also collect GitHub archived status and last-push dates.

## Pipeline

Every stage reads from and writes to one SQLite file (`godecay.db`) and is
resumable: rerunning a stage only does work that is not done yet.

| Stage | Command | Source | What it does |
|---|---|---|---|
| Discover | `crawl` | index.golang.org | Reads the feed of every module version since April 2019. Default: 150 evenly spaced pages (300k entries). `--full` reads everything, saving a cursor after each page. |
| Sample | `select -n N` | database | Picks N module paths at random (fixed seed, reproducible). |
| Retrieve | `fetch` | proxy.golang.org | Version list, commit time of each tagged version, latest `go.mod` (deprecation and retract directives), and whether a `/vN+1` successor exists. |
| Clean | `map` | proxy Origin, `?go-get=1` | Maps module path to repository (see below). |
| Verify | `check` | `git ls-remote` | Checks that each distinct repository still exists. No token, any host. |
| Enrich | `github` | GitHub REST API | Archived flag and last push date. Optional, needs `GITHUB_TOKEN`, waits out rate limits. |
| Analyze | `analyze` | database | Writes `reports/report.md`, `km_curves.csv`, `km_curves.svg`, `roc_curves.csv`, `roc_curves.svg`, `score_contributions.svg`, `rates_by_year.csv`. The report covers decay rates, GitHub archived status, Kaplan-Meier survival, sensitivity to the abandonment threshold, early-warning signals, and scorer evaluation. |

### Path-to-repository mapping

Tried in order:

1. **Proxy Origin.** Newer proxy `.info` responses record the exact VCS URL and subdirectory the proxy fetched. This is the most reliable source.
2. **Known hosts.** `github.com/owner/repo/...`, `bitbucket.org`, `gitlab.com` (nested groups are ambiguous and get flagged), `golang.org/x/NAME` to `go.googlesource.com/NAME`, and gopkg.in's documented rewrite rules. Monorepo subdirectories and `/vN` suffixes are separated out.
3. **Vanity paths.** Fetch `https://<path>?go-get=1` and parse the `go-import` meta tag, like the `go` command does. If the server no longer answers, the module is marked `vanity_dead`, which is itself a decay signal.

## The health score

The score starts at 100 and loses points for each signal. Every deduction is reported as evidence.

| Signal | Deduction |
|---|---|
| go.mod `// Deprecated:` | -60 |
| Latest version retracted / earlier versions retracted | -40 / -5 |
| Repository gone / host unreachable / vanity path dead / GitHub archived | -50 / -40 / -40 / -40 |
| No release (or push) in 12 / 24 / 48+ months | -10 / -25 / -35 |
| Newer major version path exists | -20 |
| No tags / only prereleases / 1-2 releases | -15 / -10 / -5 |
| Never reached v1 | -5 |

Grades: healthy (75+), watch (50-74), risky (25-49), decayed (under 25). The
weights were set by hand before any results were seen. `analyze` evaluates
the score by withholding the signal that defines each label (for example,
scoring without the deprecation signal and then measuring how well the score
separates deprecated modules from the rest, as AUC).

```sh
./godecay score github.com/some/module              # from the database
./godecay score --live --json example.com/mod       # from the network, as JSON
./godecay score --live --without staleness,repo x/y # ablation
./godecay save-scores                               # store every module's score in the scores table
```

`save-scores` rescores every fetched module and replaces the `scores` table.
That table has the score, the grade, the as-of date, one column of points per
feature, and the evidence as JSON. `-as-of YYYY-MM-DD` sets the date that
staleness is measured against.

## Layout

```
cmd/godecay/        CLI
internal/store/     SQLite schema
internal/fetch/     HTTP with retry/backoff
internal/index/     index.golang.org crawler (sample and full modes)
internal/proxy/     proxy.golang.org fetcher, sampling
internal/repo/      path-to-repo mapping, git ls-remote check, GitHub API
internal/score/     health score
internal/analysis/  rates, Kaplan-Meier survival, early signals, evaluation, SVG plots,
                    sensitivity checks
project_writeup/    pitch and notes
```

`go test ./...` runs offline tests for path mapping, AUC, Kaplan-Meier, ROC, and scoring.
