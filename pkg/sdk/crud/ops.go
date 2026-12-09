package crud

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/coremesh-labs/coremesh/pkg/sdk"
	"github.com/coremesh-labs/coremesh/pkg/sdk/metamodel"
)

// --- Lesen -------------------------------------------------------------------

func (e *Entity) scan(ctx context.Context, cols []string, row []any) (Record, error) {
	rec := Record{}
	for i, c := range cols {
		v, err := Coerce(e.Field(c), row[i])
		if err != nil {
			return nil, err
		}
		rec[c] = v
	}
	// _id identifiziert den Datensatz (bei Zeitscheiben inkl. valid_from). "id"
	// ist der fachliche Schlüssel, auf den Verweise zeigen: die Spalte id, sonst
	// der Schlüssel ohne valid_from (z. B. der Code eines Katalogs).
	rec["_id"] = e.RecordID(rec)
	if e.Field("id") == nil {
		rec["id"] = e.BusinessKey(rec)
	}
	if e.Decorate != nil {
		if err := e.Decorate(ctx, rec); err != nil {
			return nil, err
		}
	}
	return rec, nil
}

// List liefert {"items": […]}: Filter, Suche q, ListScope; standardmäßig nur
// heute gültige bzw. aktive Datensätze (includeHistory=true: alle).
func (e *Entity) List(ctx context.Context, payload any) (sdk.Response, error) {
	query := listQuery(payload)
	cols := e.Columns()
	where, args, none, ac, err := e.listWhere(ctx, query)
	if err != nil {
		return sdk.Response{}, err
	}
	if none {
		return sdk.Response{Payload: map[string]any{"items": []any{}}}, nil
	}
	sql := "SELECT " + strings.Join(cols, ", ") + " FROM " + e.Table
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	if keys, ok := query[rankKey].([]any); ok && len(keys) > 0 {
		// Rangfolge der Suche: Position des Schlüssels in ",k1,k2,…,"
		var b strings.Builder
		b.WriteString(",")
		for _, k := range keys {
			b.WriteString(Str(k) + ",")
		}
		sql += " ORDER BY instr(?, ',' || " + e.Keys[0] + " || ',')"
		args = append(args, b.String())
		ctx = withSearchQuery(ctx, Str(query["q"]))
	} else if e.Order != "" {
		sql += " ORDER BY " + e.Order
	}
	res, err := e.DB().Query(ctx, sql, args...)
	if err != nil {
		return sdk.Response{}, err
	}
	recs := make([]Record, 0, len(res.Rows))
	for _, r := range res.Rows {
		rec, err := e.scan(ctx, cols, r)
		if err != nil {
			return sdk.Response{}, err
		}
		recs = append(recs, rec)
	}
	if err := e.WithLabels(ctx, recs...); err != nil {
		return sdk.Response{}, err
	}
	e.hideMerge(recs)
	items := make([]any, len(recs))
	for i, r := range recs {
		ac.filter(r)
		items[i] = r
	}
	return sdk.Response{Payload: map[string]any{"items": items}}, nil
}

