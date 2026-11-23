// Package analysis computes the study's findings from the database and
// writes them as a Markdown report plus CSV files for plotting.
package analysis

import (
	"database/sql"
	"encoding/csv"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"godecay/internal/score"
)

// Config holds the operational definitions, so the report can state them
// and they can be varied for sensitivity checks.
type Config struct {
	AsOf             time.Time
	AbandonMonths    int // no release for this long = abandoned
	MinReleases      int // study set: modules with at least this many releases
	EarlyMonths      int // early-signal window after first release
	DiedYoungMonths  int // early-signal outcome: last release within this span
	EarlyMinAgeYears int // early-signal cohort: first release at least this old
	OutDir           string
}

// mod is one module with the fields the analysis needs.
type mod struct {
	score.Signals
	Host       string
	MapMethod  string
	Subdir     string // module lives in a subdirectory of its repository
	Abandoned  bool
	Orphaned   bool
	Superseded bool
	SpanDays   float64 // last release - first release
}

func (c Config) months(n int) time.Duration {
	return time.Duration(float64(n) * 30.44 * 24 * float64(time.Hour))
}

func load(db *sql.DB, c Config) ([]mod, error) {
	sigs, err := score.LoadAll(db, `WHERE proxy_status = 'ok'`)
	if err != nil {
		return nil, err
	}
	extra := map[string][3]string{}
	rows, err := db.Query(`SELECT path, COALESCE(repo_host,''), COALESCE(map_method,''), COALESCE(repo_subdir,'') FROM modules WHERE proxy_status = 'ok'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p, h, m, sd string
		if err := rows.Scan(&p, &h, &m, &sd); err != nil {
			rows.Close()
			return nil, err
		}
		extra[p] = [3]string{h, m, sd}
	}
	rows.Close()
	out := make([]mod, 0, len(sigs))
	for _, s := range sigs {
		e := extra[s.Path]
		m := mod{Signals: s, Host: e[0], MapMethod: e[1], Subdir: e[2]}
		m.Abandoned = abandonedAt(m, c, c.AbandonMonths)
		m.Orphaned = s.RepoStatus == "not_found" || s.RepoStatus == "host_unreachable" || s.MapStatus == "vanity_dead"
		m.Superseded = s.SuccessorPath != ""
		if !s.FirstTime.IsZero() && !s.LatestTime.IsZero() {
			m.SpanDays = s.LatestTime.Sub(s.FirstTime).Hours() / 24
		}
		out = append(out, m)
	}
	return out, nil
}

// abandonedAt reports whether m has had no release in the given number of
// months before the as-of date.
func abandonedAt(m mod, c Config, months int) bool {
	return !m.LatestTime.IsZero() && m.LatestTime.Before(c.AsOf.Add(-c.months(months)))
}

// validTime rejects placeholder commit times. Git predates 2005, but some
// repositories were imported from older VCSes with real old dates; anything
// before 1990 is a placeholder.
func validTime(t time.Time) bool { return t.Year() >= 1990 }

// Run produces report.md and CSVs in c.OutDir.
func Run(db *sql.DB, c Config) error {
	if err := os.MkdirAll(c.OutDir, 0o755); err != nil {
		return err
	}
	all, err := load(db, c)
	if err != nil {
		return err
	}
	var study []mod
	badTimes := 0
	for _, m := range all {
		if m.ReleaseCount < c.MinReleases {
			continue
		}
		if !validTime(m.FirstTime) || !validTime(m.LatestTime) {
			badTimes++
			continue
		}
		study = append(study, m)
	}

	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }

	w("# Go Module Decay: Pilot Results\n\n")
	w("Generated %s. As-of date for all age calculations: **%s**.\n\n", time.Now().UTC().Format("2006-01-02 15:04 MST"), c.AsOf.Format("2006-01-02"))
	w("## Definitions\n\n")
	w("- **Study set**: modules that resolve on proxy.golang.org and have at least %d non-prerelease tagged versions (%d modules; %d more were excluded for placeholder commit times before 1990).\n", c.MinReleases, len(study), badTimes)
	w("- **Abandoned**: no tagged version with a commit time in the %d months before the as-of date. A finished, stable module also meets this definition (see Limitations).\n", c.AbandonMonths)
	w("- **Deprecated**: the latest version's go.mod has a `// Deprecated:` module comment.\n")
	w("- **Retracted**: go.mod has at least one `retract` directive; *latest retracted* means the highest release is itself withdrawn.\n")
	w("- **Orphaned**: the source repository no longer answers `git ls-remote` (deleted, renamed without redirect, or private), its host is unreachable, or the vanity import path no longer resolves.\n")
	w("- **Superseded**: a newer major-version path (`/vN+1`) has been published.\n")
	w("- **Maintained lifetime**: time from first to last tagged version.\n\n")

	if err := funnel(db, &b); err != nil {
		return err
	}

	w("## Decay rates (study set)\n\n")
	rateTable(&b, "Overall", study, func(m mod) string { return "all" }, nil)
	rateTable(&b, "By first-release year", study, func(m mod) string { return m.FirstTime.Format("2006") }, nil)
	rateTable(&b, "By number of releases", study, releaseBucket, []string{"3-5", "6-10", "11-25", "26+"})
	rateTable(&b, "By major version of latest release", study, majorBucket, []string{"v0", "v1", "v2+"})
	rateTable(&b, "By source host", study, hostBucket, nil)
	silentAbandonment(&b, study)
	if err := writeRatesCSV(filepath.Join(c.OutDir, "rates_by_year.csv"), study); err != nil {
		return err
	}
	ghChecked, ghTotal := githubSection(&b, study, c)

	if err := survival(&b, study, c); err != nil {
		return err
	}
	sensitivity(&b, study, c)
	if err := earlySignals(db, &b, study, c); err != nil {
		return err
	}
	var rocs []rocCurve
	evaluate(&b, all, study, c, &rocs)
	if err := plotContributions(filepath.Join(c.OutDir, "score_contributions.svg"), all, c); err != nil {
		return err
	}
	if err := plotROC(filepath.Join(c.OutDir, "roc_curves.svg"), rocs); err != nil {
		return err
	}
	if err := writeROCCSV(filepath.Join(c.OutDir, "roc_curves.csv"), rocs); err != nil {
		return err
	}

	w("## Limitations\n\n")
	w("- **Sampling.** The pilot samples index pages spread evenly over time, then samples module paths uniformly from what those pages contained. Modules active at the sampled moments are more likely to appear, so this is not a uniform sample of all modules. `godecay crawl --full` removes this bias.\n")
	w("- **Abandoned vs. finished.** A small, correct library that needs no changes looks abandoned under a no-release rule. Rates should be read as an upper bound on true abandonment.\n")
	w("- **Commit time, not publish time.** Version times come from the proxy's `.info`, which reports the commit time of the tagged revision.\n")
	w("- **Private vs. deleted.** `git ls-remote` without credentials cannot tell a deleted GitHub repository from a private one. Either way, the public can no longer get new source.\n")
	w("- **GitLab nested groups.** When the proxy did not record an Origin, GitLab paths are assumed to be `gitlab.com/group/repo`; deeper paths are flagged.\n")
	w("- **Mirror domains.** Some modules are published under third-party GitHub mirror domains, and their recorded Origin points at the mirror. When the mirror misbehaves, these modules come out as `error` in the existence check rather than being resolved to the real repository.\n")
	switch {
	case ghChecked == 0:
		w("- **No GitHub archived status in this run.** Without `GITHUB_TOKEN`, archived-but-present repositories (for example `github.com/pkg/errors`) count as existing. Running `godecay github` with a token adds this signal.\n")
	case ghChecked < ghTotal*95/100:
		w("- **Partial GitHub data.** Archived status and last push are known for %d of %d GitHub-hosted study-set modules (%s). The rest count as not archived. Rerun `godecay github` to finish.\n", ghChecked, ghTotal, pct(ghChecked, ghTotal))
	default:
		w("- **GitHub only.** Archived status and last push come from the GitHub API (%s of GitHub-hosted study-set modules). Other hosts have no equivalent signal here, so archived-but-present repositories elsewhere still count as existing.\n", pct(ghChecked, ghTotal))
	}
	w("- **Hand-set weights.** The score's weights were chosen before looking at results, not fitted, so the evaluation is not overfit. They may also be suboptimal.\n")

	return os.WriteFile(filepath.Join(c.OutDir, "report.md"), []byte(b.String()), 0o644)
}

func funnel(db *sql.DB, b *strings.Builder) error {
	q := func(sql string) int {
		var n int
		db.QueryRow(sql).Scan(&n)
		return n
	}
	fmt.Fprintf(b, "## Data funnel\n\n")
	fmt.Fprintf(b, "| Stage | Count |\n|---|---:|\n")
	fmt.Fprintf(b, "| Distinct module paths seen in sampled index pages | %d |\n", q(`SELECT COUNT(*) FROM index_seen`))
	fmt.Fprintf(b, "| Index entries (module versions) read | %d |\n", q(`SELECT COALESCE(SUM(versions_seen),0) FROM index_seen`))
	fmt.Fprintf(b, "| Modules sampled for study | %d |\n", q(`SELECT COUNT(*) FROM modules`))
	fmt.Fprintf(b, "| ...resolve on proxy | %d |\n", q(`SELECT COUNT(*) FROM modules WHERE proxy_status='ok'`))
	fmt.Fprintf(b, "| ...no longer resolve on proxy (404/410) | %d |\n", q(`SELECT COUNT(*) FROM modules WHERE proxy_status='not_found'`))
	fmt.Fprintf(b, "| ...fetch errors | %d |\n", q(`SELECT COUNT(*) FROM modules WHERE proxy_status='error'`))
	fmt.Fprintf(b, "| ...with no tagged versions (pseudo-versions only) | %d |\n", q(`SELECT COUNT(*) FROM modules WHERE proxy_status='ok' AND tagged_count=0`))
	fmt.Fprintf(b, "| Tagged versions with commit times stored | %d |\n\n", q(`SELECT COUNT(*) FROM versions`))

	fmt.Fprintf(b, "**Path-to-repository mapping** (modules resolving on proxy):\n\n| Method | Outcome | Count |\n|---|---|---:|\n")
	rows, err := db.Query(`SELECT COALESCE(map_method,'-'), COALESCE(map_status,'-'), COUNT(*) FROM modules
		WHERE proxy_status='ok' GROUP BY 1,2 ORDER BY 3 DESC`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var m, s string
		var n int
		rows.Scan(&m, &s, &n)
		fmt.Fprintf(b, "| %s | %s | %d |\n", m, s, n)
	}
	rows.Close()

	fmt.Fprintf(b, "\n**Repository existence check** (distinct repositories):\n\n| Status | Repositories |\n|---|---:|\n")
	rows, err = db.Query(`SELECT COALESCE(repo_status,'-'), COUNT(DISTINCT COALESCE(repo_url, path)) FROM modules
		WHERE proxy_status='ok' GROUP BY 1 ORDER BY 2 DESC`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var s string
		var n int
		rows.Scan(&s, &n)
		fmt.Fprintf(b, "| %s | %d |\n", s, n)
	}
	rows.Close()
	fmt.Fprintf(b, "\n")
	return nil
}

func releaseBucket(m mod) string {
	switch {
	case m.ReleaseCount <= 5:
		return "3-5"
	case m.ReleaseCount <= 10:
		return "6-10"
	case m.ReleaseCount <= 25:
		return "11-25"
	}
	return "26+"
}

func majorBucket(m mod) string {
	switch {
	case m.Major == 0:
		return "v0"
	case m.Major == 1:
		return "v1"
	}
	return "v2+"
}

func hostBucket(m mod) string {
	switch m.Host {
	case "github.com", "gitlab.com", "go.googlesource.com", "bitbucket.org":
		return m.Host
	case "":
		return "(unmapped)"
	}
	return "other/self-hosted"
}

func pct(n, d int) string {
	if d == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(d))
}

