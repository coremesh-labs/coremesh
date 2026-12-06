package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/mail"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coremesh-labs/coremesh/pkg/sdk"
	"github.com/coremesh-labs/coremesh/pkg/sdk/metamodel"
	"github.com/coremesh-labs/coremesh/pkg/sdk/qrcode"
)

// Payload-Konventionen zwischen WebServer und Fachmodulen (siehe README.md):
//
//	list    {"query": {<URL-Parameter>}}      → [record…] oder {"items": [record…]}
//	item    {"id": "<id>"}                    → record
//	create  {"data": {<Felder>}}              → record (mit "id")
//	update  {"id": "<id>", "data": {<Felder>}} → record
//	expire      {"id": "<id>", "valid_to": "JJJJ-MM-TT"} → record (Typ timeslice)
//	deactivate  {"id": "<id>"}                    → record (Typ status)
//	custom  {"id"?: "<id>", "data": {<Felder>}} → beliebig; "message" wird angezeigt
//
// Ein record ist ein JSON-Objekt. "_id" identifiziert ihn (bei Zeitscheiben inkl.
// Beginndatum, z. B. "4711|2026-01-01"); fehlt "_id", gilt "id". "id" ist der
// fachliche Schlüssel, auf den Verweise zeigen (z. B. bp_id eines Unter-Objects).

// record ist ein Datensatz eines Business-Objects.
type record map[string]any

func recordID(r record) string {
	for _, k := range []string{"_id", "id"} {
		if v, ok := r[k]; ok && v != nil {
			return scalar(v)
		}
	}
	return ""
}

// businessKey ist der fachliche Schlüssel ("id"), auf den andere Datensätze
// verweisen – bei Zeitscheiben ohne Beginndatum. Fehlt er, die Datensatz-ID.
func businessKey(r record) string {
	if v, ok := r["id"]; ok && v != nil {
		return scalar(v)
	}
	return recordID(r)
}

// records liest die Antwort einer list-Action.
func records(payload any) ([]record, error) {
	var items []any
	switch p := payload.(type) {
	case nil:
		return nil, nil
	case []any:
		items = p
	case map[string]any:
		list, ok := p["items"].([]any)
		if !ok {
			return nil, fmt.Errorf("list-Antwort: Liste oder {\"items\": [...]} erwartet")
		}
		items = list
	default:
		return nil, fmt.Errorf("list-Antwort: unerwarteter Typ %T", payload)
	}
	out := make([]record, 0, len(items))
	for i, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("list-Antwort: Eintrag %d ist kein Objekt", i)
		}
		out = append(out, m)
	}
	return out, nil
}

// asRecord liest die Antwort einer item/create/update-Action.
func asRecord(payload any) record {
	if m, ok := payload.(map[string]any); ok {
		return m
	}
	return record{}
}

// queryParams übernimmt alle URL-Parameter: einfache als String, mehrfache als Liste.
func queryParams(q url.Values) map[string]any {
	out := make(map[string]any, len(q))
	for k, v := range q {
		if len(v) == 1 {
			out[k] = v[0]
		} else {
			out[k] = slices.Clone(v)
		}
	}
	return out
}