// listWhere sind die Bedingungen von list (und ReadList): Filter, Suche q,
// Gültigkeit, ListScope und Leserechte. none: ListScope schließt alles aus.
func (e *Entity) listWhere(ctx context.Context, query map[string]any) (where []string, args []any, none bool, ac *accessCheck, err error) {
	for _, f := range e.Filters {
		if v, ok := query[f]; ok && Str(v) != "" {
			if fx := e.FilterCtx[f]; fx != nil {
				w, a, err := fx(ctx, v)
				if err != nil {
					return nil, nil, false, nil, err
				}
				where, args = append(where, w), append(args, a...)
				continue
			}
			if fx := e.FilterExpr[f]; fx != nil {
				w, a := fx(v)
				where, args = append(where, w), append(args, a...)
				continue
			}
			where, args = append(where, f+" = ?"), append(args, e.filterArg(f, v))
		}
	}
	if !IncludeHistory(query) {
		if e.TimeSlice {
			where, args = append(where, "valid_from <= ? AND valid_to >= ?"), append(args, Today(), Today())
		}
		if e.StatusField != "" {
			active, _ := e.statusValues()
			where, args = append(where, e.StatusField+" = ?"), append(args, active)
		}
	}
	if q := Str(query["q"]); q != "" && e.SearchRank != nil {
		keys, ok := query[rankKey].([]any)
		if !ok {
			if keys, err = e.SearchRank(ctx, q); err != nil {
				return nil, nil, false, nil, err
			}
			query[rankKey] = keys
		}
		if len(keys) == 0 {
			return nil, nil, true, nil, nil
		}
		where = append(where, e.Keys[0]+" IN ("+strings.TrimSuffix(strings.Repeat("?, ", len(keys)), ", ")+")")
		args = append(args, keys...)
	} else if q := Str(query["q"]); q != "" && len(e.Search) > 0 {
		var ors []string
		for _, c := range e.Search {
			ors, args = append(ors, foldSQL(c)+" LIKE ?"), append(args, "%"+foldText(q)+"%")
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}
	if e.ListScope != nil {
		w, a, none, err := e.ListScope(ctx)
		if err != nil || none {
			return nil, nil, none, nil, err
		}
		if w != "" {
			where, args = append(where, w), append(args, a...)
		}
	}
	if ac, err = e.accessCheck(ctx); err != nil {
		return nil, nil, false, nil, err
	}
	if w, a := ac.scope(); w != "" {
		where, args = append(where, w), append(args, a...)
	}
	return where, args, false, ac, nil
}

// Load liest einen Datensatz über seinen Schlüssel (oder sdk.ErrNotFound).
// Fehlt bei Zeitscheiben valid_from, gilt die heute gültige, sonst die jüngste.
func (e *Entity) Load(ctx context.Context, key Record) (Record, error) {
	cols := e.Columns()
	w, args := e.keyWhere(key)
	sql := "SELECT " + strings.Join(cols, ", ") + " FROM " + e.Table + " WHERE " + w
	if _, full := key["valid_from"]; e.TimeSlice && !full {
		sql += " ORDER BY CASE WHEN valid_from <= ? AND valid_to >= ? THEN 1 ELSE 0 END DESC, valid_from DESC LIMIT 1"
		args = append(args, Today(), Today())
	}
	res, err := e.DB().Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	if len(res.Rows) == 0 {
		return nil, fmt.Errorf("%w: %s %s", sdk.ErrNotFound, e.Title, e.RecordID(key))
	}
	return e.scan(ctx, cols, res.Rows[0])
}

// Get liefert einen Datensatz ({"id": …}).
func (e *Entity) Get(ctx context.Context, payload any) (sdk.Response, error) {
	key, err := e.ParseID(idOf(payload))
	if err != nil {
		return sdk.Response{}, err
	}
	rec, err := e.Load(ctx, key)
	if err != nil {
		return sdk.Response{}, err
	}
	ac, err := e.checkReadable(ctx, rec)
	if err != nil {
		return sdk.Response{}, err
	}
	if e.CheckRecord != nil {
		if err := e.CheckRecord(ctx, "get", rec); err != nil {
			return sdk.Response{}, err
		}
	}
	if err := e.WithLabels(ctx, rec); err != nil {
		return sdk.Response{}, err
	}
	if e.mergeable() {
		if prev, err := e.previousSlice(ctx, rec); err != nil || prev == nil || !e.sameSlice(prev, rec) {
			rec["_hidden_actions"] = addHidden(rec["_hidden_actions"], MergeAction)
		}
	}
	ac.filter(rec)
	return sdk.Response{Payload: rec}, nil
}

// --- Schreiben ---------------------------------------------------------------

// Input übernimmt die bekannten Felder aus {"data": {...}} (oder dem Payload selbst).
func (e *Entity) Input(payload any) (Record, error) {
	m, _ := payload.(map[string]any)
	data, ok := m["data"].(map[string]any)
	if !ok {
		data = m
	}
	rec := Record{}
	for i := range e.Fields {
		f := &e.Fields[i]
		v, present := data[f.Key]
		if !present || f.ReadOnly || f.ActionOnly || f.FilterOnly {
			continue
		}
		if f.Virtual {
			rec[f.Key] = v // roh, verarbeitet der Hook
			continue
		}
		cv, err := Coerce(f, v)
		if err != nil {
			return nil, err
		}
		rec[f.Key] = cv
	}
	return rec, nil
}

// Check: Pflichtfelder, Booleans, Zeitscheibe, Überschneidung, Verweise, Validate-Hook.
func (e *Entity) Check(ctx context.Context, rec, old Record) error {
	for _, f := range e.Fields {
		if f.Virtual || f.ReadOnly || f.ActionOnly || f.FilterOnly {
			continue
		}
		if f.Type == metamodel.TypeBoolean && rec[f.Key] == nil {
			rec[f.Key] = false
		}
	}
	if e.TimeSlice {
		if rec["valid_from"] == nil || Str(rec["valid_from"]) == "" {
			rec["valid_from"] = KeyDate(ctx) // Stichtag des Benutzers, sonst heute
		}
		if err := CheckTimeSlice(rec); err != nil {
			return err
		}
		if err := e.checkOverlap(ctx, rec); err != nil {
			return err
		}
	}
	for _, f := range e.Fields {
		if f.Virtual || f.ReadOnly || f.ActionOnly || f.FilterOnly {
			continue
		}
		if f.Required && rec[f.Key] == nil {
			return Invalid("%s ist Pflicht", f.Label)
		}
		if f.Ref != nil && rec[f.Key] != nil {
			at := KeyDate(ctx)
			if e.TimeSlice {
				at = Str(rec["valid_from"])
			}
			if err := e.CheckRef(ctx, f.Ref, Str(rec[f.Key]), at); err != nil {
				return err
			}
		}
	}
	if e.Validate != nil {
		return e.Validate(ctx, rec, old)
	}
	return nil
}

// CheckRef prüft einen Verweis zum Stichtag at.
func (e *Entity) CheckRef(ctx context.Context, r *Ref, value, at string) error {
	sql := "SELECT 1 FROM " + r.Table + " WHERE " + r.Column + " = ?"
	args := []any{value}
	if r.TimeSliced {
		sql += " AND valid_from <= ? AND valid_to >= ?"
		args = append(args, at, at)
	}
	if r.ActiveField != "" {
		sql += " AND " + r.ActiveField + " = ?"
		args = append(args, true)
	}
	res, err := e.DB().Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	if len(res.Rows) == 0 {
		switch {
		case r.TimeSliced:
			return Invalid("%s %q gibt es nicht oder ist am %s nicht gültig", r.Label, value, at)
		case r.ActiveField != "":
			return Invalid("%s %q gibt es nicht oder ist inaktiv", r.Label, value)
		}
		return Invalid("%s %q gibt es nicht", r.Label, value)
	}
	return nil
}

// Insert prüft und schreibt einen neuen Datensatz – ohne eigene Transaktion
// (für Hooks, die im Rahmen einer laufenden Transaktion anlegen).
func (e *Entity) Insert(ctx context.Context, rec Record) error {
	if err := e.Check(ctx, rec, nil); err != nil {
		return err
	}
	ac, err := e.accessCheck(ctx)
	if err != nil {
		return err
	}
	if !ac.canRead(rec) {
		return fmt.Errorf("%w: %s außerhalb Ihrer Berechtigung (%s.read)", sdk.ErrPermissionDenied, e.Title, e.Object)
	}
	if err := ac.checkChange(rec, rec, nil); err != nil {
		return err
	}
	if e.CheckRecord != nil {
		if err := e.CheckRecord(ctx, "create", rec); err != nil {
			return err
		}
	}
	if _, err := e.Load(ctx, rec); err == nil {
		return fmt.Errorf("%w: %s %s gibt es bereits", sdk.ErrAlreadyExists, e.Title, e.RecordID(rec))
	}
	// Felder ohne Wert (nicht im Datensatz) bleiben weg – so greift der
	// Standardwert der Spalte (z. B. sort_order default 0) statt NULL.
	var cols, marks []string
	var args []any
	for _, c := range e.Columns() {
		if v, ok := rec[c]; ok && v != nil {
			cols, marks, args = append(cols, c), append(marks, "?"), append(args, v)
		}
	}
	if _, err := e.DB().Exec(ctx, "INSERT INTO "+e.Table+" ("+strings.Join(cols, ", ")+") VALUES ("+strings.Join(marks, ", ")+")", args...); err != nil {
		return err
	}
	if e.AfterCreate != nil {
		return e.AfterCreate(ctx, rec)
	}
	return nil
}

// Create legt einen Datensatz an ({"data": {...}}), in einer Transaktion.
func (e *Entity) Create(ctx context.Context, payload any) (sdk.Response, error) {
	ctx = withWarnings(ctx)
	rec, err := e.Input(payload)
	if err != nil {
		return sdk.Response{}, err
	}
	if e.Surrogate {
		rec[e.Keys[0]] = NewID()
	}
	if e.StatusField != "" { // neue Datensätze sind aktiv
		rec[e.StatusField], _ = e.statusValues()
	}
	if e.Prepare != nil {
		if err := e.Prepare(ctx, rec); err != nil {
			return sdk.Response{}, err
		}
	}
	if err := e.DB().InTx(ctx, nil, func(ctx context.Context) error { return e.Insert(ctx, rec) }); err != nil {
		return sdk.Response{}, err
	}
	return e.respondEvent(ctx, rec, "create")
}

func (e *Entity) respond(ctx context.Context, key Record) (sdk.Response, error) {
	saved, err := e.Load(ctx, e.KeyOf(key))
	if err != nil {
		return sdk.Response{}, err
	}
	if err := e.WithLabels(ctx, saved); err != nil {
		return sdk.Response{}, err
	}
	ac, err := e.accessCheck(ctx)
	if err != nil {
		return sdk.Response{}, err
	}
	ac.filter(saved)
	if w := Warnings(ctx); len(w) > 0 {
		saved[WarningsField] = w
	}
	return sdk.Response{Payload: saved}, nil
}

// Update ändert einen Datensatz ({"id", "data"}) – genau eine Zeitscheibe.
// Schlüssel und Immutable-Felder sind nach dem Anlegen fest.
func (e *Entity) Update(ctx context.Context, payload any) (sdk.Response, error) {
	ctx = withWarnings(ctx)
	key, err := e.ParseID(idOf(payload))
	if err != nil {
		return sdk.Response{}, err
	}
	in, err := e.Input(payload)
	if err != nil {
		return sdk.Response{}, err
	}
	err = e.DB().InTx(ctx, nil, func(ctx context.Context) error {
		old, err := e.Load(ctx, key)
		if err != nil {
			return err
		}
		key = e.KeyOf(old)
		ac, err := e.checkReadable(ctx, old)
		if err != nil {
			return err
		}
		if e.CheckRecord != nil {
			if err := e.CheckRecord(ctx, "update", old); err != nil {
				return err
			}
		}
		rec := Record{}
		for k, v := range old {
			rec[k] = v
		}
		for k, v := range in {
			f := e.Field(k)
			if f.Virtual && !f.VirtualUpdate {
				continue // virtuelle Felder nur beim Anlegen (außer VirtualUpdate)
			}
			if (f.Immutable || slices.Contains(e.Keys, k)) && Str(v) != Str(old[k]) {
				return Invalid("%s kann nach dem Anlegen nicht geändert werden", f.Label)
			}
			rec[k] = v
		}
		if !ac.canRead(rec) {
			return fmt.Errorf("%w: %s außerhalb Ihrer Berechtigung (%s.read)", sdk.ErrPermissionDenied, e.Title, e.Object)
		}
		if err := ac.checkChange(in, rec, old); err != nil {
			return err
		}
		if err := e.Check(ctx, rec, old); err != nil {
			return err
		}
		var sets []string
		var args []any
		for _, c := range e.Columns() {
			if !slices.Contains(e.Keys, c) {
				sets, args = append(sets, c+" = ?"), append(args, rec[c])
			}
		}
		w, wargs := e.keyWhere(key)
		if _, err = e.DB().Exec(ctx, "UPDATE "+e.Table+" SET "+strings.Join(sets, ", ")+" WHERE "+w, append(args, wargs...)...); err != nil {
			return err
		}
		if e.AfterUpdate != nil {
			return e.AfterUpdate(ctx, rec)
		}
		return nil
	})
	if err != nil {
		return sdk.Response{}, err
	}
	return e.respondEvent(ctx, key, "update")
}

// filterArg wandelt einen Filterwert nach dem Feldtyp um: Ja/Nein-Felder
// boolesch ("true"/"false" aus Formularen und URLs), Zahlen numerisch.
func (e *Entity) filterArg(field string, v any) any {
	f := e.Field(field)
	if f == nil {
		return Str(v)
	}
	switch f.Type {
	case metamodel.TypeBoolean:
		return AsBool(v)
	case metamodel.TypeNumber:
		if n, err := strconv.ParseInt(Str(v), 10, 64); err == nil {
			return n
		}
		if x, err := strconv.ParseFloat(Str(v), 64); err == nil {
			return x
		}
	}
	return Str(v)
}

// Suche ohne Rücksicht auf deutsche Schreibweisen: „Walpurgisstrasse“ findet „Walpurgisstraße“,
// „Mueller“ findet „Müller“ und umgekehrt. Spalte und Suchbegriff werden gleich
// gefaltet (klein, ß → ss, ä → ae, ö → oe, ü → ue); SQLites LOWER kennt keine
// Umlaute, daher auch die Großbuchstaben.
var foldPairs = [][2]string{{"ß", "ss"}, {"ẞ", "ss"}, {"Ä", "ae"}, {"Ö", "oe"}, {"Ü", "ue"}, {"ä", "ae"}, {"ö", "oe"}, {"ü", "ue"}}

func foldSQL(col string) string {
	expr := col
	for _, p := range foldPairs {
		expr = "REPLACE(" + expr + ", '" + p[0] + "', '" + p[1] + "')"
	}
	return "LOWER(" + expr + ")"
}

func foldText(s string) string {
	s = strings.ToLower(s)
	for _, p := range foldPairs {
		s = strings.ReplaceAll(s, p[0], p[1])
	}
	return s
}

// FoldText: Text so, wie die Suche q ihn vergleicht – klein, Umlaute und ß
// ausgeschrieben (ä → ae, ß → ss). Für eigene Suchen (SearchRank) mit demselben Verhalten.
func FoldText(s string) string { return foldText(s) }