type counts struct{ n, abandoned, deprecated, retracted, latestRetracted, orphaned, superseded int }

func tally(ms []mod) counts {
	var c counts
	for _, m := range ms {
		c.n++
		if m.Abandoned {
			c.abandoned++
		}
		if m.Deprecated {
			c.deprecated++
		}
		if m.RetractCount > 0 {
			c.retracted++
		}
		if m.LatestRetracted {
			c.latestRetracted++
		}
		if m.Orphaned {
			c.orphaned++
		}
		if m.Superseded {
			c.superseded++
		}
	}
	return c
}

func group(ms []mod, key func(mod) string) (map[string][]mod, []string) {
	g := map[string][]mod{}
	for _, m := range ms {
		k := key(m)
		g[k] = append(g[k], m)
	}
	keys := make([]string, 0, len(g))
	for k := range g {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return g, keys
}

func rateTable(b *strings.Builder, title string, ms []mod, key func(mod) string, order []string) {
	g, keys := group(ms, key)
	if order != nil {
		keys = order
	}
	fmt.Fprintf(b, "**%s**\n\n| Group | Modules | Abandoned | Deprecated | Any retract | Latest retracted | Orphaned | Superseded |\n|---|---:|---:|---:|---:|---:|---:|---:|\n", title)
	for _, k := range keys {
		c := tally(g[k])
		if c.n == 0 {
			continue
		}
		fmt.Fprintf(b, "| %s | %d | %s | %s | %s | %s | %s | %s |\n", k, c.n,
			pct(c.abandoned, c.n), pct(c.deprecated, c.n), pct(c.retracted, c.n),
			pct(c.latestRetracted, c.n), pct(c.orphaned, c.n), pct(c.superseded, c.n))
	}
	fmt.Fprintf(b, "\n")
}

func writeRatesCSV(path string, ms []mod) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	cw := csv.NewWriter(f)
	cw.Write([]string{"first_release_year", "modules", "abandoned", "deprecated", "any_retract", "orphaned", "superseded"})
	g, keys := group(ms, func(m mod) string { return m.FirstTime.Format("2006") })
	for _, k := range keys {
		c := tally(g[k])
		cw.Write([]string{k, fmt.Sprint(c.n), fmt.Sprint(c.abandoned), fmt.Sprint(c.deprecated),
			fmt.Sprint(c.retracted), fmt.Sprint(c.orphaned), fmt.Sprint(c.superseded)})
	}
	cw.Flush()
	return cw.Error()
}