// parseFields wandelt Formulardaten anhand des Metamodells in typisierte
// Werte. Nur Felder mit Editable: true werden übernommen – alles andere im
// Formular wird ignoriert (kein Mass Assignment). raw enthält die
// Eingaben für das erneute Anzeigen des Formulars, errs die Feldfehler.
func parseFields(d metamodel.ObjectDefinition, form url.Values) (data map[string]any, raw, errs map[string]string) {
	data, raw, errs = map[string]any{}, map[string]string{}, map[string]string{}
	for _, f := range d.Fields {
		if !f.Editable {
			continue
		}
		if f.Type == metamodel.TypeFile {
			continue // liest runAction aus dem Multipart-Formular
		}
		v := strings.TrimSpace(form.Get(f.Key))
		if f.Multiple {
			v = joinValues(form[f.Key])
		}
		raw[f.Key] = v

		if f.Type == metamodel.TypeBoolean {
			data[f.Key] = v != "" // Checkbox: fehlt = false
			continue
		}
		if v == "" {
			if f.Required {
				errs[f.Key] = "core.validation.required"
			}
			data[f.Key] = nil
			continue
		}
		switch f.Type {
		case metamodel.TypeNumber:
			n, err := strconv.ParseFloat(strings.ReplaceAll(v, ",", "."), 64)
			if err != nil {
				errs[f.Key] = "core.validation.number"
				continue
			}
			data[f.Key] = n
		case metamodel.TypeEmail:
			if a, err := mail.ParseAddress(v); err != nil || a.Address != v {
				errs[f.Key] = "core.validation.email"
				continue
			}
			data[f.Key] = v
		case metamodel.TypeDate:
			if _, err := time.Parse(time.DateOnly, v); err != nil {
				errs[f.Key] = "core.validation.date"
				continue
			}
			data[f.Key] = v
		case metamodel.TypeSelect:
			// Ohne feste Werte kommen die Auswahlwerte aus FormState (je nach
			// Datensatz, z. B. Schritt eines Workflows) – dann prüft das Modul.
			valid := func(x string) bool {
				return slices.ContainsFunc(f.Options, func(o metamodel.Option) bool { return o.Value == x })
			}
			if len(f.Options) > 0 && (!f.Multiple && !valid(v) || f.Multiple && slices.ContainsFunc(strings.Split(v, ","), func(x string) bool { return !valid(x) })) {
				errs[f.Key] = "core.validation.option"
				continue
			}
			data[f.Key] = v
		default:
			data[f.Key] = v
		}
	}
	return data, raw, errs
}

// --- View-Modelle für die Templates ---------------------------------------

// objectCtx ist ein Business-Object mit Metamodell und den Actions je Kind.
type objectCtx struct {
	tr func(key string, args ...any) string // Framework-Texte in der Sprache der Anfrage (siehe T)

	Module    string // Namensraum des Moduls
	Object    string
	URL       string                             // /m/{module}/{object}
	ActionURL string                             // /action/{module}/{object}
	Def       metamodel.ObjectDefinition         // ohne Felder nur für Aktionen (ActionOnly) bzw. Filter (FilterOnly)
	FilterDef []metamodel.FieldDefinition        // Felder nur für die Filterleiste (FilterOnly)
	ActionDef metamodel.ObjectDefinition         // mit ihnen: Formulare eigener Aktionen
	Has       map[string]*metamodel.ActionConfig // Kind → Action (list, item, create, update, delete)
	Display   []displayRule                      // Darstellungsregeln des Benutzers (display.go)
	Custom    []metamodel.ActionConfig           // Kind custom
	Denied    map[string]bool                    // Kinds bzw. custom-Namen ohne Berechtigung
}

func newObjectCtx(module, object string, d metamodel.ObjectDefinition) objectCtx {
	full := d
	var filterOnly []metamodel.FieldDefinition
	d.Fields = slices.DeleteFunc(slices.Clone(d.Fields), func(f metamodel.FieldDefinition) bool {
		if f.FilterOnly {
			filterOnly = append(filterOnly, f)
		}
		return f.ActionOnly || f.FilterOnly
	})
	oc := objectCtx{Module: module, Object: object, URL: moduleURL(module, object), ActionURL: actionURL(module, object),
		Def: d, FilterDef: filterOnly, ActionDef: full, Has: map[string]*metamodel.ActionConfig{}}
	for i := range d.Actions {
		a := &d.Actions[i]
		if a.Kind == metamodel.KindCustom {
			oc.Custom = append(oc.Custom, *a)
		} else if _, dup := oc.Has[string(a.Kind)]; !dup {
			oc.Has[string(a.Kind)] = a
		}
	}
	return oc
}

