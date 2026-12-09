package crud

import (
	"context"
	"slices"
	"testing"
)

func TestSearchRankOrderAndQuery(t *testing.T) {
	e, _, system := contracts(t)
	var seen []string
	e.SearchRank = func(_ context.Context, q string) ([]any, error) {
		if q == "nichts" {
			return nil, nil
		}
		return []any{"c3", "c1"}, nil
	}
	e.Decorate = func(ctx context.Context, rec Record) error {
		seen = append(seen, SearchQuery(ctx))
		return nil
	}
	resp, err := e.List(system, map[string]any{"query": map[string]any{"q": "umlauf"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(t, resp); !slices.Equal(got, []string{"c3", "c1"}) {
		t.Fatalf("Rangfolge: %v", got)
	}
	if !slices.Equal(seen, []string{"umlauf", "umlauf"}) {
		t.Fatalf("SearchQuery in Decorate: %v", seen)
	}
	// Filter gelten weiter.
	e.Filters = []string{"company_code"}
	resp, _ = e.List(system, map[string]any{"query": map[string]any{"q": "umlauf", "company_code": "2000"}})
	if got := ids(t, resp); !slices.Equal(got, []string{"c3"}) {
		t.Fatalf("mit Filter: %v", got)
	}
	resp, _ = e.List(system, map[string]any{"query": map[string]any{"q": "nichts"}})
	if got := ids(t, resp); len(got) != 0 {
		t.Fatalf("ohne Treffer: %v", got)
	}
	// Ohne q: normale Reihenfolge, kein Suchbegriff.
	seen = nil
	resp, _ = e.List(system, map[string]any{})
	if got := ids(t, resp); !slices.Equal(got, []string{"c1", "c2", "c3"}) || seen[0] != "" {
		t.Fatalf("ohne q: %v %v", got, seen)
	}
	if !e.Definition().Search {
		t.Fatal("Definition.Search")
	}
}
