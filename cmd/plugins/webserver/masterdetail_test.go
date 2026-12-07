package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coremesh-labs/coremesh/pkg/sdk"
	"github.com/coremesh-labs/coremesh/pkg/sdk/docservice"
	"github.com/coremesh-labs/coremesh/pkg/sdk/metamodel"
	"github.com/coremesh-labs/coremesh/pkg/sdk/textservice"
)

// mdHost ergänzt fakeHost um ein Master-Detail-Szenario im Modul crm:
// Customer (Abschnitte, Relation "contacts") → CustomerContact (Lookup auf
// ContactKind, Lookup auf Address mit Bearbeiten-Link) und Address.
// mdNoAddressLabel: CustomerContact.list liefert keinen Text zur Adresse (WebServer holt ihn).
var mdNoAddressLabel bool

func contactLabels() map[string]any {
	if mdNoAddressLabel {
		return map[string]any{"kind_code": "E-Mail"}
	}
	return map[string]any{"kind_code": "E-Mail", "address_id": "Zürich"}
}

type mdHost struct {
	*fakeHost
}

var actions = []metamodel.ActionConfig{
	{Name: "list", Kind: metamodel.KindList, Label: "Übersicht"},
	{Name: "get", Kind: metamodel.KindItem, Label: "Anzeigen"},
	{Name: "create", Kind: metamodel.KindCreate, Label: "Neu"},
	{Name: "update", Kind: metamodel.KindUpdate, Label: "Bearbeiten"},
}

var mdDefs = map[string]metamodel.ObjectDefinition{
	"Customer": {Name: "Customer", Title: "Kunde", TitleField: "name", Actions: actions,
		Fields: []metamodel.FieldDefinition{
			{Key: "id", Label: "ID", Type: metamodel.TypeText},
			{Key: "name", Label: "Name", Type: metamodel.TypeText, Listable: true, Editable: true},
			{Key: "note", Label: "Notiz", Type: metamodel.TypeTextarea, Editable: true},
		},
		Sections: []metamodel.SectionDefinition{
			{Key: "base", Title: "Stammdaten", Fields: []string{"name"}},
			{Key: "contacts", Title: "Kontakte", Relation: &metamodel.Relation{Object: "CustomerContact", ForeignKey: "customer_id",
				Columns: []string{"kind_code", "address_id", "value"}}},
			{Key: "archive", Title: "Archiv", Collapsed: true, Fields: []string{"note"}},
		}},
	// Typ A: Zeitscheibe – „Beenden …“ mit Datumsdialog.
	"CustomerContact": {Name: "CustomerContact", Title: "Kontakt",
		Actions:   append(slices.Clone(actions), metamodel.ActionConfig{Name: "expire", Kind: metamodel.KindExpire, Label: "Beenden …"}),
		Lifecycle: metamodel.Lifecycle{Type: metamodel.LifecycleTimeSlice, ValidFrom: "valid_from", ValidTo: "valid_to"},
		Fields: []metamodel.FieldDefinition{
			{Key: "valid_from", Label: "Gültig ab", Type: metamodel.TypeDate},
			{Key: "valid_to", Label: "Gültig bis", Type: metamodel.TypeDate},
			{Key: "customer_id", Label: "Kunde", Type: metamodel.TypeText, Editable: true},
			{Key: "kind_code", Label: "Art", Type: metamodel.TypeText, Listable: true, Editable: true,
				Lookup: &metamodel.Lookup{Object: "ContactKind", ValueField: "code", LabelFields: []string{"description"}}},
			{Key: "address_id", Label: "Adresse", Type: metamodel.TypeText, Listable: true, Editable: true,
				Lookup: &metamodel.Lookup{Object: "Address", ValueField: "id", LabelFields: []string{"city"}}},
			{Key: "value", Label: "Wert", Type: metamodel.TypeText, Listable: true, Editable: true},
		}},
	"ContactKind": {Name: "ContactKind", Title: "Kontaktarten", Actions: actions[:1],
		Fields: []metamodel.FieldDefinition{
			{Key: "code", Label: "Code", Type: metamodel.TypeText, Listable: true},
			{Key: "description", Label: "Beschreibung", Type: metamodel.TypeText, Listable: true},
		}},
	// Typ C: weder Zeitscheibe noch Status-Flag – kein Ende möglich.
	"Address": {Name: "Address", Title: "Adressen", Actions: actions,
		Fields: []metamodel.FieldDefinition{{Key: "city", Label: "Ort", Type: metamodel.TypeText, Listable: true, Editable: true}}},
}