// withRequires entfernt Aktionen, deren benötigte Objects anderer Module
// (ActionConfig.Requires) nicht registriert sind oder nicht laufen bzw. deren
// Ausschluss-Objects (Unless, seit 0.74.0) registriert sind, und (seit
// 0.73.1) Abschnitte mit dem Unter-Object eines anderen Moduls (Relation.Module),
// wenn es das Object nicht gibt – etwa Zähler am Vertrag in einer Ausprägung ohne
// techobj. Fehlt nur die Berechtigung, bleibt der Abschnitt mit seinem Hinweis.
func (s *server) withRequires(r *http.Request, oc objectCtx) objectCtx {
	known := map[string]bool{}
	ok := func(object string) bool {
		if v, seen := known[object]; seen {
			return v
		}
		resp, err := s.call(r, sdk.ObjectCatalog, "GetDefinition", map[string]any{"object": object})
		var def struct {
			Definition metamodel.ObjectDefinition `json:"definition"`
			Available  bool                       `json:"available"`
		}
		known[object] = err == nil && sdk.Decode(resp.Payload, &def) == nil && def.Available && def.Definition.Name == object
		return known[object]
	}
	var custom []metamodel.ActionConfig
	for _, a := range oc.Custom {
		if !slices.ContainsFunc(a.Requires, func(o string) bool { return !ok(o) }) &&
			!slices.ContainsFunc(a.Unless, func(o string) bool { return registered(r, s, o) }) {
			custom = append(custom, a)
		}
	}
	oc.Custom = custom
	var sections []metamodel.SectionDefinition
	for _, sd := range oc.Def.Sections {
		if sd.Relation != nil && sd.Relation.Module != "" && !registered(r, s, sd.Relation.Object) {
			continue
		}
		sections = append(sections, sd)
	}
	if len(sections) != len(oc.Def.Sections) {
		oc.Def.Sections = sections
	}
	return oc
}

// registered: Gibt es das Object im Katalog (gleich, ob es gerade läuft)?
func registered(r *http.Request, s *server, object string) bool {
	resp, err := s.call(r, sdk.ObjectCatalog, "GetDefinition", map[string]any{"object": object})
	var def struct {
		Definition metamodel.ObjectDefinition `json:"definition"`
	}
	return err == nil && sdk.Decode(resp.Payload, &def) == nil && def.Definition.Name == object
}

// visibleFor entfernt Actions, die der Benutzer nicht aufrufen darf – die
// Buttons erscheinen dann nicht. Verbindlich prüft der Dispatcher.
func (oc objectCtx) visibleFor(u *user) objectCtx {
	if u == nil {
		return oc
	}
	has, denied := map[string]*metamodel.ActionConfig{}, map[string]bool{}
	for kind, a := range oc.Has {
		if u.Can(oc.Object, a.Name) {
			has[kind] = a
		} else {
			denied[kind] = true
		}
	}
	var custom []metamodel.ActionConfig
	for _, a := range oc.Custom {
		if u.Can(oc.Object, a.Name) {
			custom = append(custom, a)
		} else {
			denied["custom:"+a.Name] = true
		}
	}
	oc.Denied = denied
	oc.Has, oc.Custom = has, custom
	return oc
}

// ObjectActions sind die custom-Actions der Übersicht, RecordActions die der
// Detailansicht (ActionConfig.Record).
func (oc objectCtx) ObjectActions() []metamodel.ActionConfig { return oc.customs(false) }
func (oc objectCtx) RecordActions() []metamodel.ActionConfig { return oc.customs(true) }

// BulkActions (seit 0.55.0): Aktionen am Datensatz, die auch für mehrere angekreuzte
// Zeilen laufen (ActionConfig.Bulk; seit 0.59.0 auch mit Feldern – ein Formular für alle).
func (oc objectCtx) BulkActions() []metamodel.ActionConfig {
	var out []metamodel.ActionConfig
	for _, a := range oc.customs(true) {
		if a.Bulk {
			out = append(out, a)
		}
	}
	return out
}

func (oc objectCtx) customs(record bool) []metamodel.ActionConfig {
	var out []metamodel.ActionConfig
	for _, a := range oc.Custom {
		if a.Record == record {
			out = append(out, a)
		}
	}
	return out
}

