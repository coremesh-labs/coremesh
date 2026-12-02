package main

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/coremesh-labs/coremesh/pkg/sdk"
	"github.com/coremesh-labs/coremesh/pkg/sdk/metamodel"
)

// kindHost: Kontaktarten, deren Code nur innerhalb einer Gruppe eindeutig ist.
type kindHost struct{ mdHost }

func (h kindHost) Handle(ctx context.Context, req sdk.Request) (sdk.Response, error) {
	if req.Object != "ContactKind" || req.Action != "list" {
		return h.mdHost.Handle(ctx, req)
	}
	q, _ := req.Payload.(map[string]any)["query"].(map[string]any)
	items := []any{}
	for _, r := range []map[string]any{{"id": "1", "grp": "A", "code": "5", "description": "Fünf A"},
		{"id": "2", "grp": "B", "code": "5", "description": "Fünf B"}, {"id": "3", "grp": "B", "code": "6", "description": "Sechs B"}} {
		if (q["grp"] == nil || q["grp"] == r["grp"]) && (q["code"] == nil || q["code"] == r["code"]) {
			items = append(items, r)
		}
	}
	return sdk.Response{Payload: map[string]any{"items": items}}, nil
}

// TestLookupTextUsesFilters (0.71.1): Verweistext aus derselben Gruppe wie der Datensatz.
func TestLookupTextUsesFilters(t *testing.T) {
	s, fh := newMDServer(t)
	s.host = kindHost{mdHost{fh}}
	f := []metamodel.FieldDefinition{{Key: "kind", Type: metamodel.TypeText, Lookup: &metamodel.Lookup{Object: "ContactKind", ValueField: "code",
		LabelFields: []string{"description"}, Filters: map[string]string{"grp": "grp", "active": "=1"}}}}
	recs := []record{{"grp": "A", "kind": "5"}, {"grp": "B", "kind": "5"}, {"grp": "X", "kind": "6"}, {"grp": "X", "kind": "5"}}
	s.fillLookupLabels(httptest.NewRequest("GET", "/", nil), f, recs...)
	for i, want := range []string{"Fünf A", "Fünf B", "Sechs B", ""} {
		if got := labelsOf(recs[i])["kind"]; got != want {
			t.Errorf("Datensatz %d: %q statt %q", i, got, want)
		}
	}
}
