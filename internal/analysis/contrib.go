package analysis

import (
	"fmt"
	"os"
	"strings"

	"godecay/internal/score"
)

// plotContributions draws, for each 10-point score range, the average share
// of a module's total deduction that each feature accounts for, as a
// standalone SVG of stacked bars. Modules with no deductions are left out,
// since they have nothing to divide up.
func plotContributions(path string, ms []mod, c Config) error {
	features := []struct {
		key, name, color string
	}{
		{score.FDeprecation, "Deprecated", "#7fd1c3"},
		{score.FRetraction, "Retracted", "#b3a7d6"},
		{score.FRepo, "Repo gone, unreachable, or archived", "#7fb0d6"},
		{score.FStaleness, "No release or push in 12+ months", "#b5dd6b"},
		{score.FSuccessor, "Superseded (/vN+1 exists)", "#d4d4d4"},
		{score.FReleases, "No tags or few releases", "#cdeccd"},
		{score.FMajor, "Never reached v1", "#ffe66d"},
	}
	const bins = 10
	var share [bins][]float64
	var count [bins]int
	for i := range share {
		share[i] = make([]float64, len(features))
	}
	for _, m := range ms {
		r := score.Score(m.Signals, c.AsOf, nil)
		pts := map[string]float64{}
		total := 0.0
		for _, e := range r.Evidence {
			if e.Points < 0 {
				pts[e.Feature] -= float64(e.Points)
				total -= float64(e.Points)
			}
		}
		if total == 0 {
			continue
		}
		bin := 0
		if r.Score > 10 {
			bin = min((r.Score-1)/10, bins-1)
		}
		count[bin]++
		for j, f := range features {
			share[bin][j] += pts[f.key] / total
		}
	}

	const (
		W, H                  = 900, 460
		left, right, top, bot = 60, 290, 50, 70
	)
	pw, ph := float64(W-left-right), float64(H-top-bot)
	slot := pw / bins
	y := func(f float64) float64 { return top + ph*(1-f) }

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" font-family="sans-serif" font-size="12">`+"\n", W, H)
	fmt.Fprintf(&b, `<rect width="100%%" height="100%%" fill="white"/>`+"\n")
	fmt.Fprintf(&b, `<text x="%d" y="24" font-size="15" font-weight="bold">Share of each module's deductions, by health score range</text>`+"\n", left)
	for i := 0; i <= 5; i++ {
		f := float64(i) / 5
		fmt.Fprintf(&b, `<line x1="%d" x2="%.1f" y1="%.1f" y2="%.1f" stroke="#e5e7eb"/>`+"\n", left, left+pw, y(f), y(f))
		fmt.Fprintf(&b, `<text x="%d" y="%.1f" text-anchor="end" fill="#4b5563">%.0f%%</text>`+"\n", left-6, y(f)+4, f*100)
	}
	for i := 0; i < bins; i++ {
		x0 := left + slot*float64(i) + slot*0.15
		bw := slot * 0.7
		label := fmt.Sprintf("%d-%d", i*10+1, i*10+10)
		if i == 0 {
			label = "0-10"
		}
		cx := x0 + bw/2
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" fill="#374151">%s</text>`+"\n", cx, y(0)+16, label)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" fill="#6b7280" font-size="10">n=%d</text>`+"\n", cx, y(0)+30, count[i])
		if count[i] == 0 {
			continue
		}
		acc := 0.0
		for j, f := range features {
			v := share[i][j] / float64(count[i])
			if v <= 0 {
				continue
			}
			fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s"/>`+"\n", x0, y(acc+v), bw, ph*v, f.color)
			acc += v
		}
	}
	fmt.Fprintf(&b, `<text x="%.1f" y="%d" text-anchor="middle" fill="#374151">Health score range</text>`+"\n", left+pw/2, H-14)
	fmt.Fprintf(&b, `<text x="16" y="%.1f" text-anchor="middle" fill="#374151" transform="rotate(-90 16 %.1f)">Average share of deductions</text>`+"\n", y(0.5), y(0.5))
	lx := float64(W - right + 24)
	for j, f := range features {
		ly := float64(top + 10 + j*24)
		fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="14" height="14" fill="%s"/>`+"\n", lx, ly-11, f.color)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" fill="#111827">%s</text>`+"\n", lx+20, ly, f.name)
	}
	fmt.Fprintf(&b, "</svg>\n")
	return os.WriteFile(path, []byte(b.String()), 0o644)
}