func (oc objectCtx) custom(name string) *metamodel.ActionConfig {
	for i := range oc.Custom {
		if oc.Custom[i].Name == name {
			return &oc.Custom[i]
		}
	}
	return nil
}

// view ist das Datenmodell aller Fragmente.
type view struct {
	objectCtx
	Rows   []record
	Record record

	// Formulare
	Mode          string // create | edit | action
	Modal         bool   // im Dialog (HTMX) oder als eigene Seite
	FormTitle     string
	FormAction    string
	Target        string // HTMX-Ziel der Antwort (edit)
	ViewParam     string // row | detail – wohin die Antwort von update gehört
	CancelURL     string
	ActionID      string   // id für custom-Actions
	BulkIDs       []string // Sammelaktion mit Feldern (seit 0.59.0): angekreuzte Zeilen
	RowRef        string   // seit 0.54.0: Aktion aus einer Listenzeile (dom-id) – danach nur die Zeile neu
	SectionRef    string   // seit 0.54.0: aus einem Abschnitt (element-id) – danach nur der Abschnitt neu
	FormFields    []fieldCtx
	FormError     string
	Filter        map[string]string      // Liste: aktive Filter (q und ObjectDefinition.Filters)
	FilterBar     []filterField          // Liste: Felder der Filterleiste
	ListURL       string                 // Liste: URL mit den aktiven Filtern (Neuladen)
	FormMessage   string                 // Hinweis der Maske (FormState)
	FormLinks     []metamodel.FormLink   // Links der Maske (FormState, neues Fenster)
	InlineButtons []inlineButton         // Aktionsabschnitt: weitere Aktionen als Knöpfe
	HideButtons   []string               // Knöpfe, die die Maske ausblendet (FormState.HideButtons)
	FormButtons   []metamodel.FormButton // Knöpfe zum Absenden aus der Maske (FormState.Buttons)
	FormStateURL  string                 // Neuauswertung der Maske (leer = statisch)
	History       bool                   // Liste inkl. beendeter / inaktiver Einträge (?includeHistory=true)

	// Ende-Dialog (Lebenszyklus): timeslice → Datum, status → Bestätigung
	EndKind   string // timeslice | status
	EndDate   string // vorgeschlagenes/eingegebenes Enddatum (nie automatisch heute)
	EndMin    string // frühestes Enddatum (gültig ab)
	EndSubmit string // Text des Buttons, wenn die Ende-Action einen eigenen Text hat
	Locked    string // _lock: feste Felder (Komma-Liste), wandert im Formular mit
	Access    string // _access: Feldberechtigungen des Datensatzes (fieldaccess.go)

	// Ergebnisse
	Action metamodel.ActionConfig
	Result any
	// ResultTable: Tabelle im Ergebnis einer Aktion ({"table": {"columns", "rows"}}).
	ResultTable *resultTable
	// Downloads: Dateien im Ergebnis ({"download": Content} und/oder
	// {"downloads": [Content, …]}), je ein Link zum Speichern.
	Downloads []*download
	// QRCodes (seit 0.51.0): QR-Codes im Ergebnis ({"qr": [{"text", "caption"}]}),
	// als SVG erzeugt – z. B. eine Telefonnummer oder eine vCard fürs Handy.
	QRCodes []*qrImage
	// CopyFields (seit 0.53.0): Werte untereinander mit Knopf „Kopieren“
	// ({"copy": [{"label", "value", "copy"}]}; copy leer = value), z. B. eine Überweisung.
	CopyFields []copyField
	// Blocks (seit 0.75.0): mehrere gleichartige Ergebnisse untereinander, je Block
	// Überschrift, Hinweis, QR-Codes und Kopierfelder nebeneinander
	// ({"blocks": [{"title", "note", "qr": […], "copy": […]}]}) – z. B. eine Zahlungsliste.
	Blocks []*resultBlock
	// Report: Seite eines Berichts (Object ohne Übersicht) – Maske und Ergebnis auf einer Seite.
	Report  bool
	Message string
	Toast   *toast
}