func (h mdHost) Handle(ctx context.Context, req sdk.Request) (sdk.Response, error) {
	p, _ := req.Payload.(map[string]any)
	switch req.Object + "." + req.Action {
	case "Catalog.GetDefinition":
		if d, ok := mdDefs[p["object"].(string)]; ok {
			h.fakeHost.record(ctx, req)
			return sdk.Response{Payload: map[string]any{"definition": d, "available": true, "ui_module": "crm"}}, nil
		}
	case "Catalog.GetModule":
		objs := []any{}
		for _, o := range []string{"Customer", "CustomerContact", "ContactKind", "Address"} {
			objs = append(objs, map[string]any{"object": o, "title": mdDefs[o].Title, "available": true})
		}
		return sdk.Response{Payload: map[string]any{"name": "crm", "title": "CRM", "available": true, "objects": objs}}, nil
	case "Catalog.ListActions":
		return sdk.Response{Payload: map[string]any{"actions": []any{
			map[string]any{"action": "get"}, map[string]any{"action": "getAggregate"}}}}, nil
	case "Documents.list", "Documents.attach", "Documents.detach":
		h.fakeHost.record(ctx, req)
		if req.Action == "attach" {
			var in docservice.AttachRequest
			_ = sdk.Decode(req.Payload, &in)
			if in.Document.Title == "" {
				return sdk.Response{}, fmt.Errorf("%w: Titel und Ablage sind Pflicht", sdk.ErrInvalidArgument)
			}
			return sdk.Response{Payload: in.Document}, nil
		}
		if req.Action == "detach" {
			return sdk.Response{Payload: map[string]any{"removed": true}}, nil
		}
		return sdk.Response{Payload: docservice.ListResponse{CanEdit: true, Types: []docservice.DocType{{Code: "AGB", Name: "AGB"}},
			Items: []docservice.Document{{ID: "d1", DocType: "AGB", DocTypeName: "AGB", Title: "AGB 2026", DocDate: "2026-01-02",
				Location: "https://dms.example/1", ValidFrom: "2026-01-01"},
				{ID: "d2", DocType: "AGB", DocTypeName: "AGB", Title: "Bescheid", Location: "3.0.1:VV:Grundsteuer.pdf", Link: "/file/DmsDocument/d2"}}}}, nil
	case "Texts.list", "Texts.save", "Texts.remove":
		h.fakeHost.record(ctx, req)
		if req.Action == "save" {
			var in textservice.Text
			_ = sdk.Decode(req.Payload, &in)
			if in.Content == "" {
				return sdk.Response{}, fmt.Errorf("%w: Text ist leer", sdk.ErrInvalidArgument)
			}
			return sdk.Response{Payload: in}, nil
		}
		if req.Action == "remove" {
			return sdk.Response{Payload: map[string]any{"removed": true}}, nil
		}
		return sdk.Response{Payload: textservice.ListResponse{CanEdit: true,
			Categories: []textservice.Category{{Code: "NOTE", Name: "Anmerkung", Cardinality: "MULTIPLE"}, {Code: "DESC", Name: "Beschreibung", Cardinality: "SINGLE", Mandatory: true}},
			Languages:  []textservice.Language{{Code: "de", Name: "Deutsch"}, {Code: "en", Name: "Englisch"}},
			Missing:    []textservice.Category{{Code: "DESC", Name: "Beschreibung", Mandatory: true}},
			Items:      []textservice.Text{{ID: "t1", Category: "NOTE", CategoryName: "Anmerkung", Position: 1, Language: "en", Content: "Key with the caretaker", ValidTo: "2026-12-31"}}}}, nil
	case "Customer.step", "Customer.back":
		h.fakeHost.mu.Lock()
		err := h.fakeHost.fail[req.Object+"."+req.Action]
		h.fakeHost.mu.Unlock()
		h.fakeHost.record(ctx, req)
		if err != nil {
			return sdk.Response{}, err
		}
		return sdk.Response{Payload: map[string]any{"message": "weiter"}}, nil
	case "Customer.content":
		h.fakeHost.record(ctx, req)
		switch p["id"] {
		case "c1":
			return sdk.Response{Payload: metamodel.Content{Content: base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 x")),
				ContentType: "application/pdf", FileName: "11.1:VV:Vertrag.pdf"}}, nil
		case "html":
			return sdk.Response{Payload: metamodel.Content{Content: base64.StdEncoding.EncodeToString([]byte("<script>alert(1)</script>")),
				ContentType: "text/html", FileName: "x.html"}}, nil
		case "page":
			return sdk.Response{Payload: metamodel.Content{Content: base64.StdEncoding.EncodeToString([]byte("<p>Mail</p>")),
				ContentType: "text/html", FileName: "x.html", Page: true}}, nil
		}
		return sdk.Response{}, fmt.Errorf("%w: Dokument", sdk.ErrNotFound)
	case "Customer.get":
		rec := map[string]any{"id": "c1", "name": "Muster AG", "note": "geheim"}
		if lockedCustomer.Load() {
			rec["_locked"] = true
		}
		if m, ok := customerMarkers.Load().(map[string]any); ok {
			for k, v := range m {
				rec[k] = v
			}
			if _, hide := m["_hidden_fields"]; hide {
				delete(rec, "note") // wie crud: ohne Leserecht fehlt das Feld
			}
		}
		return sdk.Response{Payload: rec}, nil
	case "CustomerContact.list":
		h.fakeHost.record(ctx, req)
		return sdk.Response{Payload: map[string]any{"items": []any{map[string]any{
			"id": "k1", "customer_id": "c1", "kind_code": "MAIL", "address_id": "a1", "value": "info@muster.ch",
			"_labels": contactLabels()}}}}, nil
	case "CustomerContact.formState":
		h.fakeHost.record(ctx, req)
		var in metamodel.FormStateRequest
		_ = sdk.Decode(req.Payload, &in)
		st := metamodel.FormState{Fields: map[string]metamodel.FieldState{}}
		if in.Mode == "action" && in.Action == "pick" && in.ID == "kx" {
			v := "Muster AG"
			st.Extra = []metamodel.FieldDefinition{{Key: "x_name", Label: "Name", Type: metamodel.TypeText, Required: true, Group: "Partner"},
				{Key: "x_kind", Label: "Art", Type: metamodel.TypeSelect, Group: "Partner", Options: []metamodel.Option{{Value: "P", Label: "Person"}}},
				{Key: "x_contact", Label: "Kontaktart", Type: metamodel.TypeText, Group: "Partner",
					Lookup: &metamodel.Lookup{Object: "ContactKind", ValueField: "code", LabelFields: []string{"description"}}}}
			st.Fields["x_name"] = metamodel.FieldState{Value: &v}
			return sdk.Response{Payload: st}, nil
		}
		if in.Mode == "action" && in.Action == "pick" && in.ID == "kb" {
			yes := true
			st.Fields["choice"] = metamodel.FieldState{Options: []metamodel.Option{{Value: "A", Label: "Alpha"}}, Required: &yes}
			st.Buttons = []metamodel.FormButton{{Value: "SELECTED", Label: "Übernehmen", Primary: true},
				{Value: "SKIPPED", Label: "Überspringen", NoValidate: true, Confirm: "Wirklich?"}}
			return sdk.Response{Payload: st}, nil
		}
		if in.Mode == "action" && in.Action == "pick" {
			no := false
			opts := []metamodel.Option{{Value: "A", Label: "Alpha"}, {Value: "B", Label: "Beta"}}
			if in.Values["search"] == "be" {
				opts = opts[1:]
			}
			st.Fields["choice"] = metamodel.FieldState{Options: opts}
			st.Fields["value"] = metamodel.FieldState{Visible: &no}
			st.Message = "Welches Objekt?"
			st.Links = []metamodel.FormLink{{Label: "Vertrag anlegen", URL: "/new/Contract"}, {Label: "böse", URL: "javascript:alert(1)"}}
		}
		if in.Mode == "action" && in.Action == "remind" {
			v := "2026-10-08"
			st.Fields["value"] = metamodel.FieldState{Value: &v}
			st.Message = "Letzte Erinnerung: 01.10.2026"
		}
		if in.Values["kind_code"] == "TEL" {
			no, yes, v := false, true, "+41 "
			st.Fields["address_id"] = metamodel.FieldState{Visible: &no}
			st.Fields["value"] = metamodel.FieldState{Required: &yes}
			if in.Values["value"] == "" {
				st.Fields["value"] = metamodel.FieldState{Required: &yes, Value: &v}
			}
			st.Message = "Telefon: ohne Adresse"
		}
		return sdk.Response{Payload: st}, nil
	case "Meter.list":
		h.fakeHost.record(ctx, req)
		return sdk.Response{Payload: map[string]any{"items": []any{map[string]any{"id": "m1", "customer_id": "c1", "number": "4711", "kind": "HKV"}}}}, nil
	case "Address.list":
		h.fakeHost.record(ctx, req)
		return sdk.Response{Payload: map[string]any{"items": []any{map[string]any{"id": "a1", "city": "Zürich"}}}}, nil
	case "Account.Display":
		if byObject, ok := displayRulesForTest.Load().(map[string]any); ok && byObject[fmt.Sprint(p["object"])] != nil {
			return sdk.Response{Payload: map[string]any{"rules": byObject[fmt.Sprint(p["object"])]}}, nil
		}
		return sdk.Response{Payload: map[string]any{"rules": []any{}}}, nil
	case "Customer.update":
		h.fakeHost.record(ctx, req)
		return sdk.Response{Payload: map[string]any{"id": "c1"}}, nil
	case "Customer.lock":
		h.fakeHost.record(ctx, req)
		return sdk.Response{Payload: map[string]any{"message": "gesperrt"}}, nil
	case "Address.get":
		return sdk.Response{Payload: map[string]any{"id": "a1", "city": "Zürich"}}, nil
	case "CustomerContact.expire":
		h.fakeHost.record(ctx, req)
		if p["valid_to"] == "1999-01-01" {
			return sdk.Response{}, fmt.Errorf("%w: Enddatum liegt vor dem Beginn", sdk.ErrInvalidArgument)
		}
		return sdk.Response{Payload: map[string]any{"id": "k1", "valid_to": p["valid_to"]}}, nil
	case "CustomerContact.get":
		return sdk.Response{Payload: map[string]any{"id": "k1", "customer_id": "c1", "valid_from": "2026-01-01", "kind_code": "MAIL", "value": "info@muster.ch",
			"_labels": map[string]any{"kind_code": "E-Mail"}}}, nil
	case "CustomerContact.pick":
		h.fakeHost.record(ctx, req)
		return sdk.Response{Payload: map[string]any{"message": "gewählt"}}, nil
	case "CustomerContact.create", "CustomerContact.update":
		h.fakeHost.record(ctx, req)
		return sdk.Response{Payload: map[string]any{"id": "k2"}}, nil
	case "ContactKind.list":
		h.fakeHost.record(ctx, req)
		return sdk.Response{Payload: []any{
			map[string]any{"id": "MAIL", "code": "MAIL", "description": "E-Mail"},
			map[string]any{"id": "TEL", "code": "TEL", "description": "Telefon"},
		}}, nil
	}
	return h.fakeHost.Handle(ctx, req)
}