// kmPoint is one step of a Kaplan-Meier curve.
type kmPoint struct {
	Days     float64
	Survival float64
	AtRisk   int
}

// kaplanMeier estimates S(t) = P(maintained lifetime > t). Abandoned
// modules contribute an event at their span; still-active modules are
// censored at their span so far (we know only that their lifetime is at
// least that long).
func kaplanMeier(ms []mod) []kmPoint {
	type obs struct {
		t     float64
		event bool
	}
	obsv := make([]obs, 0, len(ms))
	for _, m := range ms {
		obsv = append(obsv, obs{m.SpanDays, m.Abandoned})
	}
	sort.Slice(obsv, func(i, j int) bool { return obsv[i].t < obsv[j].t })
	s := 1.0
	atRisk := len(obsv)
	curve := []kmPoint{{0, 1, atRisk}}
	for i := 0; i < len(obsv); {
		t := obsv[i].t
		events, removed := 0, 0
		for i < len(obsv) && obsv[i].t == t {
			if obsv[i].event {
				events++
			}
			removed++
			i++
		}
		if events > 0 {
			s *= 1 - float64(events)/float64(atRisk)
			curve = append(curve, kmPoint{t, s, atRisk})
		}
		atRisk -= removed
	}
	return curve
}

func survivalAt(curve []kmPoint, days float64) float64 {
	s := 1.0
	for _, p := range curve {
		if p.Days > days {
			break
		}
		s = p.Survival
	}
	return s
}