// ID ist die id des aktuellen Datensatzes.
func (v view) ID() string { return recordID(v.Record) }

// Row liefert die Sicht auf eine Tabellenzeile.
func (v view) Row(r record) view {
	v.Record = r
	return v
}

// PreviewURL (seit 0.71.0): Dialog „Ansehen“ in der Übersicht (SectionDefinition.ListPreview);
// leer = nicht angeboten bzw. am Datensatz ausgeblendet.
func (v view) PreviewURL() string {
	hidden := markerList(v.Record, "_hidden_sections")
	for _, s := range v.Def.Sections {
		if s.Viewer && s.ListPreview && !hidden[s.Key] {
			id := businessKey(v.Record)
			u := "/preview/" + v.Object + "/" + pathEscape(id)
			if t := v.RecordTitle(); t != "" {
				u += "?title=" + url.QueryEscape(t)
			}
			return u
		}
	}
	return ""
}

type toast struct {
	Level   string // success | warning | error
	Message string
}

// fieldCtx ist ein Formularfeld mit Wert und Fehler.
type fieldCtx struct {
	Field     metamodel.FieldDefinition
	Type      string
	InputType string
	Value     string
	Error     string
	ReadOnly  bool
	Hidden    bool   // festes Feld (z. B. Fremdschlüssel im Master-Detail), als type=hidden
	Object    string // Object des Formulars (Lookup-Dialog: /lookup?from=…)
	Label     string // lesbarer Text eines Lookup-Werts
	Trigger   string // URL der Neuauswertung, wenn das Feld die Maske beeinflusst
}

var inputTypes = map[metamodel.FieldType]string{
	metamodel.TypeText: "text", metamodel.TypeEmail: "email", metamodel.TypeNumber: "number", metamodel.TypeDate: "date",
	metamodel.TypePassword: "password", metamodel.TypeFile: "file",
}

// buildFields erstellt die Formularfelder. create/action zeigen nur
// bearbeitbare Felder; edit zeigt alle, nicht bearbeitbare schreibgeschützt.
//
// formOpts: labels sind die lesbaren Texte der Lookup-Felder (aus "_labels"),
// locked die Felder, die als verstecktes Feld fest mitgehen – etwa der
// Fremdschlüssel eines Unter-Objects in der Master-Detail-Ansicht.
func buildFields(d metamodel.ObjectDefinition, mode string, values, errs map[string]string, opts formOpts) []fieldCtx {
	var out []fieldCtx
	for _, f := range d.Fields {
		if !f.Editable && mode != "edit" && !opts.locked[f.Key] {
			continue
		}
		it := inputTypes[f.Type]
		if it == "" {
			it = "text"
		}
		out = append(out, fieldCtx{
			Field: f, Type: string(f.Type), InputType: it, Object: d.Name,
			Value: values[f.Key], Error: errs[f.Key], ReadOnly: !f.Editable || opts.readonly[f.Key],
			Hidden: opts.locked[f.Key], Label: opts.labels[f.Key],
			Trigger: triggerURL(f, opts.trigger),
		})
	}
	return out
}

type formOpts struct {
	labels   map[string]string
	locked   map[string]bool
	readonly map[string]bool // von der Maske schreibgeschützt
	trigger  string          // URL der Neuauswertung (formStateURL)
}

// lockedFields liest _lock (Komma-Liste von Feld-Keys) aus Query oder Formular.
func lockedFields(d metamodel.ObjectDefinition, raw string) (map[string]bool, string) {
	locked := map[string]bool{}
	var keys []string
	for _, k := range strings.Split(raw, ",") {
		k = strings.TrimSpace(k)
		if slices.ContainsFunc(d.Fields, func(f metamodel.FieldDefinition) bool { return f.Key == k }) && !locked[k] {
			locked[k] = true
			keys = append(keys, k)
		}
	}
	return locked, strings.Join(keys, ",")
}

