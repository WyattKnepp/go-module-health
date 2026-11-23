package analysis

import (
	"fmt"
	"strings"

	"godecay/internal/score"
)

// sensitivity recomputes the headline numbers under other abandonment
// thresholds, to show whether conclusions depend on the 24-month choice.
func sensitivity(b *strings.Builder, study []mod, c Config) {
	fmt.Fprintf(b, "\n## Sensitivity to the abandonment threshold\n\n")
	fmt.Fprintf(b, "Every number above uses a %d-month no-release rule. This table recomputes the headline results under other thresholds. ", c.AbandonMonths)
	fmt.Fprintf(b, "The score's own staleness tiers are fixed and are withheld in the AUC column either way.\n\n")
	fmt.Fprintf(b, "| Threshold | Abandoned | Silent (of abandoned) | Orphaned (of abandoned) | S(1y) | S(5y) | Median lifetime | Score AUC, abandoned |\n|---|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, months := range []int{12, 24, 36, 48} {
		sub := make([]mod, len(study))
		var aband, silent, orph int
		var pos, neg []float64
		for i, m := range study {
			m.Abandoned = abandonedAt(m, c, months)
			sub[i] = m
			v := scoreWithout(m, c, map[string]bool{score.FStaleness: true})
			if !m.Abandoned {
				neg = append(neg, v)
				continue
			}
			pos = append(pos, v)
			aband++
			if !m.Deprecated && !m.Superseded {
				silent++
			}
			if m.Orphaned {
				orph++
			}
		}
		curve := kaplanMeier(sub)
		med := "not reached"
		if d, ok := medianDays(curve); ok {
			med = fmt.Sprintf("%.1f years", d/365.25)
		}
		mark := ""
		if months == c.AbandonMonths {
			mark = " (main)"
		}
		fmt.Fprintf(b, "| %d months%s | %s | %s | %s | %.2f | %.2f | %s | %.3f |\n", months, mark,
			pct(aband, len(study)), pct(silent, aband), pct(orph, aband),
			survivalAt(curve, 365.25), survivalAt(curve, 5*365.25), med, auc(pos, neg))
	}
	fmt.Fprintf(b, "\nA shorter threshold calls more modules abandoned and shortens the measured lifetime, as it must. The question is whether the qualitative findings move: whether abandonment stays mostly silent and whether the score's separation stays weak.\n\n")
}

// githubSection reports what the GitHub API adds: archived repositories,
// and pushes that happened without a release.
func githubSection(b *strings.Builder, study []mod, c Config) (checked, onGitHub int) {
	var gh []mod
	for _, m := range study {
		if m.Host != "github.com" {
			continue
		}
		onGitHub++
		if m.GHStatus == "ok" {
			gh = append(gh, m)
		}
	}
	checked = len(gh)
	if checked == 0 {
		return checked, onGitHub
	}
	fmt.Fprintf(b, "\n## GitHub repository status\n\n")
	fmt.Fprintf(b, "From the GitHub REST API, for %d of the %d study-set modules hosted on GitHub (%s; the rest were not found by the API, errored, or have not been looked up).\n\n",
		checked, onGitHub, pct(checked, onGitHub))

	recent := c.AsOf.Add(-c.months(12))
	var arch, archAband, archActive, archSilent, aband, abandPushed, abandArch int
	for _, m := range gh {
		if m.GHArchived {
			arch++
			if m.Abandoned {
				archAband++
			} else {
				archActive++
			}
			if !m.Deprecated {
				archSilent++
			}
		}
		if m.Abandoned {
			aband++
			if m.GHArchived {
				abandArch++
			}
			if m.GHPushedAt.After(recent) {
				abandPushed++
			}
		}
	}
	fmt.Fprintf(b, "| Measure | Count | Share |\n|---|---:|---:|\n")
	fmt.Fprintf(b, "| Repository archived (read-only) | %d | %s of checked |\n", arch, pct(arch, checked))
	fmt.Fprintf(b, "| ...archived but go.mod not marked deprecated | %d | %s of archived |\n", archSilent, pct(archSilent, arch))
	fmt.Fprintf(b, "| ...archived and abandoned (no release in %d months) | %d | %s of archived |\n", c.AbandonMonths, archAband, pct(archAband, arch))
	fmt.Fprintf(b, "| ...archived but released within %d months | %d | %s of archived |\n", c.AbandonMonths, archActive, pct(archActive, arch))
	fmt.Fprintf(b, "| Abandoned modules whose repository is archived | %d | %s of abandoned |\n", abandArch, pct(abandArch, aband))
	fmt.Fprintf(b, "| Abandoned modules whose repository was pushed in the last 12 months | %d | %s of abandoned |\n\n", abandPushed, pct(abandPushed, aband))
	fmt.Fprintf(b, "Archiving is the strongest public \"this is over\" signal GitHub offers, and the table shows how rarely it reaches the Go toolchain: an archived repository whose go.mod lacks a `// Deprecated:` comment gives `go get` and `go list -u` users no warning at all. ")
	fmt.Fprintf(b, "The last row bounds the abandoned-vs-finished problem from the other side: those repositories still receive pushes, just not tagged releases, so a no-release rule overstates abandonment for them. A push can also be automated (for example, a dependency bot), so this share is an upper bound on how many are still actively maintained.\n\n")

	fmt.Fprintf(b, "**Archived rate by first-release year**\n\n| Year | Modules checked | Archived | Abandoned |\n|---|---:|---:|---:|\n")
	g, keys := group(gh, func(m mod) string { return m.FirstTime.Format("2006") })
	for _, k := range keys {
		var a, ab int
		for _, m := range g[k] {
			if m.GHArchived {
				a++
			}
			if m.Abandoned {
				ab++
			}
		}
		fmt.Fprintf(b, "| %s | %d | %s | %s |\n", k, len(g[k]), pct(a, len(g[k])), pct(ab, len(g[k])))
	}
	fmt.Fprintf(b, "\n")
	return checked, onGitHub
}