func medianDays(curve []kmPoint) (float64, bool) {
	for _, p := range curve {
		if p.Survival <= 0.5 {
			return p.Days, true
		}
	}
	return 0, false
}

func survival(b *strings.Builder, study []mod, c Config) error {
	fmt.Fprintf(b, "## Survival of maintenance (Kaplan-Meier)\n\n")
	fmt.Fprintf(b, "S(t) is the estimated probability that a module is still being released *t* years after its first release. ")
	fmt.Fprintf(b, "Modules still active (released within %d months) are treated as censored, not abandoned.\n\n", c.AbandonMonths)
	fmt.Fprintf(b, "| Group | Modules | Abandoned | S(1y) | S(2y) | S(3y) | S(5y) | Median lifetime |\n|---|---:|---:|---:|---:|---:|---:|---:|\n")

	f, err := os.Create(filepath.Join(c.OutDir, "km_curves.csv"))
	if err != nil {
		return err
	}
	defer f.Close()
	cw := csv.NewWriter(f)
	cw.Write([]string{"group", "years", "survival", "at_risk"})

	strata := []struct {
		name string
		keep func(mod) bool
	}{
		{"all", func(mod) bool { return true }},
		{"3-5 releases", func(m mod) bool { return releaseBucket(m) == "3-5" }},
		{"6-10 releases", func(m mod) bool { return releaseBucket(m) == "6-10" }},
		{"11+ releases", func(m mod) bool { return m.ReleaseCount > 10 }},
		{"v0 (never reached v1)", func(m mod) bool { return m.Major == 0 }},
		{"v1+", func(m mod) bool { return m.Major >= 1 }},
	}
	for _, st := range strata {
		var sub []mod
		ev := 0
		for _, m := range study {
			if st.keep(m) {
				sub = append(sub, m)
				if m.Abandoned {
					ev++
				}
			}
		}
		if len(sub) == 0 {
			continue
		}
		curve := kaplanMeier(sub)
		med := "not reached"
		if d, ok := medianDays(curve); ok {
			med = fmt.Sprintf("%.1f years", d/365.25)
		}
		fmt.Fprintf(b, "| %s | %d | %d | %.2f | %.2f | %.2f | %.2f | %s |\n", st.name, len(sub), ev,
			survivalAt(curve, 365.25), survivalAt(curve, 2*365.25), survivalAt(curve, 3*365.25), survivalAt(curve, 5*365.25), med)
		for _, p := range curve {
			cw.Write([]string{st.name, fmt.Sprintf("%.4f", p.Days/365.25), fmt.Sprintf("%.5f", p.Survival), fmt.Sprint(p.AtRisk)})
		}
	}
	fmt.Fprintf(b, "\nFull curves: `km_curves.csv`. Plot: `km_curves.svg`.\n\n")
	fmt.Fprintf(b, "**Caution on the release-count strata.** Release count is measured over a module's whole life, so a long-lived module has had more time to make releases. These rows describe modules; they are not a prediction. The next section tests prediction using only each module's first year.\n\n")
	cw.Flush()
	if err := cw.Error(); err != nil {
		return err
	}
	return plotKM(filepath.Join(c.OutDir, "km_curves.svg"), study)
}