// labelsOf liest "_labels" eines Datensatzes.
func labelsOf(rec record) map[string]string {
	out := map[string]string{}
	if m, ok := rec["_labels"].(map[string]any); ok {
		for k, v := range m {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
	}
	return out
}

// actionFields beschränkt das Formular einer custom-Action auf ActionConfig.Fields
// (in deren Reihenfolge); ohne Angabe bleiben alle Felder.
func actionFields(all []fieldCtx, keys []string) []fieldCtx {
	if len(keys) == 0 {
		return all
	}
	var out []fieldCtx
	for _, k := range keys {
		for _, f := range all {
			if f.Field.Key == k {
				out = append(out, f)
			}
		}
	}
	return out
}

// actionDef: das Metamodell mit nur den Feldern einer custom-Action (Auswertung des Formulars).
func actionDef(d metamodel.ObjectDefinition, keys []string) metamodel.ObjectDefinition {
	if len(keys) == 0 {
		return d
	}
	fields := d.Fields
	d.Fields = nil
	for _, f := range fields {
		if slices.Contains(keys, f.Key) {
			d.Fields = append(d.Fields, f)
		}
	}
	return d
}

// recordActionCtx sind die Daten des Blocks record-action.
type recordActionCtx struct {
	URL, ID, Class string
	Action         metamodel.ActionConfig
	Ref            string // seit 0.54.0: row=<dom-id> | section=<element-id> (nur das neu laden)
}

// RefKey, RefValue: Teile von Ref ("row", "abc").
func (c recordActionCtx) RefKey() string   { k, _, _ := strings.Cut(c.Ref, "="); return k }
func (c recordActionCtx) RefValue() string { _, v, _ := strings.Cut(c.Ref, "="); return v }

// formStateURL: Neuauswertung der Maske ("" = Formular ohne dynamische Maske).
func formStateURL(oc objectCtx) string {
	if !dynamic(oc.Def) {
		return ""
	}
	return oc.URL + "/_form"
}

// triggerURL: Ein Feld löst die Neuauswertung aus, wenn es als Trigger markiert
// ist – oder jedes Feld, wenn das Plugin die Maske bestimmt (FormState).
func triggerURL(f metamodel.FieldDefinition, url string) string {
	if url == "" || !f.Trigger {
		return ""
	}
	return url
}

// FilterFields sind die Felder der Filterleiste der Übersicht (filters.go).
func (v view) FilterFields() []filterField { return v.FilterBar }

// resultTable: Tabelle im Ergebnis einer eigenen Aktion, z. B. ein Tilgungsplan.
type resultTable struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
	// Drill (seit 0.56.0): je Zeile Eingaben des Berichts als JSON („" = keine) –
	// ein Klick auf die Zeile setzt sie in die Maske und führt den Bericht erneut
	// aus, z. B. vom Partner der Liste in sein Partnerkonto.
	Drill []string `json:"-"`
}

// DrillOf: Eingaben der Zeile i (JSON) oder "".
func (t *resultTable) DrillOf(i int) string {
	if t == nil || i < 0 || i >= len(t.Drill) {
		return ""
	}
	return t.Drill[i]
}

// download: Datei im Ergebnis einer Aktion (z. B. CSV), als data:-URL zum Speichern.
type download struct {
	URL      template.URL
	FileName string
}

// downloadsOf liest {"download": {"content" (Base64), "content_type", "file_name"}}
// und die Liste {"downloads": […]} (seit 0.40.5, z. B. PDF und CSV) aus dem Ergebnis.
func downloadsOf(payload any) []*download {
	m, ok := payload.(map[string]any)
	if !ok {
		return nil
	}
	var out []*download
	if d := downloadOf(m["download"]); d != nil {
		out = append(out, d)
	}
	if l, ok := m["downloads"].([]any); ok {
		for _, x := range l {
			if d := downloadOf(x); d != nil {
				out = append(out, d)
			}
		}
	}
	return out
}