// record vermerkt einen Aufruf, den mdHost selbst beantwortet.
func (h *fakeHost) record(ctx context.Context, req sdk.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, req)
	h.ctxs = append(h.ctxs, sdk.CallFromContext(ctx))
}

func newMDServer(t *testing.T) (*server, *fakeHost) {
	t.Helper()
	return newMDServerFor(t, "*.*")
}

// newMDServerFor: wie newMDServer, mit den Berechtigungen perms.
func newMDServerFor(t *testing.T, perms ...string) (*server, *fakeHost) {
	t.Helper()
	views, err := newRenderer("")
	if err != nil {
		t.Fatal(err)
	}
	fh := &fakeHost{fail: map[string]error{}}
	ids := newMemIdentity()
	ids.add("tester", testPassword, "", perms...)
	auth := newAuthService(ids, newMemStore(), time.Hour)
	_, token, _, err := auth.Login(context.Background(), "tester", testPassword, "test")
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(mdHost{fh}, views, settings{Title: "CoreMesh", VisibleActions: 3}, auth)
	testTokens.Store(s, token)
	testIdentities.Store(s, ids)
	return s, fh
}

func TestDetailSections(t *testing.T) {
	s, _ := newMDServer(t)
	b := do(s, "GET", "/m/crm/Customer/c1", nil, true).Body.String()
	mustContain(t, b,
		`<span class="subtitle">Muster AG</span>`,               // TitleField
		`<details class="section" id="section-allgemein" open>`, // Felder ohne Abschnitt
		`<details class="section" id="section-base" open>`,      // Stammdaten
		`<details class="section" id="section-archive" >`,       // zugeklappt
		`hx-get="/m/crm/Customer/c1/rel/contacts"`,              // eingebettete Tabelle
		`hx-trigger="load, coremesh-changed from:body, coremesh-section-changed[detail.id=='rel-`, // lädt neu nach dem Speichern
		`<dt>Notiz</dt><dd class="multiline">geheim</dd>`,
	)
}

func TestRelationSection(t *testing.T) {
	s, h := newMDServer(t)
	b := do(s, "GET", "/m/crm/Customer/c1/rel/contacts", nil, true).Body.String()
	if p := h.find("list").Payload.(map[string]any); p["query"].(map[string]any)["customer_id"] != "c1" {
		t.Fatalf("Filter auf den Master: %v", p)
	}
	mustContain(t, b,
		`<th title="Art"><span class="th-label">Art</span></th><th title="Adresse"><span class="th-label">Adresse</span></th><th title="Wert"><span class="th-label">Wert</span></th>`, // Columns der Relation, ohne Fremdschlüssel
		`<td title="E-Mail">MAIL&#8288;<span class="peek" hx-get="/peek/ContactKind/MAIL?vf=`,                                                                                          // Schlüssel, Text als Tooltip, Kopfdaten-Vorschau
		`hx-get="/m/crm/Address/a1/edit?view=refresh"`, // verknüpfte Adresse bearbeiten
		`hx-get="/m/crm/CustomerContact/new?customer_id=c1&amp;_lock=customer_id&amp;_view=refresh"`,
		`hx-get="/m/crm/CustomerContact/k1/edit?view=refresh&_lock=customer_id&section=rel-`,
		`hx-get="/m/crm/CustomerContact/k1/end?view=refresh"`,                    // Typ A: Beenden …
		`hx-get="/m/crm/Customer/c1/rel/contacts" hx-target="closest .relation"`, // „historische Einträge“ mit Modulpfad
	)
	mustNotContain(t, b, "/m/crm/ContactKind/MAIL/edit") // Kataloge (ValueField code): kein Bearbeiten-Link
	if w := do(s, "GET", "/m/crm/Customer/c1/rel/gibtsnicht", nil, true); w.Code != 404 {
		t.Fatalf("unbekannter Abschnitt: %d", w.Code)
	}
}