// earlyFeat is what a module's first EarlyMonths of versions show.
type earlyFeat struct {
	releases, prereleases int
	reachedV1             bool
	lastDays              float64 // days from first release to last release in the window
}

// earlyCohort returns the modules in ms first released at least
// EarlyMinAgeYears before the as-of date, so every one has been observable
// for longer than DiedYoungMonths.
func earlyCohort(ms []mod, c Config) []mod {
	cutoff := c.AsOf.AddDate(-c.EarlyMinAgeYears, 0, 0)
	var out []mod
	for _, m := range ms {
		if validTime(m.FirstTime) && validTime(m.LatestTime) && m.FirstTime.Before(cutoff) {
			out = append(out, m)
		}
	}
	return out
}

// earlyFeatures computes earlyFeat for each module in ms from the versions
// table, ignoring any version tagged after the early window.
func earlyFeatures(db *sql.DB, ms []mod, c Config) (map[string]*earlyFeat, error) {
	features := map[string]*earlyFeat{}
	first := map[string]time.Time{}
	for _, m := range ms {
		features[m.Path] = &earlyFeat{}
		first[m.Path] = m.FirstTime
	}
	rows, err := db.Query(`SELECT path, version, time, prerelease FROM versions WHERE time IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p, v, t string
		var pre bool
		if err := rows.Scan(&p, &v, &t, &pre); err != nil {
			return nil, err
		}
		f := features[p]
		if f == nil {
			continue
		}
		vt, _ := time.Parse(time.RFC3339, t)
		if vt.After(first[p].Add(c.months(c.EarlyMonths))) {
			continue
		}
		if pre {
			f.prereleases++
			continue
		}
		f.releases++
		if semver.Major(v) != "v0" {
			f.reachedV1 = true
		}
		if d := vt.Sub(first[p]).Hours() / 24; d > f.lastDays {
			f.lastDays = d
		}
	}
	return features, rows.Err()
}

// diedYoung reports whether m's last release came within DiedYoungMonths
// of its first.
func diedYoung(m mod, c Config) bool {
	return m.LatestTime.Before(m.FirstTime.Add(c.months(c.DiedYoungMonths)))
}

// earlySignals asks: using only a module's first EarlyMonths, can we tell
// whether it will die young (last release within DiedYoungMonths)?
func earlySignals(db *sql.DB, b *strings.Builder, study []mod, c Config) error {
	cohort := earlyCohort(study, c)
	features, err := earlyFeatures(db, cohort, c)
	if err != nil {
		return err
	}
	diedYoung := func(m mod) bool { return diedYoung(m, c) }
	nDied := 0
	for _, m := range cohort {
		if diedYoung(m) {
			nDied++
		}
	}
	fmt.Fprintf(b, "\n## Early warning signals\n\n")
	fmt.Fprintf(b, "Cohort: study-set modules first released at least %d years before the as-of date (%d modules). ", c.EarlyMinAgeYears, len(cohort))
	fmt.Fprintf(b, "Outcome: **died young**, meaning the last release came within %d months of the first (%s of the cohort). ", c.DiedYoungMonths, pct(nDied, len(cohort)))
	fmt.Fprintf(b, "Features use only versions released in the first %d months.\n\n", c.EarlyMonths)
	fmt.Fprintf(b, "**Selection caveat.** The study set requires at least %d releases in total. A module with 0-1 releases in its first year can only be in the study set if it released again later, which lowers its measured died-young rate. Read the lowest bucket with that in mind.\n\n", c.MinReleases)

	type bucketed struct {
		name   string
		bucket func(mod) string
		order  []string
		value  func(mod) float64 // higher = expected healthier, for AUC
	}
	fs := []bucketed{
		{"Releases in first year", func(m mod) string {
			switch n := features[m.Path].releases; {
			case n <= 1:
				return "0-1"
			case n <= 3:
				return "2-3"
			case n <= 6:
				return "4-6"
			}
			return "7+"
		}, []string{"0-1", "2-3", "4-6", "7+"}, func(m mod) float64 { return float64(features[m.Path].releases) }},
		{"Reached v1 in first year", func(m mod) string {
			if features[m.Path].reachedV1 {
				return "yes"
			}
			return "no"
		}, []string{"no", "yes"}, func(m mod) float64 {
			if features[m.Path].reachedV1 {
				return 1
			}
			return 0
		}},
		{"Used prerelease tags in first year", func(m mod) string {
			if features[m.Path].prereleases > 0 {
				return "yes"
			}
			return "no"
		}, []string{"no", "yes"}, func(m mod) float64 { return float64(features[m.Path].prereleases) }},
		{"Months from first release to last release within year 1", func(m mod) string {
			switch d := features[m.Path].lastDays / 30.44; {
			case d < 3:
				return "0-3"
			case d < 6:
				return "3-6"
			case d < 9:
				return "6-9"
			}
			return "9-12"
		}, []string{"0-3", "3-6", "6-9", "9-12"}, func(m mod) float64 { return features[m.Path].lastDays }},
		{"Source host", hostBucket, nil, nil},
	}
	for _, f := range fs {
		g, keys := group(cohort, f.bucket)
		if f.order != nil {
			keys = f.order
		}
		fmt.Fprintf(b, "**%s**", f.name)
		if f.value != nil {
			var pos, neg []float64
			for _, m := range cohort {
				if diedYoung(m) {
					pos = append(pos, f.value(m))
				} else {
					neg = append(neg, f.value(m))
				}
			}
			auc, lo, hi := aucCI(pos, neg)
			fmt.Fprintf(b, " (AUC %.3f, 95%% CI %.3f-%.3f)", auc, lo, hi)
		}
		fmt.Fprintf(b, "\n\n| Group | Modules | Died young |\n|---|---:|---:|\n")
		for _, k := range keys {
			n, d := 0, 0
			for _, m := range g[k] {
				n++
				if diedYoung(m) {
					d++
				}
			}
			if n > 0 {
				fmt.Fprintf(b, "| %s | %d | %s |\n", k, n, pct(d, n))
			}
		}
		fmt.Fprintf(b, "\n")
	}
	fmt.Fprintf(b, "AUC here is the probability that a randomly chosen surviving module has a higher feature value than a randomly chosen module that died young; 0.5 means the signal carries no information.\n\n")
	return nil
}

// auc computes P(neg > pos) + 0.5 P(tie): the probability that a random
// negative (healthy) case outranks a random positive (decayed) case.
func auc(pos, neg []float64) float64 {
	if len(pos) == 0 || len(neg) == 0 {
		return math.NaN()
	}
	type pt struct {
		v   float64
		pos bool
	}
	all := make([]pt, 0, len(pos)+len(neg))
	for _, v := range pos {
		all = append(all, pt{v, true})
	}
	for _, v := range neg {
		all = append(all, pt{v, false})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].v < all[j].v })
	// Rank-sum (Mann-Whitney U) with average ranks for ties.
	rankSumNeg := 0.0
	for i := 0; i < len(all); {
		j := i
		for j < len(all) && all[j].v == all[i].v {
			j++
		}
		avg := float64(i+j+1) / 2 // ranks are 1-based
		for k := i; k < j; k++ {
			if !all[k].pos {
				rankSumNeg += avg
			}
		}
		i = j
	}
	nn, np := float64(len(neg)), float64(len(pos))
	u := rankSumNeg - nn*(nn+1)/2
	return u / (nn * np)
}

// aucCI returns the AUC with a 95% percentile bootstrap interval.
func aucCI(pos, neg []float64) (est, lo, hi float64) {
	est = auc(pos, neg)
	if math.IsNaN(est) {
		return est, est, est
	}
	r := rand.New(rand.NewSource(1))
	const reps = 1000
	vals := make([]float64, 0, reps)
	p2 := make([]float64, len(pos))
	n2 := make([]float64, len(neg))
	for i := 0; i < reps; i++ {
		for j := range p2 {
			p2[j] = pos[r.Intn(len(pos))]
		}
		for j := range n2 {
			n2[j] = neg[r.Intn(len(neg))]
		}
		vals = append(vals, auc(p2, n2))
	}
	sort.Float64s(vals)
	return est, vals[reps*25/1000], vals[reps*975/1000]
}

// silentAbandonment asks how often abandoned modules tell their users so,
// through any formal signal a Go tool would surface.
func silentAbandonment(b *strings.Builder, study []mod) {
	var aband, dep, sup, orph, anyFormal int
	for _, m := range study {
		if !m.Abandoned {
			continue
		}
		aband++
		formal := false
		if m.Deprecated {
			dep++
			formal = true
		}
		if m.Superseded {
			sup++
			formal = true
		}
		if m.Orphaned {
			orph++
		}
		if formal {
			anyFormal++
		}
	}
	fmt.Fprintf(b, "**Silent vs. announced abandonment** (abandoned modules in the study set)\n\n| Of %d abandoned modules | Count | Share |\n|---|---:|---:|\n", aband)
	fmt.Fprintf(b, "| marked deprecated in go.mod | %d | %s |\n", dep, pct(dep, aband))
	fmt.Fprintf(b, "| superseded by a published /vN+1 path | %d | %s |\n", sup, pct(sup, aband))
	fmt.Fprintf(b, "| either of the above (announced) | %d | %s |\n", anyFormal, pct(anyFormal, aband))
	fmt.Fprintf(b, "| **no announcement at all (silent)** | %d | %s |\n", aband-anyFormal, pct(aband-anyFormal, aband))
	fmt.Fprintf(b, "| source repository also gone | %d | %s |\n\n", orph, pct(orph, aband))
}

// evaluate checks whether the health score separates modules with a known
// bad label from the rest, with the label's own signal switched off so the
// score cannot simply read the answer. It also adds the plotted labels'
// scores to rocs.
func evaluate(b *strings.Builder, all, study []mod, c Config, rocs *[]rocCurve) {
	fmt.Fprintf(b, "\n## Scorer evaluation\n\n")
	fmt.Fprintf(b, "For each label, the score is recomputed **without the signal that defines the label** (otherwise separation would be trivial), and AUC measures how often a random unlabeled module scores higher than a random labeled one.\n\n")
	fmt.Fprintf(b, "| Label | Signals withheld | Population | Labeled | AUC (95%% CI) | Mean score, labeled | Mean score, others |\n|---|---|---|---:|---:|---:|---:|\n")

	labels := []struct {
		name  string
		is    func(mod) bool
		skip  []string
		pop   string
		group []mod
		plot  *rocCurve // ROC legend and style, or nil to leave it off the chart
	}{
		{"Deprecated", func(m mod) bool { return m.Deprecated }, []string{score.FDeprecation}, "all on proxy", all, nil},
		{"Deprecated", func(m mod) bool { return m.Deprecated }, []string{score.FDeprecation}, "study set", study,
			&rocCurve{name: "Deprecated (study set)", color: "#7c3aed"}},
		{"Latest version retracted", func(m mod) bool { return m.LatestRetracted }, []string{score.FRetraction}, "all on proxy", all,
			&rocCurve{name: "Latest version retracted", color: "#6b7280", dash: "6 4"}},
		{"Orphaned (repo gone)", func(m mod) bool { return m.Orphaned }, []string{score.FRepo}, "all on proxy", all, nil},
		{"Orphaned (repo gone)", func(m mod) bool { return m.Orphaned }, []string{score.FRepo}, "study set", study,
			&rocCurve{name: "Orphaned (study set)", color: "#dc2626"}},
		{"Abandoned", func(m mod) bool { return m.Abandoned }, []string{score.FStaleness}, "study set", study,
			&rocCurve{name: "Abandoned (study set)", color: "#2563eb"}},
	}
	for _, l := range labels {
		skip := map[string]bool{}
		for _, s := range l.skip {
			skip[s] = true
		}
		var pos, neg []float64
		for _, m := range l.group {
			v := scoreWithout(m, c, skip)
			if l.is(m) {
				pos = append(pos, v)
			} else {
				neg = append(neg, v)
			}
		}
		if len(pos) < 5 {
			fmt.Fprintf(b, "| %s | %s | %s | %d | too few labeled | - | - |\n", l.name, strings.Join(l.skip, ", "), l.pop, len(pos))
			continue
		}
		if l.plot != nil {
			r := *l.plot
			r.pos, r.neg = pos, neg
			*rocs = append(*rocs, r)
		}
		a, lo, hi := aucCI(pos, neg)
		fmt.Fprintf(b, "| %s | %s | %s | %d | %.3f (%.3f-%.3f) | %.1f | %.1f |\n", l.name, strings.Join(l.skip, ", "), l.pop, len(pos), a, lo, hi, mean(pos), mean(neg))
	}

	fmt.Fprintf(b, "\n**Grade distribution, full score** (study set)\n\n| Grade | Modules | Share |\n|---|---:|---:|\n")
	gc := map[string]int{}
	for _, m := range study {
		gc[score.Score(m.Signals, c.AsOf, nil).Grade]++
	}
	for _, g := range []string{"healthy", "watch", "risky", "decayed"} {
		fmt.Fprintf(b, "| %s | %d | %s |\n", g, gc[g], pct(gc[g], len(study)))
	}
	fmt.Fprintf(b, "\n")

	fmt.Fprintf(b, "**Examples of deprecation notices found** (up to 10)\n\n")
	n := 0
	for _, m := range all {
		if m.Deprecated && n < 10 {
			msg := strings.ReplaceAll(m.DeprecationMsg, "|", "\\|")
			if len(msg) > 140 {
				msg = msg[:140] + "..."
			}
			fmt.Fprintf(b, "- `%s`: %s\n", m.Path, msg)
			n++
		}
	}
	fmt.Fprintf(b, "\n")
}

// scoreWithout scores m with the features in skip switched off. Withholding
// the repository feature also hides every GitHub field: a GitHub push date
// exists only when the repository does, so the staleness check would
// otherwise reveal which repositories are gone.
func scoreWithout(m mod, c Config, skip map[string]bool) float64 {
	s := m.Signals
	if skip[score.FRepo] {
		s.GHStatus, s.GHArchived, s.GHPushedAt = "", false, time.Time{}
	}
	return float64(score.Score(s, c.AsOf, skip).Score)
}

func mean(v []float64) float64 {
	s := 0.0
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}
