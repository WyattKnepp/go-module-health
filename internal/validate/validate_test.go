package validate

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFindPhrase(t *testing.T) {
	q, strong := findPhrase("# Foo\n\nThis project is   NO LONGER MAINTAINED. Use bar instead.")
	if !strong || q == "" {
		t.Errorf("strong phrase: got %q, %v", q, strong)
	}
	q, strong = findPhrase("The Old() option is deprecated; use New().")
	if strong || q == "" {
		t.Errorf("bare deprecated: got %q, %v", q, strong)
	}
	if q, _ := findPhrase("A fast JSON library."); q != "" {
		t.Errorf("no phrase: got %q", q)
	}
}

func TestGuess(t *testing.T) {
	asOf := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	old := asOf.AddDate(-3, 0, 0)
	tests := []struct {
		c    Clues
		want string
	}{
		{Clues{Archived: true, PushedAt: asOf}, Abandoned},
		{Clues{ReadmeStrong: true, ReadmeQuote: "x"}, Abandoned},
		{Clues{RecentUnanswered: 3, RecentIssues: 4, PushedAt: old}, Abandoned},
		{Clues{PushedAt: asOf.AddDate(0, -2, 0), OpenCount: 9}, Active},
		{Clues{PushedAt: old, ReadmeQuote: "deprecated"}, Unsure},
		{Clues{PushedAt: old, OpenCount: 1}, Finished},
		{Clues{PushedAt: old, OpenCount: 12}, Unsure},
	}
	for i, tt := range tests {
		if got, _ := Guess(tt.c, asOf); got != tt.want {
			t.Errorf("case %d: got %s, want %s", i, got, tt.want)
		}
	}
}

func TestSummarize(t *testing.T) {
	sheet := "row,tool_guess,YOUR_ANSWER\n1,A,a\n2,F,A\n3,?,F\n4,S,S\n5,A,\n6,A,x\n7,A,?\n"
	p := filepath.Join(t.TempDir(), "s.csv")
	os.WriteFile(p, []byte(sheet), 0o644)
	s, err := Summarize(p)
	if err != nil {
		t.Fatal(err)
	}
	if s.Rows != 7 || s.Answered != 5 || s.Judged != 4 || len(s.Invalid) != 1 {
		t.Errorf("counts: %+v", s)
	}
	if s.AbandonedShare != 0.5 || s.GuessChecked != 3 || s.Agreed != 2 {
		t.Errorf("share/agreement: %+v", s)
	}
}
