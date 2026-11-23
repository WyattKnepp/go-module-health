package analysis

import (
	"math"
	"testing"

	"godecay/internal/score"
)

func TestAUC(t *testing.T) {
	// Every negative outranks every positive.
	if got := auc([]float64{1, 2}, []float64{3, 4}); got != 1 {
		t.Errorf("perfect separation: got %v", got)
	}
	// Reversed.
	if got := auc([]float64{3, 4}, []float64{1, 2}); got != 0 {
		t.Errorf("reversed: got %v", got)
	}
	// All tied: no information.
	if got := auc([]float64{5, 5}, []float64{5, 5, 5}); got != 0.5 {
		t.Errorf("ties: got %v", got)
	}
	// Hand-computed: pairs (neg>pos) for pos={1,3}, neg={2,4}: (2>1),(4>1),(4>3) = 3 of 4.
	if got := auc([]float64{1, 3}, []float64{2, 4}); math.Abs(got-0.75) > 1e-12 {
		t.Errorf("mixed: got %v", got)
	}
}

func TestKaplanMeier(t *testing.T) {
	// Textbook example: events at 1, 3; censored at 2, 4.
	// S(1) = 3/4; at t=3, 2 at risk, 1 event -> 3/4 * 1/2 = 3/8.
	ms := []mod{
		{SpanDays: 1, Abandoned: true},
		{SpanDays: 2, Abandoned: false},
		{SpanDays: 3, Abandoned: true},
		{SpanDays: 4, Abandoned: false},
	}
	c := kaplanMeier(ms)
	if s := survivalAt(c, 1); math.Abs(s-0.75) > 1e-12 {
		t.Errorf("S(1) = %v, want 0.75", s)
	}
	if s := survivalAt(c, 3.5); math.Abs(s-0.375) > 1e-12 {
		t.Errorf("S(3.5) = %v, want 0.375", s)
	}
	if d, ok := medianDays(c); !ok || d != 3 {
		t.Errorf("median = %v,%v want 3,true", d, ok)
	}
}

func TestScoreWithheldFeature(t *testing.T) {
	s := score.Signals{OnProxy: true, Deprecated: true, ReleaseCount: 5, TaggedCount: 5, Major: 1}
	full := score.Score(s, s.LatestTime, nil)
	without := score.Score(s, s.LatestTime, map[string]bool{score.FDeprecation: true})
	if full.Score != 40 || without.Score != 100 {
		t.Errorf("full=%d without=%d, want 40 and 100", full.Score, without.Score)
	}
}

func TestROCAreaMatchesAUC(t *testing.T) {
	pos := []float64{1, 2, 2, 3, 5}
	neg := []float64{2, 3, 4, 4, 6, 7}
	pts := rocPoints(pos, neg)
	area := 0.0
	for i := 1; i < len(pts); i++ {
		area += (pts[i][0] - pts[i-1][0]) * (pts[i][1] + pts[i-1][1]) / 2
	}
	if math.Abs(area-auc(pos, neg)) > 1e-9 {
		t.Fatalf("ROC area %.4f, auc %.4f", area, auc(pos, neg))
	}
}