func TestRelationForms(t *testing.T) {
	s, h := newMDServer(t)

	// Neu aus dem Abschnitt: Fremdschlüssel fest (hidden), Ziel #modal.
	b := do(s, "GET", "/m/crm/CustomerContact/new?customer_id=c1&_lock=customer_id&_view=refresh", nil, true).Body.String()
	mustContain(t, b,
		`<input type="hidden" name="customer_id" value="c1">`,
		`<input type="hidden" name="_lock" value="customer_id">`,
		`<input type="hidden" name="_view" value="refresh">`,
		`hx-post="/m/crm/CustomerContact" hx-target="#modal" hx-swap="innerHTML"`,
		`hx-get="/lookup?from=CustomerContact&field=kind_code"`, // Lookup-Schaltfläche
	)
	mustNotContain(t, b, `<span>Kunde`)

	form := url.Values{"customer_id": {"c1"}, "kind_code": {"TEL"}, "value": {"044 123 45 67"}, "_view": {"refresh"}, "_lock": {"customer_id"}}
	w := do(s, "POST", "/m/crm/CustomerContact", form, true)
	if w.Code != 200 || w.Header().Get("HX-Trigger") != "coremesh-changed" || !strings.Contains(w.Body.String(), "Kontakt angelegt") {
		t.Fatalf("Anlegen im Abschnitt: %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	if d := h.find("create").Payload.(map[string]any)["data"].(map[string]any); d["customer_id"] != "c1" || d["kind_code"] != "TEL" {
		t.Fatalf("Payload: %v", d)
	}

	// Bearbeiten: Label des Lookup-Werts im Formular.
	b = do(s, "GET", "/m/crm/CustomerContact/k1/edit?view=refresh&_lock=customer_id", nil, true).Body.String()
	mustContain(t, b, `hx-put="/m/crm/CustomerContact/k1" hx-target="#modal"`, `data-lookup-label="kind_code">E-Mail</span>`)
	w = do(s, "PUT", "/m/crm/CustomerContact/k1", form, true)
	if w.Code != 200 || w.Header().Get("HX-Trigger") != "coremesh-changed" {
		t.Fatalf("Ändern im Abschnitt: %d %v", w.Code, w.Header())
	}
}

func TestLookupDialog(t *testing.T) {
	s, h := newMDServer(t)
	b := do(s, "GET", "/lookup?from=CustomerContact&field=kind_code", nil, true).Body.String()
	mustContain(t, b,
		"<h2>Kontaktarten auswählen</h2>",
		`hx-get="/lookup?field=kind_code&amp;from=CustomerContact&rows=1"`,
		`data-field="kind_code" data-value="MAIL" data-label="E-Mail"`,
		`data-value="TEL" data-label="Telefon"`,
	)

	// Suche: nur Zeilen; der WebServer filtert auch, wenn das Ziel q ignoriert.
	b = do(s, "GET", "/lookup?from=CustomerContact&field=kind_code&rows=1&q=tele", nil, true).Body.String()
	mustContain(t, b, `data-value="TEL"`)
	mustNotContain(t, b, `data-value="MAIL"`, "<h2>")
	if q := h.find("list").Payload.(map[string]any)["query"].(map[string]any); q["q"] != "tele" {
		t.Fatalf("Suche an das Ziel: %v", q)
	}

	for path, want := range map[string]int{
		"/lookup?from=CustomerContact&field=value": 404, // kein Lookup-Feld
		"/lookup?from=customer&field=x":            422, // ungültiges Object
	} {
		if w := do(s, "GET", path, nil, true); w.Code != want {
			t.Errorf("%s: %d, erwartet %d", path, w.Code, want)
		}
	}
}

func TestAPIObjectMetadata(t *testing.T) {
	s, _ := newMDServer(t)
	r := httptest.NewRequest("GET", "/api/v1/crm/CustomerContact", nil)
	tok, _ := testTokens.Load(s)
	r.Header.Set("Cookie", sessionCookie+"="+tok.(string))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	var out struct {
		Lookups []struct {
			Field, Object string
		}
		Aggregate bool
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if len(out.Lookups) != 2 || out.Lookups[0].Field != "kind_code" || out.Lookups[0].Object != "ContactKind" || !out.Aggregate {
		t.Fatalf("Metadaten: %s", w.Body.String())
	}
}

// TestLifecycleUI: Ende-Komponente je Typ – Datumsdialog (A), kein Button und
// 405 (C). Typ B prüft TestDeleteAndCustomAction.
func TestLifecycleUI(t *testing.T) {
	s, h := newMDServer(t)

	// Typ A: Datumsdialog, nie mit Tagesdatum vorbelegt; frühestens gültig ab.
	dlg := do(s, "GET", "/m/crm/CustomerContact/k1/end?view=refresh", nil, true).Body.String()
	mustContain(t, dlg, "Gültigkeit beenden – Kontakt", `<input type="date" name="valid_to" value="" min="2026-01-01" required autofocus>`,
		`hx-post="/m/crm/CustomerContact/k1/end" hx-target="#modal" hx-swap="innerHTML"`)

	w := do(s, "POST", "/m/crm/CustomerContact/k1/end", url.Values{"_view": {"refresh"}}, true)
	if w.Code != 422 || !strings.Contains(w.Body.String(), "Bitte das Enddatum wählen") {
		t.Fatalf("ohne Datum: %d", w.Code)
	}
	w = do(s, "POST", "/m/crm/CustomerContact/k1/end", url.Values{"_view": {"refresh"}, "valid_to": {"1999-01-01"}}, true)
	if w.Code != 422 || !strings.Contains(w.Body.String(), "vor dem Beginn") || w.Header().Get("HX-Retarget") != "#modal" {
		t.Fatalf("Fehler des Moduls: %d %s", w.Code, w.Body.String())
	}
	w = do(s, "POST", "/m/crm/CustomerContact/k1/end", url.Values{"_view": {"refresh"}, "valid_to": {"2026-03-31"}}, true)
	if w.Code != 200 || w.Header().Get("HX-Trigger") != "coremesh-changed" || !strings.Contains(w.Body.String(), "beendet zum 2026-03-31") {
		t.Fatalf("expire: %d %v", w.Code, w.Header())
	}
	if p := h.find("expire").Payload.(map[string]any); p["id"] != "k1" || p["valid_to"] != "2026-03-31" {
		t.Fatalf("Payload: %v", p)
	}

	// Typ C: kein Button, /end und DELETE antworten mit 405.
	detail := do(s, "GET", "/m/crm/Address/a1", nil, true).Body.String()
	mustNotContain(t, detail, "/end", "Löschen", "Inaktivieren", "Beenden")
	for _, tc := range []struct{ method, path string }{
		{"GET", "/m/crm/Address/a1/end"}, {"POST", "/m/crm/Address/a1/end"}, {"DELETE", "/m/crm/Address/a1"},
	} {
		if w := do(s, tc.method, tc.path, url.Values{}, true); w.Code != 405 || !strings.Contains(w.Body.String(), "weder gelöscht noch deaktiviert") {
			t.Errorf("%s %s: %d", tc.method, tc.path, w.Code)
		}
	}
}

func TestLifecycleAPI(t *testing.T) {
	s, _ := newMDServer(t)
	tok, _ := testTokens.Load(s)
	call := func(method, path, body string) (int, map[string]any) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Cookie", sessionCookie+"="+tok.(string))
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	if code, out := call("POST", "/api/v1/crm/Address/delete", `{"id":"a1"}`); code != 405 || !strings.Contains(out["error"].(string), "weder gelöscht noch deaktiviert") {
		t.Fatalf("delete per API: %d %v", code, out)
	}
	for obj, want := range map[string]string{"CustomerContact": "timeslice|expire", "Address": "immutable|"} {
		_, out := call("GET", "/api/v1/crm/"+obj, "")
		lc := out["lifecycle"].(map[string]any)
		if got := lc["type"].(string) + "|" + lc["end_action"].(string); got != want {
			t.Errorf("%s: lifecycle %s, erwartet %s", obj, got, want)
		}
	}
}

// TestTimeSliceRecordID: Links auf den Datensatz nutzen _id (mit Beginndatum),
// eingebettete Abschnitte den fachlichen Schlüssel id.
func TestTimeSliceRecordID(t *testing.T) {
	rec := record{"_id": "c1|2026-01-01", "id": "c1"}
	if recordID(rec) != "c1|2026-01-01" || businessKey(rec) != "c1" || recordID(record{"id": "x"}) != "x" || businessKey(record{"_id": "y"}) != "y" {
		t.Fatal("recordID/businessKey")
	}
	v := view{objectCtx: newObjectCtx("crm", "Customer", mdDefs["Customer"]), Record: rec}
	for _, s := range v.Sections() {
		if s.Relation != nil && s.URL != "/m/crm/Customer/c1/rel/contacts" {
			t.Fatalf("Abschnitt: %s", s.URL)
		}
	}
	if v.ID() != "c1|2026-01-01" {
		t.Fatalf("Datensatz-ID: %s", v.ID())
	}
}

// lockedCustomer: Customer.get liefert "_locked" (TestLockedRecord).
var lockedCustomer atomic.Bool

// TestNestedRelationDetailLink: Hat das Unter-Object selbst eingebettete
// Unter-Objects, führt „Anzeigen“ in der Zeile zu seiner Detailseite.
func TestNestedRelationDetailLink(t *testing.T) {
	s, _ := newMDServer(t)
	mustNotContain(t, do(s, "GET", "/m/crm/Customer/c1/rel/contacts", nil, true).Body.String(), `href="/m/crm/CustomerContact/k1"`)

	old := mdDefs["CustomerContact"]
	t.Cleanup(func() { mdDefs["CustomerContact"] = old })
	d := old
	d.Sections = []metamodel.SectionDefinition{{Key: "addr", Title: "Adressen", Relation: &metamodel.Relation{Object: "Address", ForeignKey: "contact_id"}}}
	mdDefs["CustomerContact"] = d
	s, _ = newMDServer(t)
	mustContain(t, do(s, "GET", "/m/crm/Customer/c1/rel/contacts", nil, true).Body.String(), `class="open-row" hx-get="/m/crm/CustomerContact/k1"`)
}

// customerMarkers: Customer.get liefert Feldberechtigungen (TestFieldAccessUI).
var customerMarkers atomic.Value

// TestFieldAccessUI: ausgeblendete Felder fehlen in Detail und Formular,
// schreibgeschützte werden angezeigt, aber nie mitgeschickt.
func TestFieldAccessUI(t *testing.T) {
	t.Cleanup(func() { customerMarkers.Store(map[string]any{}) })
	s, h := newMDServer(t)

	customerMarkers.Store(map[string]any{"_hidden_fields": []any{"note"}})
	mustNotContain(t, do(s, "GET", "/m/crm/Customer/c1", nil, false).Body.String(), "geheim", "<dt>Notiz</dt>")
	edit := do(s, "GET", "/m/crm/Customer/c1/edit", nil, true).Body.String()
	mustNotContain(t, edit, `name="note"`)
	mustContain(t, edit, `name="_access" value="note|"`)

	customerMarkers.Store(map[string]any{"_readonly_fields": []any{"note"}})
	edit = do(s, "GET", "/m/crm/Customer/c1/edit", nil, true).Body.String()
	mustContain(t, edit, "geheim", `name="_access" value="|note"`)
	form := url.Values{"name": {"Muster AG"}, "note": {"manipuliert"}, "_access": {"|note"}}
	if w := do(s, "PUT", "/m/crm/Customer/c1", form, true); w.Code >= 400 {
		t.Fatalf("Speichern: %d %s", w.Code, w.Body.String())
	}
	data := h.find("update").Payload.(map[string]any)["data"].(map[string]any)
	if _, sent := data["note"]; sent || data["name"] != "Muster AG" {
		t.Fatalf("gesendet: %v", data)
	}
}

func TestHiddenEverywhere(t *testing.T) {
	rows := []record{
		{"_hidden_fields": []any{"iban", "bic"}},
		{"_hidden_fields": []any{"iban"}},
	}
	if got := hiddenEverywhere(rows); len(got) != 1 || !got["iban"] {
		t.Fatalf("%v", got)
	}
}

// displayRulesForTest: Account.Display je Object (TestDisplayRulesUI u. a.).
var displayRulesForTest atomic.Value

// TestDisplayRulesUI: Regel „wenn Name = Muster AG: Notiz ausblenden“ wirkt in
// Detail und Formular, das Bedingungsfeld wertet die Maske neu aus.
func TestDisplayRulesUI(t *testing.T) {
	t.Cleanup(func() { displayRulesForTest.Store(map[string]any{}) })
	displayRulesForTest.Store(map[string]any{"Customer": []any{map[string]any{
		"conditions": []any{map[string]any{"field": "name", "values": []any{"Muster AG"}}},
		"hidden":     []any{"note"},
	}}})
	s, h := newMDServer(t)
	mustNotContain(t, do(s, "GET", "/m/crm/Customer/c1", nil, false).Body.String(), "geheim")

	edit := do(s, "GET", "/m/crm/Customer/c1/edit", nil, true).Body.String()
	mustNotContain(t, edit, `name="note"`)
	mustContain(t, edit, `hx-post="/m/crm/Customer/_form"`) // Name ist jetzt Trigger

	// Anderer Name: Bedingung trifft nicht zu, Notiz erscheint.
	form := url.Values{"_mode": {"edit"}, "_rid": {"c1"}, "name": {"Andere AG"}, "note": {""}}
	mustContain(t, do(s, "POST", "/m/crm/Customer/_form", form, true).Body.String(), `name="note"`)

	// Speichern mit zutreffender Bedingung: Notiz geht nicht mit (Wert bleibt).
	if w := do(s, "PUT", "/m/crm/Customer/c1", url.Values{"name": {"Muster AG"}}, true); w.Code >= 400 {
		t.Fatalf("Speichern: %d", w.Code)
	}
	if _, sent := h.find("update").Payload.(map[string]any)["data"].(map[string]any)["note"]; sent {
		t.Fatal("ausgeblendete Notiz mitgeschickt")
	}
}

// TestRelationMatch: Bei zusammengesetzten Schlüsseln hängt das Unter-Object
// über Felder des Masters (Relation.Match) – Filter und Vorbelegung.
func TestRelationMatch(t *testing.T) {
	old := mdDefs["Customer"]
	t.Cleanup(func() { mdDefs["Customer"] = old })
	d := old
	d.Sections = slices.Clone(old.Sections)
	for i, sec := range d.Sections {
		if sec.Relation != nil {
			rel := *sec.Relation
			rel.Match = map[string]string{"customer_id": "name"}
			d.Sections[i].Relation = &rel
		}
	}
	mdDefs["Customer"] = d
	s, h := newMDServer(t)
	b := do(s, "GET", "/m/crm/Customer/c1/rel/contacts", nil, true).Body.String()
	if q := h.find("list").Payload.(map[string]any)["query"].(map[string]any); q["customer_id"] != "Muster AG" {
		t.Fatalf("Filter aus dem Master-Feld: %v", q)
	}
	mustContain(t, b, `hx-get="/m/crm/CustomerContact/new?customer_id=Muster%20AG&amp;_lock=customer_id&amp;_view=refresh"`)
}

// TestRelationFilter: feste Abfragewerte (Relation.Filter) – der Bezug zum
// Master bleibt erhalten.
func TestRelationFilter(t *testing.T) {
	old := mdDefs["Customer"]
	t.Cleanup(func() { mdDefs["Customer"] = old })
	d := old
	d.Sections = slices.Clone(old.Sections)
	for i, sec := range d.Sections {
		if sec.Relation != nil {
			rel := *sec.Relation
			rel.Filter = map[string]string{"kind_code": "EMAIL"}
			d.Sections[i].Relation = &rel
		}
	}
	mdDefs["Customer"] = d
	s, h := newMDServer(t)
	do(s, "GET", "/m/crm/Customer/c1/rel/contacts", nil, true)
	if q := h.find("list").Payload.(map[string]any)["query"].(map[string]any); q["kind_code"] != "EMAIL" || q["customer_id"] != "c1" {
		t.Fatalf("Abfrage: %v", q)
	}
}

// TestColumnShort: Spaltenüberschrift aus Short, das lange Label als Tooltip.
func TestColumnShort(t *testing.T) {
	old := mdDefs["CustomerContact"]
	t.Cleanup(func() { mdDefs["CustomerContact"] = old })
	d := old
	d.Fields = slices.Clone(old.Fields)
	for i, f := range d.Fields {
		if f.Key == "value" {
			d.Fields[i].Label, d.Fields[i].Short = "Wert: Adresse, Nummer; bei Web: URL", "Wert"
		}
	}
	mdDefs["CustomerContact"] = d
	s, _ := newMDServer(t)
	b := do(s, "GET", "/m/crm/Customer/c1/rel/contacts", nil, true).Body.String()
	mustContain(t, b, `<th title="Wert: Adresse, Nummer; bei Web: URL"><span class="th-label">Wert</span></th>`)
}

// TestDisplayColumnsAndSections: „Spalte ausblenden“ wirkt nur in Listen und
// Unterzeilen (Detail und Formular behalten das Feld), „Abschnitt ausblenden“
// nimmt den Abschnitt aus dem Detail und seine Felder aus dem Formular.
func TestDisplayColumnsAndSections(t *testing.T) {
	t.Cleanup(func() { displayRulesForTest.Store(map[string]any{}) })
	displayRulesForTest.Store(map[string]any{
		"Customer": []any{map[string]any{
			"conditions": []any{map[string]any{"field": "name", "values": []any{"Muster AG"}}},
			"sections":   []any{"archive"},
		}},
		"CustomerContact": []any{map[string]any{"columns": []any{"kind_code"}}},
	})
	s, _ := newMDServer(t)
	rel := do(s, "GET", "/m/crm/CustomerContact/k1", nil, true).Body.String()
	mustContain(t, rel, "E-Mail") // Detail: Spalte ausgeblendet, Feld bleibt
	b := do(s, "GET", "/m/crm/Customer/c1/rel/contacts", nil, true).Body.String()
	mustNotContain(t, b, `<th title="Art">`, "E-Mail")
	mustContain(t, b, `<th title="Wert"><span class="th-label">Wert</span></th>`, "info@muster.ch")

	detail := do(s, "GET", "/m/crm/Customer/c1", nil, true).Body.String()
	mustNotContain(t, detail, "Archiv", "geheim")
	mustContain(t, detail, "Kontakte")
	mustNotContain(t, do(s, "GET", "/m/crm/Customer/c1/edit", nil, true).Body.String(), `name="note"`)
}

// Seit 0.45.0: Die Zeile liefert alle Aktionen; mehr als visible_actions (Standard 3)
// legt das Layout im Browser ins Menü „Weitere“ (coremeshActionMenus).
func TestRelationRowActions(t *testing.T) {
	orig := mdDefs["CustomerContact"]
	defer func() { mdDefs["CustomerContact"] = orig }()
	d := orig
	d.Actions = slices.Clone(orig.Actions)
	for i := 1; i <= 4; i++ {
		d.Actions = append(d.Actions, metamodel.ActionConfig{Name: fmt.Sprintf("act%d", i), Kind: metamodel.KindCustom, Label: fmt.Sprintf("Aktion %d", i), Record: true})
	}
	mdDefs["CustomerContact"] = d
	s, _ := newMDServer(t)
	b := do(s, "GET", "/m/crm/Customer/c1/rel/contacts", nil, true).Body.String()
	mustContain(t, b, `>Aktion 1</button>`, `>Aktion 4</button>`,
		`hx-get="/m/crm/CustomerContact/k1/edit?view=refresh&_lock=customer_id&section=rel-`)
	mustNotContain(t, b, `<details`)

	b = do(s, "GET", "/m/crm/Customer/c1", nil, false).Body.String()
	mustContain(t, b, `data-visible-actions="3"`, `data-more-label="Weitere"`, `htmx.onLoad(coremeshActionMenus)`)
}

// Seit 0.40.8: Zellen eingebetteter Tabellen nach Inhalt – Betrag, Datum, langer Text.
func TestCellClass(t *testing.T) {
	txt, date := metamodel.FieldDefinition{Type: metamodel.TypeText}, metamodel.FieldDefinition{Type: metamodel.TypeDate}
	for _, c := range []struct {
		f    metamodel.FieldDefinition
		v    string
		want string
	}{
		{txt, "184.92 EUR", "num"}, {txt, "-1.234,56", "num"}, {txt, "1", "num"}, {date, "2026-01-01", "date"},
		{txt, "Umsatzsteuer 19 % auf 201,73", "long"}, {txt, "Entgelt / Prämie", ""}, {txt, "VA19", ""}, {txt, "", ""}, {metamodel.FieldDefinition{Type: metamodel.TypeTextarea, Wide: true}, "a", "long text"}, {metamodel.FieldDefinition{Type: metamodel.TypeText, Lookup: &metamodel.Lookup{Object: "GLAccount"}}, "1406", ""},
	} {
		if got := cellClass(c.f, c.v); got != c.want {
			t.Errorf("cellClass(%s, %q) = %q, erwartet %q", c.f.Type, c.v, got, c.want)
		}
	}
}

// TestLookupLabelsFromTarget: fehlt der Text eines Verweises, holt ihn der WebServer beim Ziel.
func TestLookupLabelsFromTarget(t *testing.T) {
	mdNoAddressLabel = true
	defer func() { mdNoAddressLabel = false }()
	s, _ := newMDServer(t)
	b := do(s, "GET", "/m/crm/Customer/c1/rel/contacts", nil, true).Body.String()
	mustContain(t, b, "Zürich") // aus Address.get
}

func TestLookupLabelsInList(t *testing.T) {
	mdNoAddressLabel = true
	defer func() { mdNoAddressLabel = false }()
	s, _ := newMDServer(t)
	cell := regexp.MustCompile(`<td title="Zürich">([^<&]*)`)
	b := do(s, "GET", "/m/crm/CustomerContact", nil, true).Body.String()
	if m := cell.FindStringSubmatch(b); m == nil || m[1] != "a1" {
		t.Fatalf("Liste: Schlüssel mit Text im Tooltip erwartet: %v", m)
	}
	addr := mdDefs["Address"]
	addr.TechnicalID = true
	mdDefs["Address"] = addr
	defer func() { addr.TechnicalID = false; mdDefs["Address"] = addr }()
	b = do(s, "GET", "/m/crm/CustomerContact", nil, true).Body.String()
	if m := cell.FindStringSubmatch(b); m == nil || m[1] != "Zürich" {
		t.Fatalf("technische ID: Text in der Zelle erwartet: %v", m)
	}
}

// TestRelationOtherModule (0.57.0): Das Unter-Object liegt in einem anderen Modul
// (z. B. Zähler am Mietobjekt) – der Abschnitt lädt es über seine Definition statt
// „kein Zugriff“ zu melden.
func TestRelationOtherModule(t *testing.T) {
	old := mdDefs["Customer"]
	t.Cleanup(func() { mdDefs["Customer"] = old; delete(mdDefs, "Meter") })
	mdDefs["Meter"] = metamodel.ObjectDefinition{Name: "Meter", Title: "Zähler", Actions: mdDefs["Address"].Actions,
		Fields: []metamodel.FieldDefinition{{Key: "customer_id", Label: "Kunde", Type: metamodel.TypeText}, {Key: "number", Label: "Nummer", Type: metamodel.TypeText, Listable: true}}}
	d := old
	d.Sections = append(slices.Clone(old.Sections), metamodel.SectionDefinition{Key: "meters", Title: "Zähler",
		Relation: &metamodel.Relation{Object: "Meter", ForeignKey: "customer_id"}})
	mdDefs["Customer"] = d
	s, h := newMDServer(t)
	do(s, "GET", "/m/crm/Customer/c1/rel/meters", nil, true)
	if l := h.find("list"); l.Object != "Meter" || l.Payload.(map[string]any)["query"].(map[string]any)["customer_id"] != "c1" {
		t.Fatalf("Unter-Object aus anderem Modul: %v", l)
	}
}

// Seit 0.57.1: Aktion mit Requires nur, wenn die Objects der anderen Module da sind.
func TestActionRequires(t *testing.T) {
	orig := mdDefs["Customer"]
	defer func() { mdDefs["Customer"] = orig }()
	d := orig
	d.Actions = append(slices.Clone(orig.Actions),
		metamodel.ActionConfig{Name: "fromAddress", Kind: metamodel.KindCustom, Label: "Aus Adressen", Record: true, Requires: []string{"Address"}},
		metamodel.ActionConfig{Name: "fromEstate", Kind: metamodel.KindCustom, Label: "Aus Immobilien", Record: true, Requires: []string{"Building"}},
		metamodel.ActionConfig{Name: "withoutAddress", Kind: metamodel.KindCustom, Label: "Ohne Adressmodul", Record: true, Unless: []string{"Address"}},
		metamodel.ActionConfig{Name: "withoutEstate", Kind: metamodel.KindCustom, Label: "Ohne Immobilienmodul", Record: true, Unless: []string{"Building"}})
	mdDefs["Customer"] = d
	s, _ := newMDServer(t)
	b := do(s, "GET", "/m/crm/Customer/c1", nil, false).Body.String()
	mustContain(t, b, "Aus Adressen", "Ohne Immobilienmodul")
	mustNotContain(t, b, "Aus Immobilien", "Ohne Adressmodul")
}

// Seit 0.58.0: Filterleiste im Abschnitt (Relation.Filters) – Werte gehen in die
// Abfrage des Unter-Objects, die Verknüpfung bleibt fest.
func TestRelationFilters(t *testing.T) {
	old := mdDefs["Customer"]
	t.Cleanup(func() { mdDefs["Customer"] = old; delete(mdDefs, "Meter") })
	mdDefs["Meter"] = metamodel.ObjectDefinition{Name: "Meter", Title: "Zähler", Actions: mdDefs["Address"].Actions, Filters: []string{"number", "kind"},
		Fields: []metamodel.FieldDefinition{{Key: "customer_id", Label: "Kunde", Type: metamodel.TypeText},
			{Key: "number", Label: "Nummer", Type: metamodel.TypeText, Listable: true},
			{Key: "kind", Label: "Sparte", Type: metamodel.TypeSelect, Listable: true, Options: []metamodel.Option{{Value: "KW", Label: "Kaltwasser"}, {Value: "HKV", Label: "Heizkostenverteiler"}}}}}
	d := old
	d.Sections = append(slices.Clone(old.Sections), metamodel.SectionDefinition{Key: "meters", Title: "Zähler",
		Relation: &metamodel.Relation{Object: "Meter", ForeignKey: "customer_id", Filters: []string{"kind", "customer_id"}}})
	mdDefs["Customer"] = d
	s, h := newMDServer(t)
	b := do(s, "GET", "/m/crm/Customer/c1/rel/meters?kind=HKV&customer_id=fremd", nil, true).Body.String()
	q := h.find("list").Payload.(map[string]any)["query"].(map[string]any)
	if q["kind"] != "HKV" || q["customer_id"] != "c1" {
		t.Fatalf("Abfrage mit Filter: %v", q)
	}
	mustContain(t, b, `class="list-filters relation-filters"`, `<option value="HKV" selected>`)
	mustNotContain(t, b, `name="customer_id"`)
}

// Seit 0.73.1: Abschnitt mit dem Unter-Object eines anderen Moduls entfällt, wenn es
// das Object nicht gibt (Ausprägung ohne das Modul) – sonst bleibt er.
func TestSectionModuleMissing(t *testing.T) {
	old := mdDefs["Customer"]
	t.Cleanup(func() { mdDefs["Customer"] = old; delete(mdDefs, "Meter") })
	mdDefs["Meter"] = metamodel.ObjectDefinition{Name: "Meter", Title: "Zähler", Actions: mdDefs["Address"].Actions,
		Fields: []metamodel.FieldDefinition{{Key: "customer_id", Label: "Kunde", Type: metamodel.TypeText}}}
	d := old
	d.Sections = append(slices.Clone(old.Sections),
		metamodel.SectionDefinition{Key: "meters", Title: "Zählerabschnitt", Relation: &metamodel.Relation{Object: "Meter", Module: "techobj", ForeignKey: "customer_id"}},
		metamodel.SectionDefinition{Key: "plants", Title: "Anlagenabschnitt", Relation: &metamodel.Relation{Object: "Plant", Module: "techobj", ForeignKey: "customer_id"}})
	mdDefs["Customer"] = d
	s, _ := newMDServer(t)
	b := do(s, "GET", "/m/crm/Customer/c1", nil, false).Body.String()
	mustContain(t, b, "Zählerabschnitt")
	mustNotContain(t, b, "Anlagenabschnitt")
}

// TestRelationFeed (0.76.0): Abschnitt als Verlauf – Kopfzeile aus den genannten Feldern,
// Text aufklappbar mit Vorschau, die obersten Open Einträge aufgeklappt, keine Tabelle.
func TestRelationFeed(t *testing.T) {
	old := mdDefs["Customer"]
	t.Cleanup(func() { mdDefs["Customer"] = old })
	d := old
	d.Sections = slices.Clone(old.Sections)
	for i, sec := range d.Sections {
		if sec.Relation != nil {
			rel := *sec.Relation
			rel.Feed = &metamodel.Feed{Head: []string{"kind_code", "gibtsnicht"}, Body: "value", Open: 1}
			d.Sections[i].Relation = &rel
		}
	}
	mdDefs["Customer"] = d
	s, _ := newMDServer(t)
	b := do(s, "GET", "/m/crm/Customer/c1/rel/contacts", nil, true).Body.String()
	mustContain(t, b,
		`<ol class="feed">`,
		`<details open>`,
		`class="feed-field feed-kind_code" title="Art"`,
		`<span class="feed-preview">info@muster.ch</span>`,
		`<div class="feed-body multiline">info@muster.ch</div>`,
	)
	if strings.Contains(b, `<table class="data sub">`) || strings.Contains(b, "feed-gibtsnicht") {
		t.Fatalf("Tabelle bzw. unbekanntes Feld im Verlauf:\n%s", b)
	}
}

func TestFeedPreview(t *testing.T) {
	if p := feedPreview("\n  Erste Zeile  \nzweite", 50); p != "Erste Zeile" {
		t.Fatalf("Vorschau: %q", p)
	}
	if p := feedPreview("abcdefghij", 4); p != "abcd …" {
		t.Fatalf("gekürzt: %q", p)
	}
}
