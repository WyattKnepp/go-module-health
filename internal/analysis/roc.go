package analysis

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// rocCurve is one set of scores for an ROC plot. As with auc, higher values
// mean healthier, and pos holds the labeled (decayed) modules.
type rocCurve struct {
	name, color string
	dash        string
	pos, neg    []float64
}

// rocPoints sweeps the threshold from the lowest score up, flagging every
// module at or below it as decayed, and returns (false positive rate, true
// positive rate) pairs. Tied scores move diagonally, matching auc's average
// ranks, so the area under these points equals auc(pos, neg).
func rocPoints(pos, neg []float64) [][2]float64 {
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
	np, nn := float64(len(pos)), float64(len(neg))
	out := [][2]float64{{0, 0}}
	tp, fp := 0, 0
	for i := 0; i < len(all); {
		j := i
		for j < len(all) && all[j].v == all[i].v {
			if all[j].pos {
				tp++
			} else {
				fp++
			}
			j++
		}
		out = append(out, [2]float64{float64(fp) / nn, float64(tp) / np})
		i = j
	}
	return out
}

// thin drops points closer than eps to the last kept one, keeping the ends,
// so curves over thousands of modules stay small in the SVG.
func thin(pts [][2]float64, eps float64) [][2]float64 {
	if len(pts) < 3 {
		return pts
	}
	out := [][2]float64{pts[0]}
	for _, p := range pts[1 : len(pts)-1] {
		l := out[len(out)-1]
		if p[0]-l[0] >= eps || p[1]-l[1] >= eps {
			out = append(out, p)
		}
	}
	return append(out, pts[len(pts)-1])
}

// writeROCCSV writes every curve's full point list as curve,fpr,tpr rows.
func writeROCCSV(path string, curves []rocCurve) error {
	var b strings.Builder
	b.WriteString("curve,auc,fpr,tpr\n")
	for _, c := range curves {
		a := auc(c.pos, c.neg)
		for _, p := range rocPoints(c.pos, c.neg) {
			fmt.Fprintf(&b, "%q,%.3f,%.5f,%.5f\n", c.name, a, p[0], p[1])
		}
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// plotROC draws the hand-set score's ROC curves as a standalone SVG.
func plotROC(path string, curves []rocCurve) error {
	const (
		side              = 360
		left, top, legTop = 70, 60, 465
		W                 = left + side + 40
		H                 = legTop + 30 + 22*4
	)
	x := func(f float64) float64 { return float64(left) + side*f }
	y := func(t float64) float64 { return float64(top) + side*(1-t) }
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" font-family="sans-serif" font-size="12">`+"\n", W, H)
	fmt.Fprintf(&b, `<rect width="100%%" height="100%%" fill="white"/>`+"\n")
	fmt.Fprintf(&b, `<text x="%d" y="26" font-size="16" font-weight="bold">ROC curves for the health score</text>`+"\n", left)
	fmt.Fprintf(&b, `<text x="%d" y="%d" font-size="13" font-weight="bold" fill="#111827">Hand-set score, label's own signal withheld</text>`+"\n", left, top-10)
	for i := 0; i <= 5; i++ {
		f := float64(i) / 5
		fmt.Fprintf(&b, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" stroke="#e5e7eb"/>`+"\n", x(0), x(1), y(f), y(f))
		fmt.Fprintf(&b, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" stroke="#e5e7eb"/>`+"\n", x(f), x(f), y(0), y(1))
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" fill="#4b5563">%.1f</text>`+"\n", x(0)-6, y(f)+4, f)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" fill="#4b5563">%.1f</text>`+"\n", x(f), y(0)+16, f)
	}
	fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%d" height="%d" fill="none" stroke="#9ca3af"/>`+"\n", x(0), y(1), side, side)
	fmt.Fprintf(&b, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" stroke="#9ca3af" stroke-dasharray="3 3"/>`+"\n", x(0), x(1), y(0), y(1))
	fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" fill="#6b7280" transform="rotate(-45 %.1f %.1f)">chance (AUC 0.5)</text>`+"\n", x(0.62), y(0.6), x(0.62), y(0.6))
	fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" fill="#374151">False positive rate (healthy modules flagged)</text>`+"\n", x(0.5), y(0)+34)
	fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" fill="#374151" transform="rotate(-90 %.1f %.1f)">True positive rate (decayed modules caught)</text>`+"\n", float64(left)-42, y(0.5), float64(left)-42, y(0.5))

	for row, c := range curves {
		var pts []string
		for _, q := range thin(rocPoints(c.pos, c.neg), 0.003) {
			pts = append(pts, fmt.Sprintf("%.1f,%.1f", x(q[0]), y(q[1])))
		}
		fmt.Fprintf(&b, `<polyline fill="none" stroke="%s" stroke-width="2.5" stroke-dasharray="%s" points="%s"/>`+"\n", c.color, c.dash, strings.Join(pts, " "))
		ly := float64(legTop + 16 + row*22)
		fmt.Fprintf(&b, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" stroke="%s" stroke-width="2.5" stroke-dasharray="%s"/>`+"\n", x(0), x(0)+26, ly, ly, c.color, c.dash)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" fill="#111827">%s: AUC %.2f (n=%d labeled)</text>`+"\n", x(0)+32, ly+4, c.name, auc(c.pos, c.neg), len(c.pos))
	}
	fmt.Fprintf(&b, "</svg>\n")
	return os.WriteFile(path, []byte(b.String()), 0o644)
}