// downloadOf: eine Datei {"content" (Base64), "content_type", "file_name"}.
func downloadOf(v any) *download {
	if v == nil {
		return nil
	}
	var c metamodel.Content
	if err := sdk.Decode(v, &c); err != nil || c.Content == "" || c.FileName == "" {
		return nil
	}
	if _, err := base64.StdEncoding.DecodeString(c.Content); err != nil {
		return nil
	}
	typ := c.ContentType
	if !mimeRe.MatchString(typ) {
		typ = "application/octet-stream"
	}
	return &download{URL: template.URL("data:" + typ + ";base64," + c.Content), FileName: path.Base(c.FileName)}
}

var mimeRe = regexp.MustCompile(`^[a-z]+/[a-z0-9.+-]+(; ?charset=[a-zA-Z0-9-]+)?$`)

// reportAction: Object ohne Übersicht mit einer Aktion ohne Datensatz – ein
// Bericht (z. B. GuV): Die Seite des Objects ist die Maske dieser Aktion.
func (oc objectCtx) reportAction() *metamodel.ActionConfig {
	if oc.Has[string(metamodel.KindList)] != nil || oc.Denied[string(metamodel.KindList)] {
		return nil
	}
	for i := range oc.Custom {
		if !oc.Custom[i].Record {
			return &oc.Custom[i]
		}
	}
	return nil
}

// tableOf liest {"table": {"columns": [...], "rows": [[...]]}} aus dem Ergebnis.
func tableOf(payload any) *resultTable {
	m, ok := payload.(map[string]any)
	if !ok || m["table"] == nil {
		return nil
	}
	var raw struct {
		Columns []string         `json:"columns"`
		Rows    [][]any          `json:"rows"`
		Drill   []map[string]any `json:"drill"`
	}
	if err := sdk.Decode(m["table"], &raw); err != nil || len(raw.Columns) == 0 {
		return nil
	}
	t := &resultTable{Columns: raw.Columns}
	for _, r := range raw.Rows {
		row := make([]string, len(r))
		for i, v := range r {
			if v != nil {
				row[i] = fmt.Sprint(v)
			}
		}
		t.Rows = append(t.Rows, row)
	}
	for i := range t.Rows {
		d := ""
		if i < len(raw.Drill) && len(raw.Drill[i]) > 0 {
			vals := map[string]string{}
			for k, v := range raw.Drill[i] {
				if v != nil {
					vals[k] = fmt.Sprint(v)
				}
			}
			if b, err := json.Marshal(vals); err == nil {
				d = string(b)
			}
		}
		t.Drill = append(t.Drill, d)
	}
	return t
}

// HasFile: Das Formular enthält ein Dateifeld (multipart/form-data).
func (v view) HasFile() bool {
	for _, f := range v.FormFields {
		if f.Field.Type == metamodel.TypeFile {
			return true
		}
	}
	return false
}

// SubmitLabel: Text der Schaltfläche einer eingebetteten Aktion (ohne „…“).
func (v view) SubmitLabel() string {
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v.Action.Label), "…"))
}

// inlineButton ist eine weitere Aktion im Aktionsabschnitt.
type inlineButton struct{ Name, URL, Label string }

// inlineButtons: Knöpfe des Aktionsabschnitts zur Aktion act (SectionDefinition.Buttons).
func (oc objectCtx) inlineButtons(act string) []inlineButton {
	var out []inlineButton
	for _, sec := range oc.Def.Sections {
		if sec.Action != act {
			continue
		}
		for _, b := range sec.Buttons {
			if a := oc.custom(b); a != nil {
				out = append(out, inlineButton{Name: b, URL: oc.ActionURL + "/" + b, Label: a.Label})
			}
		}
	}
	return out
}

// visibleButtons: Knöpfe ohne die von der Maske ausgeblendeten.
func visibleButtons(all []inlineButton, hide []string) []inlineButton {
	var out []inlineButton
	for _, b := range all {
		if !slices.Contains(hide, b.Name) {
			out = append(out, b)
		}
	}
	return out
}

