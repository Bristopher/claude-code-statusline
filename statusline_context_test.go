package main

import (
	"strings"
	"testing"
)

func TestContextShowsTheRealLimit(t *testing.T) {
	home := t.TempDir()
	for _, c := range []struct {
		size, tokens int64
		used         float64
		want, not    string
	}{
		{1_000_000, 101_300, 25, "ctx  25% 101k/400k", "soon"},
		{1_000_000, 240_000, 60, "ctx  60% 240k/400k", "soon"},
		{1_000_000, 239_300, 60, "239k/400k", "soon"},
		{1_000_000, 337_000, 84, "ctx  84% 337k/400k", "soon"},
		{1_000_000, 158_500, 53, "/300k", "soon"},
		{1_000_000, 250_000, 25, "ctx  25% 250k/1000k", "soon"},
		{200_000, 100_000, 50, "100k/200k", "soon"},
		{1_000_000, 0, 0, "ctx   0%", "/"},
	} {
		got := autoCompactInfo(home, c.size, c.used, c.tokens)
		if !strings.Contains(got, c.want) || strings.Contains(got, c.not) {
			t.Errorf("%d tokens at %v%%: %q", c.tokens, c.used, got)
		}
	}
}
