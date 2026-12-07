package main

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/coremesh-labs/coremesh/pkg/sdk"
	"github.com/coremesh-labs/coremesh/pkg/sdk/metamodel"
)

// Detailansicht im Stil von LeanIX und Lookup-Dialoge.
//
// Abschnitte (metamodel.SectionDefinition) erscheinen als aufklappbare
// <details>-Blöcke. Ein Abschnitt mit Relation lädt seine eingebettete
// Tabelle per HTMX nach (GET …/{id}/rel/{section}) und neu, sobald ein
// Formular des Abschnitts gespeichert wurde (Ereignis coremesh-changed).
// Hinzufügen und Bearbeiten nutzen die normalen Formulare des Unter-Objects
// mit festem Fremdschlüssel (_lock) und _view=refresh.
//
// Lookup-Felder (FieldDefinition.Lookup) bekommen eine Schaltfläche, die den
// Auswahldialog lädt (GET /lookup?from=<Object>&field=<Feld>). Der Dialog
// listet das Nachschlage-Object über dessen list-Action, mit Suche.

var keyRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// inputNameRe: Name eines Eingabefelds für Lookups ohne Metamodell-Feld, z. B. v.RENTAL_OBJECT.
var inputNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.]{0,80}$`)

// sectionView ist ein Abschnitt der Detailansicht.
type sectionView struct {
	Key, Title string
	Collapsed  bool
	Fields     []metamodel.FieldDefinition
	Relation   *metamodel.Relation
	Tags       bool   // Abschnitt mit dem TagEditor (Plugin tag)
	Documents  bool   // Abschnitt mit den Dokumentverweisen (docservice)
	Texts      bool   // Abschnitt mit den Texten (textservice)
	Viewer     bool   // Inhalt des Datensatzes eingebettet (/file/{object}/{id})
	Action     string // Formular einer eigenen Aktion eingebettet
	URL        string // nur Relation: Fragment der eingebetteten Tabelle
}

// Sections gliedert die Detailansicht. Felder ohne Abschnitt stehen in
// „Allgemein“ vorne (nur Felder, die der Datensatz liefert). Ohne Abschnitte
// im Metamodell: nil (einfache Liste).
func (v view) Sections() []sectionView {
	d := v.Def
	if len(d.Sections) == 0 {
		return nil
	}
	placed := map[string]bool{}
	for _, s := range d.Sections {
		for _, k := range s.Fields {
			placed[k] = true
		}
	}
	var out []sectionView
	var rest []metamodel.FieldDefinition
	for _, f := range d.Fields {
		// Felder, die der Datensatz gar nicht liefert (z. B. virtuelle Eingabefelder
		// einer custom-Action), gehören nicht in die Anzeige.
		if _, ok := v.Record[f.Key]; !placed[f.Key] && (ok || v.Record == nil) {
			rest = append(rest, f)
		}
	}
	if len(rest) > 0 {
		out = append(out, sectionView{Key: "allgemein", Title: v.T("core.section.general"), Fields: rest})
	}
	hiddenSecs := markerList(v.Record, "_hidden_sections")
	for _, s := range d.Sections {
		if hiddenSecs[s.Key] {
			continue // Darstellungsregel
		}
		sv := sectionView{Key: s.Key, Title: s.Title, Collapsed: s.Collapsed, Relation: s.Relation, Tags: s.Tags, Documents: s.Documents, Texts: s.Texts, Viewer: s.Viewer, Action: s.Action}
		for _, k := range s.Fields {
			if i := slices.IndexFunc(d.Fields, func(f metamodel.FieldDefinition) bool { return f.Key == k }); i >= 0 {
				sv.Fields = append(sv.Fields, d.Fields[i])
			}
		}
		if s.Tags {
			// Tags hängen am fachlichen Schlüssel, nicht an der Zeitscheibe.
			sv.URL = tagEditorURL(v.Object, businessKey(v.Record))
		}
		if s.Action != "" {
			if v.custom(s.Action) == nil {
				continue // ohne Berechtigung bzw. unbekannt
			}
			sv.URL = v.ActionURL + "/" + s.Action + "?inline=1&id=" + url.QueryEscape(businessKey(v.Record))
		}
		if s.Viewer {
			sv.URL = fileURL(v.Object, businessKey(v.Record))
		}
		if s.Documents {
			sv.URL = docSectionURL(v.Object, businessKey(v.Record)) // fachlicher Schlüssel wie bei Tags
		}
		if s.Texts {
			sv.URL = textSectionURL(v.Object, businessKey(v.Record))
		}
		if s.Relation != nil {
			// Unter-Objects verweisen auf den fachlichen Schlüssel, nicht auf die Zeitscheibe.
			sv.URL = v.URL + "/" + pathEscape(businessKey(v.Record)) + "/rel/" + s.Key
		}
		out = append(out, sv)
	}
	return out
}

// RecordTitle ist der Wert des TitleField (Überschrift der Detailansicht).
func (v view) RecordTitle() string {
	if v.Def.TitleField == "" || v.Record == nil {
		return ""
	}
	return scalar(v.Record[v.Def.TitleField])
}

// definition holt das Metamodell eines Objects als objectCtx im Modul der Anfrage.
func (s *server) definition(r *http.Request, object string) (objectCtx, error) {
	resp, err := s.call(r, sdk.ObjectCatalog, "GetDefinition", map[string]any{"object": object})
	if err != nil {
		return objectCtx{}, err
	}
	var def struct {
		Definition metamodel.ObjectDefinition `json:"definition"`
		Available  bool                       `json:"available"`
	}
	if err := sdk.Decode(resp.Payload, &def); err != nil {
		return objectCtx{}, err
	}
	if !def.Available {
		return objectCtx{}, fmt.Errorf("%w: %s", sdk.ErrUnavailable, s.T(r, "core.error.unavailable", def.Definition.Title))
	}
	return s.withRequires(r, s.withDisplay(r, s.withLocale(r, newObjectCtx(moduleFrom(r).Name, object, s.localizeDef(r, def.Definition)).visibleFor(userFrom(r))))), nil
}

// relationView ist eine eingebettete Tabelle (Fragment "relation").
type relationView struct {
	Child      objectCtx
	Section    sectionView
	ForeignKey string
	Columns    []metamodel.FieldDefinition
	Rows       []record
	AddURL     string            // Formular für ein neues Unter-Object (leer = nicht erlaubt)
	LookupEdit map[string]string // Feld → Basis-URL des Lookup-Ziels im Modul (Bearbeiten-Link)
	Message    string            // statt der Tabelle, z. B. fehlende Berechtigung
	History    bool              // inkl. beendeter / inaktiver Einträge
	// DetailURL: Hat das Unter-Object selbst eingebettete Unter-Objects
	// (verschachteltes Master-Detail), führt „Anzeigen“ zu seiner Detailseite.
	DetailURL string
	// Filterleiste des Abschnitts (Relation.Filters, seit 0.58.0) mit den Werten der Anfrage.
	FilterBar []filterField
	Filter    map[string]string
	// Preview: Unter-Object mit Viewer-Abschnitt – je Zeile „Ansehen“ im Dialog (seit 0.60.0).
	Preview bool
	// Feed (seit 0.76.0): Darstellung als Verlauf – Kopfzeile aus FeedHead, Text FeedBody aufklappbar.
	Feed     *metamodel.Feed
	FeedHead []metamodel.FieldDefinition
	FeedBody *metamodel.FieldDefinition
}

// GET /m/{module}/{object}/{id}/rel/{section}
func (s *server) relation(w http.ResponseWriter, r *http.Request) {
	oc, err := s.loadObject(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	id, key := r.PathValue("id"), r.PathValue("section")
	i := slices.IndexFunc(oc.Def.Sections, func(sd metamodel.SectionDefinition) bool { return sd.Key == key && sd.Relation != nil })
	if i < 0 {
		s.fail(w, r, fmt.Errorf("%w: %s hat keinen Abschnitt %q", sdk.ErrNotFound, oc.Def.Title, key))
		return
	}
	sd := oc.Def.Sections[i]
	rel := sd.Relation
	mod := moduleFrom(r)
	// URL des Abschnitts mit Modulpräfix (r.URL.Path ist im Sub-Router ohne /m/{module} – „historische
	// Einträge“ lud sonst eine Adresse ohne Modul und bekam 404)
	rv := relationView{Section: sectionView{Key: sd.Key, Title: sd.Title, URL: moduleURL(mod.Name, oc.Object) + "/" + pathEscape(id) + "/rel/" + key},
		ForeignKey: rel.ForeignKey,
		LookupEdit: map[string]string{}, History: includeHistory(r)}

	var child objectCtx
	if _, ok := mod.object(rel.Object); ok {
		if child, err = s.definition(r, rel.Object); err != nil {
			s.fail(w, r, err)
			return
		}
	} else if child, err = s.targetDef(r, rel.Object); err != nil {
		// Unter-Object eines anderen Moduls (seit 0.57.0, z. B. Zähler am Mietobjekt):
		// läuft nicht oder der Benutzer darf es gar nicht sehen.
		rv.Message = s.T(r, "core.relation.no_access")
		s.render(w, r, http.StatusOK, "relation", rv, "", "")
		return
	}
	rv.Child = child
	act, err := need(child, metamodel.KindList)
	if err != nil {
		rv.Message = s.T(r, "core.relation.no_permission", child.Def.Title)
		s.render(w, r, http.StatusOK, "relation", rv, "", "")
		return
	}
	// Verknüpfung: id des Masters oder – bei zusammengesetzten Schlüsseln – die
	// Felder aus Relation.Match (aus dem Datensatz des Masters).
	link, err := s.relationLink(r, oc, id, rel)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	query := map[string]any{}
	for k, v := range rel.Filter {
		query[k] = v
	}
	for k, v := range link {
		query[k] = v
	}
	// Filterleiste des Abschnitts: nur die genannten Filter des Unter-Objects;
	// Verknüpfung und feste Filter lassen sich nicht überschreiben.
	if len(rel.Filters) > 0 {
		q := r.URL.Query()
		rv.Filter = map[string]string{}
		for _, k := range rel.Filters {
			if _, fixed := query[k]; fixed {
				continue
			}
			if v := strings.TrimSpace(q.Get(k)); v != "" {
				query[k], rv.Filter[k] = v, v
			}
		}
		fq := url.Values{}
		for k, v := range query {
			fq.Set(k, scalar(v))
		}
		fc := child
		fc.Def.Filters = slices.DeleteFunc(slices.Clone(rel.Filters), func(k string) bool { _, fixed := link[k]; return fixed || rel.Filter[k] != "" })
		rv.FilterBar = s.filterFields(r, fc, fq)
	}
	if includeHistory(r) {
		query["includeHistory"] = "true"
	}
	resp, err := s.call(r, child.Object, act.Name, map[string]any{"query": query})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if rv.Rows, err = records(resp.Payload); err != nil {
		s.fail(w, r, err)
		return
	}
	for _, row := range rv.Rows {
		child.applyListDisplay(row)
	}
	rv.Columns = relationColumns(withoutFields(child.Def, hiddenEverywhere(rv.Rows)), rel)
	if rel.Feed != nil {
		rv.Feed = rel.Feed
		rv.FeedHead, rv.FeedBody = feedFields(child.Def, rel.Feed)
		rv.Columns = slices.Clone(rv.FeedHead)
		if rv.FeedBody != nil {
			rv.Columns = append(rv.Columns, *rv.FeedBody)
		}
	}
	s.fillLookupLabels(r, rv.Columns, rv.Rows...)
	for _, f := range rv.Columns {
		if f.Lookup == nil {
			continue
		}
		if _, ok := mod.object(f.Lookup.Object); ok && f.Lookup.ValueField == "id" {
			rv.LookupEdit[f.Key] = moduleURL(mod.Name, f.Lookup.Object)
		}
	}
	viewer := slices.ContainsFunc(child.Def.Sections, func(sd metamodel.SectionDefinition) bool { return sd.Viewer })
	if child.Has[string(metamodel.KindItem)] != nil && (viewer || slices.ContainsFunc(child.Def.Sections, func(sd metamodel.SectionDefinition) bool { return sd.Relation != nil })) {
		rv.DetailURL = child.URL
	}
	rv.Preview = viewer
	if child.Has["create"] != nil && rel.Module == "" { // anderes Modul: dort anlegen (Pflichtfelder kennt nur es)
		keys := slices.Sorted(maps.Keys(link))
		var q []string
		for _, k := range keys {
			q = append(q, url.QueryEscape(k)+"="+pathEscape(link[k]))
		}
		rv.AddURL = child.URL + "/new?" + strings.Join(q, "&") + "&_lock=" + strings.Join(keys, ",") + "&_view=refresh"
	}
	s.render(w, r, http.StatusOK, "relation", rv, "", "")
}

// feedFields: Felder der Kopfzeile und des Texts eines Verlaufs (Relation.Feed);
// unbekannte Felder fallen weg.
func feedFields(d metamodel.ObjectDefinition, fd *metamodel.Feed) ([]metamodel.FieldDefinition, *metamodel.FieldDefinition) {
	byKey := map[string]metamodel.FieldDefinition{}
	for _, f := range d.Fields {
		byKey[f.Key] = f
	}
	var head []metamodel.FieldDefinition
	for _, k := range fd.Head {
		if f, ok := byKey[k]; ok {
			head = append(head, f)
		}
	}
	var body *metamodel.FieldDefinition
	if f, ok := byKey[fd.Body]; ok {
		body = &f
	}
	return head, body
}

// feedPreview: erste nicht leere Zeile des Texts, gekürzt – Vorschau eines zugeklappten Eintrags.
func feedPreview(text string, max int) string {
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			if r := []rune(l); len(r) > max {
				return string(r[:max]) + " …"
			}
			return l
		}
	}
	return ""
}

// relationColumns: Columns der Relation, sonst listable Felder ohne Fremdschlüssel.
func relationColumns(d metamodel.ObjectDefinition, rel *metamodel.Relation) []metamodel.FieldDefinition {
	var out []metamodel.FieldDefinition
	if len(rel.Columns) > 0 {
		for _, k := range rel.Columns {
			if i := slices.IndexFunc(d.Fields, func(f metamodel.FieldDefinition) bool { return f.Key == k }); i >= 0 {
				out = append(out, d.Fields[i])
			}
		}
		return out
	}
	for _, f := range d.Fields {
		if f.Listable && f.Key != rel.ForeignKey {
			out = append(out, f)
		}
	}
	return out
}

// --- Lookup-Dialog -------------------------------------------------------------

const lookupLimit = 100

type lookupView struct {
	From, Field, Title, Query string
	Src                       string // Parameter für die Suche (from+field bzw. object+field)
	Snippet                   string // Textbaustein <Object>:<code>: die Wahl fügt dessen Text ein (snippets.go)
	Columns                   []metamodel.FieldDefinition
	Rows                      []lookupRow
	More                      bool
}

type lookupRow struct {
	Value, Label string
	Cells        []string
}

// GET /lookup?from=<Object>&field=<Feld>[&q=<Suche>][&rows=1]
// GET /lookup?object=<Object>&field=<Eingabefeld>[&q=…][&rows=1]
//
// Die zweite Form sucht einen Datensatz eines beliebigen Objects (Verweis-Tags
// im TagEditor): Übernommen wird die id, angezeigt das TitleField. field ist
// dann der Name des Eingabefelds, z. B. v.RENTAL_OBJECT.
//
// Das Nachschlage-Object kommt aus dem Metamodell des Felds – nicht aus der
// URL. Gelesen wird über dessen list-Action; der Dispatcher prüft die
// Berechtigung. Lookups dürfen Modulgrenzen überschreiten (z. B. Buchungskreise
// aus iam), aber nur lesend über die Actions des Ziels.
func (s *server) lookup(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, field, object := q.Get("from"), q.Get("field"), q.Get("object")
	var lk *metamodel.Lookup
	srcParams := url.Values{"field": {field}}
	if object != "" {
		if !objectRe.MatchString(object) || !inputNameRe.MatchString(field) {
			s.fail(w, r, fmt.Errorf("%w: object und field erwartet", sdk.ErrInvalidArgument))
			return
		}
		lk = &metamodel.Lookup{Object: object, ValueField: "id"}
		srcParams.Set("object", object)
	} else {
		if !objectRe.MatchString(from) || !keyRe.MatchString(field) {
			s.fail(w, r, fmt.Errorf("%w: from und field erwartet", sdk.ErrInvalidArgument))
			return
		}
		src, err := s.definition(r, from)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		// Auch Felder eigener Aktionen (ActionOnly) – die stehen nur in ActionDef.
		fields := src.ActionDef.Fields
		if len(fields) == 0 {
			fields = src.Def.Fields
		}
		i := slices.IndexFunc(fields, func(f metamodel.FieldDefinition) bool { return f.Key == field && f.Lookup != nil })
		// Zusatzfelder der Maske einer Aktion (FormState.Extra, z. B. Parameter
		// eines Berichts): aus der Maske der Aktion (_action, _id des Formulars).
		if name := q.Get("_action"); i < 0 && name != "" {
			if act := src.custom(name); act != nil {
				values := map[string]string{}
				for k, v := range q {
					if !strings.HasPrefix(k, "_") && len(v) > 0 {
						values[k] = strings.TrimSpace(v[0])
					}
				}
				if st := s.actionState(r, src, act, q.Get("_id"), values); st != nil {
					fields = st.Extra
					i = slices.IndexFunc(fields, func(f metamodel.FieldDefinition) bool { return f.Key == field && f.Lookup != nil })
					srcParams.Set("_action", name)
					srcParams.Set("_id", q.Get("_id"))
				}
			}
		}
		if i < 0 {
			s.fail(w, r, fmt.Errorf("%w: %s.%s ist kein Lookup-Feld", sdk.ErrNotFound, from, field))
			return
		}
		// Variante nach dem Wert eines anderen Formularfelds (Lookup.By)
		l := *fields[i].Lookup.For(func(k string) string { return strings.TrimSpace(q.Get(k)) })
		lk = &l
		srcParams.Set("from", from)
	}
	tgt, err := s.definition(r, lk.Object)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if object != "" && tgt.Def.TitleField != "" {
		lk.LabelFields = []string{tgt.Def.TitleField}
	}
	// resolve=1 (seit 0.65.0): nur der Text zum eingetippten Wert des Felds – die
	// Maske zeigt ihn neben der Eingabe; unbekannte Werte meldet sie sofort.
	if q.Get("resolve") == "1" {
		v := strings.TrimSpace(q.Get(field))
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if v == "" {
			return
		}
		t, ok := s.resolveLabel(r, tgt, lk, v, from, q)
		if !ok {
			w.Header().Set("X-Lookup-Unknown", "1")
			t = s.T(r, "core.lookup.unknown", tgt.Def.Title)
		}
		_, _ = io.WriteString(w, t)
		return
	}
	act, err := need(tgt, metamodel.KindList)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	search := strings.TrimSpace(q.Get("q"))
	query := map[string]any{}
	if search != "" {
		query["q"] = search
	}
	// Filter aus dem Formular (Lookup.Filters); die aufgelösten Werte wandern
	// als filter.<feld> mit, damit die Suche im Dialog sie behält.
	for target, src := range lk.Filters {
		v := q.Get("filter." + target)
		if v == "" {
			v = s.filterValue(r, from, src, q)
		}
		if v != "" {
			query[target] = v
			srcParams.Set("filter."+target, v)
		}
	}
	resp, err := s.call(r, tgt.Object, act.Name, map[string]any{"query": query})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	recs, err := records(resp.Payload)
	if err != nil {
		s.fail(w, r, err)
		return
	}

	lv := lookupView{From: from, Field: field, Title: tgt.Def.Title, Query: search, Columns: lookupColumns(tgt.Def, lk)}
	if sn := q.Get("snippet"); sn != "" && snippetRe.MatchString(sn) {
		lv.Snippet = sn
		srcParams.Set("snippet", sn)
	}
	lv.Src = srcParams.Encode()
	needle := strings.ToLower(search)
	for _, rec := range recs {
		row := lookupRow{Value: scalar(rec[lk.ValueField])}
		if row.Value == "" && object != "" {
			row.Value = recordID(rec) // Objects ohne fachliche id
		}
		var labels []string
		for _, k := range lk.LabelFields {
			if v := rec[k]; v != nil && scalar(v) != "" {
				labels = append(labels, scalar(v))
			}
		}
		row.Label = strings.Join(labels, " ")
		if row.Label == "" {
			row.Label = row.Value
		}
		for _, f := range lv.Columns {
			row.Cells = append(row.Cells, displayValue(rec, f))
		}
		// Unterstützt das Ziel keine Suche (q), filtert der WebServer selbst.
		if needle != "" && !strings.Contains(strings.ToLower(strings.Join(row.Cells, " ")+" "+row.Label), needle) {
			continue
		}
		if len(lv.Rows) == lookupLimit {
			lv.More = true
			break
		}
		lv.Rows = append(lv.Rows, row)
	}
	fragment := "lookup"
	if q.Get("rows") == "1" {
		fragment = "lookup-rows"
	}
	s.render(w, r, http.StatusOK, fragment, lv, tgt.Def.Title, "")
}

// lookupColumns: Columns des Lookups, sonst listable Felder des Ziels.
func lookupColumns(d metamodel.ObjectDefinition, lk *metamodel.Lookup) []metamodel.FieldDefinition {
	var out []metamodel.FieldDefinition
	for _, f := range d.Fields {
		if (len(lk.Columns) == 0 && f.Listable) || slices.Contains(lk.Columns, f.Key) {
			out = append(out, f)
		}
	}
	return out
}

// sectionCtx sind die Daten des Blocks detail-section.
type sectionCtx struct {
	View    view
	Section sectionView
}

// relRow sind die Daten des Blocks relation-row.
type relRow struct {
	Rel relationView
	Row record
	ID  string
}

// filterValue löst die Quelle eines Lookup-Filters auf: "feld" ist ein Feld
// des Formulars, "feld.zielfeld" das Feld des Datensatzes, auf den das
// Lookup-Feld feld des Formulars zeigt (z. B. draft_id.company_code_id),
// "=wert" ein fester Wert.
func (s *server) filterValue(r *http.Request, from, src string, q url.Values) string {
	if v, ok := strings.CutPrefix(src, "="); ok { // fester Wert, z. B. "=false"
		return v
	}
	field, remote, nested := strings.Cut(src, ".")
	v := strings.TrimSpace(q.Get(field))
	if !nested || v == "" || from == "" {
		return v
	}
	def, err := s.definition(r, from)
	if err != nil {
		return ""
	}
	i := slices.IndexFunc(def.Def.Fields, func(f metamodel.FieldDefinition) bool { return f.Key == field && f.Lookup != nil })
	if i < 0 {
		return ""
	}
	lk := def.Def.Fields[i].Lookup
	tgt, err := s.targetDef(r, lk.Object)
	if err != nil {
		return ""
	}
	rec, err := s.fetchRecord(r, tgt, v)
	if err != nil {
		// Zusammengesetzter Schlüssel (z. B. Buchungskreis|Code): den Datensatz in der
		// Liste des Ziels suchen – mit den Filtern des Lookups (z. B. Buchungskreis).
		if rec = s.findByValue(r, tgt, lk, v, from, q); rec == nil {
			return ""
		}
	}
	return scalar(rec[remote])
}

// findByValue: Datensatz des Lookup-Ziels mit ValueField = v aus dessen Liste.
func (s *server) findByValue(r *http.Request, tgt objectCtx, lk *metamodel.Lookup, v, from string, q url.Values) record {
	act, err := need(tgt, metamodel.KindList)
	if err != nil {
		return nil
	}
	query := map[string]any{}
	for target, src := range lk.Filters {
		if !strings.Contains(src, ".") { // keine weitere Verschachtelung
			if fv := s.filterValue(r, from, src, q); fv != "" {
				query[target] = fv
			}
		}
	}
	resp, err := s.call(r, tgt.Object, act.Name, map[string]any{"query": query})
	if err != nil {
		return nil
	}
	recs, _ := records(resp.Payload)
	for _, rec := range recs {
		if scalar(rec[lk.ValueField]) == v {
			return rec
		}
	}
	return nil
}

// relationLink: Werte, über die das Unter-Object am Master hängt.
func (s *server) relationLink(r *http.Request, oc objectCtx, id string, rel *metamodel.Relation) (map[string]string, error) {
	if len(rel.Match) == 0 {
		return map[string]string{rel.ForeignKey: id}, nil
	}
	act, err := need(oc, metamodel.KindItem)
	if err != nil {
		return nil, err
	}
	resp, err := s.call(r, oc.Object, act.Name, map[string]any{"id": id})
	if err != nil {
		return nil, err
	}
	master := asRecord(resp.Payload)
	out := map[string]string{}
	for child, field := range rel.Match {
		out[child] = scalar(master[field])
	}
	return out, nil
}
