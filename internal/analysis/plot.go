package analysis

import (
	"fmt"
	"os"
	"strings"
)

// plotKM draws Kaplan-Meier step curves for a few strata as a standalone SVG.
func plotKM(path string, study []mod) error {
	const (
		W, H                  = 760, 440
		left, right, top, bot = 60, 200, 40, 50
		maxYears              = 7.0
	)
	pw, ph := float64(W-left-right), float64(H-top-bot)
	x := func(years float64) float64 { return left + pw*years/maxYears }
	y := func(s float64) float64 { return top + ph*(1-s) }

	series := []struct {
		name, color string
		dash        string
		keep        func(mod) bool
	}{
		{"All (study set)", "#1f2937", "", func(mod) bool { return true }},
		{"3-5 releases", "#d97706", "", func(m mod) bool { return releaseBucket(m) == "3-5" }},
		{"11+ releases", "#2563eb", "", func(m mod) bool { return m.ReleaseCount > 10 }},
		{"Never reached v1", "#dc2626", "6 4", func(m mod) bool { return m.Major == 0 }},
		{"v1 or later", "#059669", "6 4", func(m mod) bool { return m.Major >= 1 }},
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" font-family="sans-serif" font-size="12">`+"\n", W, H)
	fmt.Fprintf(&b, `<rect width="100%%" height="100%%" fill="white"/>`+"\n")
	fmt.Fprintf(&b, `<text x="%d" y="22" font-size="15" font-weight="bold">Probability a Go module is still being released, by years since first release</text>`+"\n", left)
	for i := 0; i <= 5; i++ {
		s := float64(i) / 5
		fmt.Fprintf(&b, `<line x1="%d" x2="%.1f" y1="%.1f" y2="%.1f" stroke="#e5e7eb"/>`+"\n", left, x(maxYears), y(s), y(s))
		fmt.Fprintf(&b, `<text x="%d" y="%.1f" text-anchor="end" fill="#4b5563">%.0f%%</text>`+"\n", left-6, y(s)+4, s*100)
	}
	for yr := 0; yr <= int(maxYears); yr++ {
		fmt.Fprintf(&b, `<text x="%.1f" y="%d" text-anchor="middle" fill="#4b5563">%d</text>`+"\n", x(float64(yr)), H-bot+18, yr)
	}
	fmt.Fprintf(&b, `<text x="%.1f" y="%d" text-anchor="middle" fill="#374151">Years since first release</text>`+"\n", left+pw/2, H-10)
	fmt.Fprintf(&b, `<line x1="%d" x2="%d" y1="%d" y2="%.1f" stroke="#9ca3af"/>`+"\n", left, left, top, y(0))
	fmt.Fprintf(&b, `<line x1="%d" x2="%.1f" y1="%.1f" y2="%.1f" stroke="#9ca3af"/>`+"\n", left, x(maxYears), y(0), y(0))

	for i, s := range series {
		var sub []mod
		for _, m := range study {
			if s.keep(m) {
				sub = append(sub, m)
			}
		}
		if len(sub) == 0 {
			continue
		}
		curve := kaplanMeier(sub)
		var pts []string
		prev := 1.0
		pts = append(pts, fmt.Sprintf("%.1f,%.1f", x(0), y(1)))
		for _, p := range curve[1:] {
			yrs := p.Days / 365.25
			if yrs > maxYears {
				break
			}
			pts = append(pts, fmt.Sprintf("%.1f,%.1f", x(yrs), y(prev)), fmt.Sprintf("%.1f,%.1f", x(yrs), y(p.Survival)))
			prev = p.Survival
		}
		pts = append(pts, fmt.Sprintf("%.1f,%.1f", x(maxYears), y(prev)))
		width := 2.0
		if i == 0 {
			width = 3
		}
		fmt.Fprintf(&b, `<polyline fill="none" stroke="%s" stroke-width="%.0f" stroke-dasharray="%s" points="%s"/>`+"\n", s.color, width, s.dash, strings.Join(pts, " "))
		ly := top + 10 + i*22
		fmt.Fprintf(&b, `<line x1="%d" x2="%d" y1="%d" y2="%d" stroke="%s" stroke-width="%.0f" stroke-dasharray="%s"/>`+"\n", W-right+15, W-right+40, ly, ly, s.color, width, s.dash)
		fmt.Fprintf(&b, `<text x="%d" y="%d" fill="#111827">%s (n=%d)</text>`+"\n", W-right+46, ly+4, s.name, len(sub))
	}
	fmt.Fprintf(&b, "</svg>\n")
	return os.WriteFile(path, []byte(b.String()), 0o644)
}