// withExtra: Metamodell mit den Zusatzfeldern der Maske (FormState.Extra), als
// bearbeitbare Felder nur für das Formular der Aktion.
func withExtra(d metamodel.ObjectDefinition, st *metamodel.FormState) metamodel.ObjectDefinition {
	if st == nil || len(st.Extra) == 0 {
		return d
	}
	out := d
	out.Fields = append(slices.Clone(d.Fields), st.Extra...)
	for i := len(d.Fields); i < len(out.Fields); i++ {
		out.Fields[i].Editable, out.Fields[i].ActionOnly = true, true
	}
	return out
}

// extraKeys: Schlüssel der Zusatzfelder.
func extraKeys(st *metamodel.FormState) []string {
	if st == nil {
		return nil
	}
	keys := make([]string, len(st.Extra))
	for i, f := range st.Extra {
		keys[i] = f.Key
	}
	return keys
}

// qrImage: QR-Code im Ergebnis einer Aktion.
type qrImage struct {
	SVG     template.HTML
	Caption string
	Text    string
}

// qrCodesOf liest {"qr": [{"text", "caption", "level" (L, M, Q, H; leer = M)}]}.
func qrCodesOf(payload any) []*qrImage {
	m, ok := payload.(map[string]any)
	if !ok {
		return nil
	}
	l, _ := m["qr"].([]any)
	var out []*qrImage
	for _, x := range l {
		var q struct {
			Text, Caption, Level string
		}
		if sdk.Decode(x, &q) != nil || q.Text == "" {
			continue
		}
		level := map[string]qrcode.Level{"L": qrcode.L, "Q": qrcode.Q, "H": qrcode.H}[strings.ToUpper(q.Level)]
		if q.Level == "" || strings.EqualFold(q.Level, "M") {
			level = qrcode.M
		}
		c, err := qrcode.Encode(q.Text, level)
		if err != nil {
			continue
		}
		// SVG aus qrcode: nur Zahlen und feste Attribute – sicher einzubetten.
		out = append(out, &qrImage{SVG: template.HTML(c.SVG(4)), Caption: q.Caption, Text: q.Text})
	}
	return out
}

// resultBlock: ein Block im Ergebnis (Blocks).
type resultBlock struct {
	Title, Note string
	QRCodes     []*qrImage
	CopyFields  []copyField
}

// blocksOf liest {"blocks": [{"title", "note", "qr", "copy"}]} – Blöcke ohne Inhalt entfallen.
func blocksOf(payload any) []*resultBlock {
	m, ok := payload.(map[string]any)
	if !ok {
		return nil
	}
	l, _ := m["blocks"].([]any)
	var out []*resultBlock
	for _, x := range l {
		b, ok := x.(map[string]any)
		if !ok {
			continue
		}
		rb := &resultBlock{Title: strings.TrimSpace(fmt.Sprint(orBlank(b["title"]))), Note: strings.TrimSpace(fmt.Sprint(orBlank(b["note"]))),
			QRCodes: qrCodesOf(b), CopyFields: copyFieldsOf(b)}
		if rb.Title == "" && len(rb.QRCodes) == 0 && len(rb.CopyFields) == 0 {
			continue
		}
		out = append(out, rb)
	}
	return out
}

func orBlank(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// copyField: Bezeichnung, angezeigter Wert und Text für die Zwischenablage.
type copyField struct{ Label, Value, Copy string }

// copyFieldsOf liest {"copy": [{"label", "value", "copy"}]} – Felder ohne Wert entfallen.
func copyFieldsOf(payload any) []copyField {
	m, ok := payload.(map[string]any)
	if !ok {
		return nil
	}
	l, _ := m["copy"].([]any)
	var out []copyField
	for _, x := range l {
		var f struct{ Label, Value, Copy string }
		if sdk.Decode(x, &f) != nil || strings.TrimSpace(f.Value) == "" {
			continue
		}
		if f.Copy == "" {
			f.Copy = f.Value
		}
		out = append(out, copyField{Label: f.Label, Value: f.Value, Copy: f.Copy})
	}
	return out
}
