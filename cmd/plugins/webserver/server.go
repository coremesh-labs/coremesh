package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/coremesh-labs/coremesh/pkg/sdk"
	"github.com/coremesh-labs/coremesh/pkg/sdk/crud"
	"github.com/coremesh-labs/coremesh/pkg/sdk/metamodel"
)

// server übersetzt HTTP-Anfragen in (object, action)-Aufrufe. Er registriert
// nur Module (siehe modules.go); jedes Modul hat eigene Sub-Router:
//
//	GET    /                                 –            → Startseite: alle Module
//	GET    /m/{module}                       Kind list    → Übersicht des ersten Objects
//	GET    /m/{module}/{object}              Kind list    → Tabelle
//	GET    /m/{module}/{object}/new          –            → leeres Formular (create)
//	POST   /m/{module}/{object}              Kind create  → neue Zeile + Toast
//	GET    /m/{module}/{object}/{id}         Kind item    → Detailansicht
//	GET    /m/{module}/{object}/{id}/edit    Kind item    → Formular mit Werten (update)
//	PUT    /m/{module}/{object}/{id}         Kind update  → Zeile oder Detail + Toast
//	DELETE /m/{module}/{object}/{id}         Kind delete  → Zeile entfernen + Toast
//	POST   /m/{module}/{object}/{id}         _method=PUT|DELETE (Formulare ohne JavaScript)
//	GET    /action/{module}/{object}/{name}  Kind custom  → Formular der Action
//	POST   /action/{module}/{object}/{name}  Kind custom  → Ergebnis + Toast
//	POST   /action/{module}/{object}/{name}/_form          → Formular neu (Trigger)
//	GET    /new/{object}                     –            → Weiterleitung zum Formular „Neu“
//	GET    /api/v1/{module}                  –            → JSON: Objects und Actions
//	POST   /api/v1/{module}/{object}/{action} beliebig    → JSON: Payload der Action
type server struct {
	host    sdk.Host
	views   *renderer
	cfg     settings
	auth    *authService
	i18n    *translationService
	mux     *http.ServeMux
	handler http.Handler
	dash    dashCache // Zwischenspeicher der Dashboards (dashboard.go)
}

func newServer(host sdk.Host, views *renderer, cfg settings, auth *authService) *server {
	tr, err := newTranslationService(host, cfg.DefaultLocale)
	if err != nil {
		panic(err) // eingebettete Dateien – Fehler nur beim Entwickeln
	}
	s := &server{host: host, views: views, cfg: cfg, auth: auth, i18n: tr, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /login", s.loginForm)
	s.mux.HandleFunc("POST /login", s.login)
	s.mux.HandleFunc("POST /logout", s.logout)
	s.mux.HandleFunc("GET /account/password", s.passwordForm)
	s.mux.HandleFunc("POST /account/password", s.changePassword)
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", staticHandler(cfg.StaticDir)))
	s.mux.HandleFunc("GET /{$}", s.home)
	// Nur Module: je Modul ein gekapselter Sub-Router für Oberfläche, Actions und API.
	s.mux.HandleFunc("GET /lookup", s.lookup)
	s.mux.HandleFunc("GET /snippets", s.snippets)
	s.mux.HandleFunc("POST /snippet", s.snippet)
	s.mux.HandleFunc("POST /markdown/preview", s.markdownPreview)
	s.mux.HandleFunc("GET /peek/{object}/{id}", s.peek)
	// Mehrsprachigkeit: Sprachwähler, Wörterbuch, eigenes Profil (siehe i18n.go).
	s.mux.HandleFunc("POST /locale", s.setLocale)
	s.mux.HandleFunc("POST /keydate", s.setKeyDate)
	s.mux.HandleFunc("POST /persona", s.setPersona)
	// TagEditor (Abschnitt „Tags“, Plugin tag): siehe tags.go.
	// Dokumente (Abschnitt „Dokumente“, docservice): siehe docs.go.
	s.mux.HandleFunc("GET /file/{object}/{id}", s.fileContent)
	s.mux.HandleFunc("GET /preview/{object}/{id}", s.filePreview)
	s.mux.HandleFunc("GET /new/{object}", s.newByObject)
	s.mux.HandleFunc("GET /open/{object}/{id}", s.openByObject)
	s.mux.HandleFunc("GET /docs/{entity}/{id}", s.docSectionGet)
	s.mux.HandleFunc("POST /docs/{entity}/{id}", s.docSectionAttach)
	s.mux.HandleFunc("POST /docs/{entity}/{id}/{doc}/remove", s.docSectionRemove)
	s.mux.HandleFunc("GET /texts/{entity}/{id}", s.textSectionGet)
	s.mux.HandleFunc("POST /texts/{entity}/{id}", s.textSectionSave)
	s.mux.HandleFunc("POST /texts/{entity}/{id}/{text}/remove", s.textSectionRemove)
	s.mux.HandleFunc("GET /tags/{entity}/{id}", s.tagEditorGet)
	s.mux.HandleFunc("POST /tags/{entity}/{id}", s.tagEditorPost)
	s.mux.HandleFunc("POST /tags/{entity}/{id}/preview", s.tagEditorPost)
	s.mux.HandleFunc("GET /api/v1/i18n/{lang}", s.apiTranslations)
	s.mux.HandleFunc("GET /api/v1/user/profile", s.apiProfile)
	s.mux.HandleFunc("PATCH /api/v1/user/profile", s.apiProfile)
	s.mountModule("/m", s.uiRoutes(), s.fail)
	s.mountModule("/action", s.actionRoutes(), s.fail)
	s.mountModule("/api/v1", s.apiRoutes(), s.apiError)
	// Reihenfolge: Schutz-Header → CSRF-Prüfung → Anmeldung → Routen.
	s.handler = securityHeaders(checkOrigin(s.requireAuth(s.localeMiddleware(s.mux))))
	return s
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

// --- Aufruf der Fachmodule -------------------------------------------------

// call startet für jede HTTP-Anfrage eine eigene Wurzelanfrage im Host
// (Ingress). Abbruch durch den Browser bricht über r.Context() die ganze
// Aufrufkette ab.
func (s *server) call(r *http.Request, object, action string, payload any) (sdk.Response, error) {
	ctx := sdk.WithCall(r.Context(), s.callContext(r))
	return s.host.Handle(ctx, sdk.Request{Object: object, Action: action, Payload: payload})
}

func (s *server) callContext(r *http.Request) sdk.CallContext {
	md := map[string]string{"ingress": name}
	if lang := r.Header.Get("Accept-Language"); lang != "" {
		md["locale"] = strings.TrimSpace(strings.SplitN(strings.SplitN(lang, ",", 2)[0], ";", 2)[0])
	}
	call := sdk.CallContext{RequestID: newID(), TenantID: s.cfg.Tenant, Metadata: md}
	// Angemeldeter Benutzer: Identität und Mandant aus der Benutzertabelle.
	if u := userFrom(r); u != nil {
		call.UserID = u.ID
		md["username"] = u.Username
		if u.KeyDate != "" {
			md[sdk.MetaKeyDate] = u.KeyDate // Vorbelegungen und Prüfungen zum Stichtag (crud.KeyDate)
		}
		if u.TenantID != "" {
			call.TenantID = u.TenantID
		}
	}
	return call
}

var objectRe = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)

// loadObject holt das Metamodell des Objects aus dem Catalog. Das Object
// muss zum Modul der Anfrage gehören (Kapselung: kein Zugriff auf Objects
// anderer Module über diesen Namensraum).
func (s *server) loadObject(r *http.Request) (objectCtx, error) {
	object := r.PathValue("object")
	mod := moduleFrom(r)
	if !objectRe.MatchString(object) {
		return objectCtx{}, fmt.Errorf("%w: Object %q", sdk.ErrNotFound, object)
	}
	if _, ok := mod.object(object); !ok {
		return objectCtx{}, fmt.Errorf("%w: %s", sdk.ErrNotFound, s.T(r, "core.error.not_in_module", object, mod.Title))
	}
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
	return s.withRequires(r, s.withDisplay(r, s.withLocale(r, newObjectCtx(mod.Name, object, s.localizeDef(r, def.Definition)).visibleFor(userFrom(r))))), nil
}

// need liefert die Action eines Kinds oder einen Fehler, wenn das Object sie nicht anbietet.
func need(oc objectCtx, kind metamodel.ActionKind) (*metamodel.ActionConfig, error) {
	if a := oc.Has[string(kind)]; a != nil {
		return a, nil
	}
	if oc.Denied[string(kind)] {
		return nil, fmt.Errorf("%w: %s", sdk.ErrPermissionDenied, oc.T("core.error.no_permission", oc.Def.Title, oc.T("core.action."+string(kind))))
	}
	return nil, fmt.Errorf("%w: %s bietet keine Aktion vom Typ %s an", sdk.ErrUnimplemented, oc.Def.Title, kind)
}

// --- Rendering ---------------------------------------------------------------

// isHTMX: HTMX-Anfrage (Fragment) oder Seitenaufruf (Layout + Fragment).
// History-Restores von HTMX brauchen die ganze Seite.
func isHTMX(r *http.Request) bool {
	return r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-History-Restore-Request") != "true"
}

// render schreibt bei HTMX-Anfragen nur das Fragment, sonst die ganze Seite.
func (s *server) render(w http.ResponseWriter, r *http.Request, status int, fragment string, data any, title, active string) {
	w.Header().Add("Vary", "HX-Request")
	var buf bytes.Buffer
	var err error
	if isHTMX(r) {
		err = s.views.fragment(localeFrom(r), &buf, fragment, data)
	} else {
		err = s.views.page(localeFrom(r), &buf, fragment, data, pageData{AppTitle: s.cfg.Title, Title: title, Active: active, Nav: s.nav(r, active), User: userFrom(r), Path: originalURI(r), VisibleActions: s.cfg.VisibleActions, Theme: s.cfg.Theme, Search: s.cfg.Search})
	}
	if err != nil {
		s.logError(r, "Template "+fragment, err)
		http.Error(w, s.T(r, "core.app.render_error"), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

// fail zeigt einen Fehler: bei HTMX als Toast (HX-Retarget), sonst als Seite.
func (s *server) fail(w http.ResponseWriter, r *http.Request, err error) {
	status := errStatus(err)
	if status >= 500 {
		s.logError(r, "Anfrage", err)
	}
	msg := err.Error()
	if status == http.StatusInternalServerError {
		msg = s.T(r, "core.app.internal_error")
	}
	if isHTMX(r) {
		w.Header().Set("HX-Retarget", "#toast-container")
		w.Header().Set("HX-Reswap", "beforeend")
		s.render(w, r, status, "toast", &toast{Level: "error", Message: msg}, "", "")
		return
	}
	s.render(w, r, status, "error", map[string]any{"Status": status, "Message": msg}, s.T(r, "core.app.error"), "")
}

func errStatus(err error) int {
	switch {
	case errors.Is(err, errUnsupportedMedia):
		return http.StatusUnsupportedMediaType
	case errors.Is(err, errMethodNotAllowed):
		return http.StatusMethodNotAllowed
	case errors.Is(err, sdk.ErrNotFound), errors.Is(err, sdk.ErrUnimplemented):
		return http.StatusNotFound
	case errors.Is(err, sdk.ErrInvalidArgument):
		return http.StatusUnprocessableEntity
	case errors.Is(err, sdk.ErrPermissionDenied):
		return http.StatusForbidden
	case errors.Is(err, sdk.ErrAlreadyExists), errors.Is(err, sdk.ErrFailedPrecondition):
		return http.StatusConflict
	case errors.Is(err, sdk.ErrUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, context.Canceled):
		return 499 // Client hat abgebrochen
	}
	return http.StatusInternalServerError
}

func (s *server) logError(r *http.Request, what string, err error) {
	ctx := sdk.WithCall(context.WithoutCancel(r.Context()), s.callContext(r))
	_ = s.host.Log(ctx, sdk.LogError, what+" fehlgeschlagen", map[string]string{"err": err.Error(), "path": r.URL.Path})
}

// --- Handler -----------------------------------------------------------------

func (s *server) home(w http.ResponseWriter, r *http.Request) {
	mods := s.homeModules(r)
	u := userFrom(r)
	data := map[string]any{"Modules": mods, "AppTitle": s.cfg.Title, "Personas": homePersonas(u, mods), "PersonaName": "", "Stand": oldestStand(mods)}
	if u != nil {
		data["PersonaName"] = u.PersonaName()
	}
	s.render(w, r, http.StatusOK, "home", data, "", "")
}

// GET /m/{module}/{object}
func (s *server) list(w http.ResponseWriter, r *http.Request) {
	oc, err := s.loadObject(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if rep := oc.reportAction(); rep != nil {
		v := s.actionView(r, oc, rep, "", nil, nil)
		v.Modal, v.Report = false, true
		s.render(w, r, http.StatusOK, "report", v, oc.Def.Title, oc.Object)
		return
	}
	act, err := need(oc, metamodel.KindList)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	resp, err := s.call(r, oc.Object, act.Name, map[string]any{"query": queryParams(r.URL.Query())})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rows, err := records(resp.Payload)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	filterBar := s.filterFields(r, oc, r.URL.Query())
	if len(rows) > 0 {
		s.fillLookupLabels(r, listableFields(oc.Def), rows...)
		for _, row := range rows {
			oc.applyListDisplay(row)
		}
		oc.Def = withoutFields(oc.Def, hiddenEverywhere(rows)) // Spalten ohne Leserecht in allen Zeilen
	}
	v := view{objectCtx: oc, Rows: rows, History: includeHistory(r), Filter: map[string]string{}, FilterBar: filterBar}
	q := url.Values{}
	for _, k := range append([]string{"q"}, oc.Def.Filters...) {
		if val := strings.TrimSpace(r.URL.Query().Get(k)); val != "" {
			v.Filter[k] = val
			q.Set(k, val)
		}
	}
	if v.History {
		q.Set("includeHistory", "true")
	}
	v.ListURL = oc.URL
	if len(q) > 0 {
		v.ListURL += "?" + q.Encode()
	}
	s.render(w, r, http.StatusOK, "list", v, oc.Def.Title, oc.Object)
}

// GET /m/{module}/{object}/new
func (s *server) newForm(w http.ResponseWriter, r *http.Request) {
	oc, err := s.loadObject(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if _, err := need(oc, metamodel.KindCreate); err != nil {
		s.fail(w, r, err)
		return
	}
	v := s.createView(r, oc, nil, nil)
	s.render(w, r, http.StatusOK, "form", v, v.FormTitle, oc.Object)
}

// createView baut das Formular für create. Vorbelegung über die URL
// (?<feld>=<wert>), feste Felder über _lock, _view=refresh für die
// Master-Detail-Ansicht (Antwort: Dialog zu, Abschnitte laden neu).
func (s *server) createView(r *http.Request, oc objectCtx, values, errs map[string]string) view {
	if values == nil {
		values = map[string]string{}
		for _, f := range oc.Def.Fields {
			if v := r.URL.Query().Get(f.Key); v != "" {
				values[f.Key] = v
			}
		}
	}
	locked, lockList := lockedFields(oc.Def, r.FormValue("_lock"))
	m := s.mask(r, oc, "create", "", values, locked, s.createAccess(r, oc.Def))
	v := view{
		objectCtx: oc, Mode: "create", Modal: isHTMX(r), ViewParam: refreshParam(r), Locked: lockList,
		FormTitle: s.T(r, "core.form.title", oc.Def.Title, oc.Has["create"].Label), FormAction: oc.URL,
		CancelURL: oc.URL, FormMessage: m.message, FormStateURL: formStateURL(oc),
		FormFields: buildFields(m.def, "create", m.values, errs, formOpts{locked: locked,
			readonly: m.readonly,
			labels:   s.lookupLabels(r, m.def, m.values, nil), trigger: formStateURL(oc)}),
	}
	return v
}

// refreshParam: "refresh", wenn das Formular aus einem eingebetteten
// Abschnitt (Master-Detail) kommt, sonst "".
func refreshParam(r *http.Request) string {
	if r.FormValue("_view") == "refresh" || r.URL.Query().Get("view") == "refresh" {
		return "refresh"
	}
	return ""
}

// refreshed beantwortet ein Formular aus der Master-Detail-Ansicht: Der
// Dialog wird geleert (leerer Haupt-Swap in #modal), ein Toast erscheint, und
// das Ereignis coremesh-changed lädt die eingebetteten Abschnitte neu.
func (s *server) refreshed(w http.ResponseWriter, r *http.Request, msg string) {
	s.refreshedToast(w, r, &toast{Level: "success", Message: msg})
}

func (s *server) refreshedToast(w http.ResponseWriter, r *http.Request, t *toast) {
	w.Header().Set("HX-Trigger", changedTrigger(r, false))
	s.render(w, r, http.StatusOK, "toast", t, "", "")
}

// savedToast: Erfolgsmeldung nach dem Speichern – mit Warnungen der Prüfungen
// (crud "_warnings") als Warnung, die stehen bleibt.
func savedToast(payload any, msg string) *toast {
	m, _ := payload.(map[string]any)
	var ws []string
	switch v := m[crud.WarningsField].(type) {
	case []string:
		ws = v
	case []any:
		for _, x := range v {
			ws = append(ws, fmt.Sprint(x))
		}
	}
	if len(ws) == 0 {
		return &toast{Level: "success", Message: msg}
	}
	return &toast{Level: "warning", Message: msg + " – " + strings.Join(ws, "; ")}
}

// POST /m/{module}/{object}
func (s *server) create(w http.ResponseWriter, r *http.Request) {
	oc, err := s.loadObject(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	act, err := need(oc, metamodel.KindCreate)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, fmt.Errorf("%w: %v", sdk.ErrInvalidArgument, err))
		return
	}
	data, raw, errs := s.parseMasked(r, oc, "create", "")
	if len(errs) > 0 {
		s.formAgain(w, r, s.createView(r, oc, raw, errs), "")
		return
	}
	resp, err := s.call(r, oc.Object, act.Name, map[string]any{"data": data})
	if err != nil {
		if errors.Is(err, sdk.ErrInvalidArgument) {
			s.formAgain(w, r, s.createView(r, oc, raw, nil), err.Error())
			return
		}
		s.fail(w, r, err)
		return
	}
	if !isHTMX(r) {
		http.Redirect(w, r, oc.URL, http.StatusSeeOther)
		return
	}
	if refreshParam(r) == "refresh" {
		s.refreshedToast(w, r, savedToast(resp.Payload, s.T(r, "core.toast.created", oc.Def.Title)))
		return
	}
	v := view{objectCtx: oc, Record: asRecord(resp.Payload), Toast: savedToast(resp.Payload, s.T(r, "core.toast.created", oc.Def.Title))}
	s.render(w, r, http.StatusOK, "created", v, "", "")
}

// formAgain zeigt ein Formular mit Fehlern erneut (422). Bei HTMX wird das
// Ziel auf den Dialog umgelenkt, statt z. B. an die Tabelle anzuhängen.
func (s *server) formAgain(w http.ResponseWriter, r *http.Request, v view, formError string) {
	v.FormError = formError
	if isHTMX(r) {
		w.Header().Set("HX-Retarget", "#modal")
		w.Header().Set("HX-Reswap", "innerHTML")
	}
	s.render(w, r, http.StatusUnprocessableEntity, "form", v, v.FormTitle, v.Object)
}

// GET /m/{module}/{object}/{id}
func (s *server) item(w http.ResponseWriter, r *http.Request) {
	oc, rec, err := s.loadItem(r)
	if err != nil {
		if s.goneAfterAction(w, r, err) {
			return
		}
		s.fail(w, r, err)
		return
	}
	if r.URL.Query().Get("view") == "row" {
		// seit 0.54.0: nur die Listenzeile (nach einer Aktion an ihr)
		s.fillLookupLabels(r, listableFields(oc.Def), rec)
		oc = oc.forRow(rec, "row")
		s.render(w, r, http.StatusOK, "row", view{objectCtx: oc, Record: rec}, "", "")
		return
	}
	s.fillLookupLabels(r, oc.Def.Fields, rec)
	oc.applyDisplay(rec)
	oc.Def = withoutFields(oc.Def, accessOf(rec).hidden)
	s.render(w, r, http.StatusOK, "detail", view{objectCtx: oc, Record: rec}, oc.Def.Title, oc.Object)
}

// goneAfterAction (seit 0.64.3): Nach einer Aktion lädt sich die Detailansicht bzw. die
// Listenzeile neu. Hat die Aktion den Datensatz entfernt (z. B. Mail „irrelevant“ – sie
// verlässt die Liste), ist das kein Fehler: die Zeile verschwindet, statt der
// Detailansicht erscheint die Übersicht.
func (s *server) goneAfterAction(w http.ResponseWriter, r *http.Request, err error) bool {
	if !errors.Is(err, sdk.ErrNotFound) || !isHTMX(r) {
		return false
	}
	if r.URL.Query().Get("view") == "row" {
		w.WriteHeader(http.StatusOK) // leere Antwort: die Zeile wird entfernt
		return true
	}
	if r.Header.Get("HX-Target") != "detail" {
		return false
	}
	loc, _ := json.Marshal(map[string]string{"path": moduleURL(moduleFrom(r).Name, r.PathValue("object")), "target": "#main-content"})
	w.Header().Set("HX-Location", string(loc))
	w.WriteHeader(http.StatusOK)
	return true
}

// refOf (seit 0.54.0): Herkunft einer Aktion bzw. eines Formulars – Listenzeile (dom-id)
// oder Abschnitt (element-id); aus der Adresse des Formulars bzw. dem abgeschickten Formular.
func refOf(r *http.Request) (row, section string) {
	row, section = r.FormValue("_row"), r.FormValue("_section")
	if row == "" {
		row = r.URL.Query().Get("row")
	}
	if section == "" {
		section = r.URL.Query().Get("section")
	}
	if !domRefRe.MatchString(row) {
		row = ""
	}
	if !domRefRe.MatchString(section) {
		section = ""
	}
	return row, section
}

var domRefRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,200}$`)

// changedTrigger (seit 0.54.0): HX-Trigger nach einer Änderung – aus einer Listenzeile
// lädt nur die Zeile neu, aus einem Abschnitt nur der Abschnitt und die Kopfdaten; sonst
// wie bisher alles (coremesh-changed, bei einem Datensatz auch die Detailansicht).
func changedTrigger(r *http.Request, record bool) string {
	row, section := refOf(r)
	switch {
	case row != "":
		b, _ := json.Marshal(map[string]any{"coremesh-row-changed": map[string]string{"id": row}})
		return string(b)
	case section != "":
		b, _ := json.Marshal(map[string]any{"coremesh-section-changed": map[string]string{"id": section}, "coremesh-head-changed": map[string]string{}})
		return string(b)
	case record:
		return "coremesh-changed, coremesh-record-changed"
	}
	return "coremesh-changed"
}

func (s *server) loadItem(r *http.Request) (objectCtx, record, error) {
	oc, err := s.loadObject(r)
	if err != nil {
		return oc, nil, err
	}
	act, err := need(oc, metamodel.KindItem)
	if err != nil {
		return oc, nil, err
	}
	resp, err := s.call(r, oc.Object, act.Name, map[string]any{"id": r.PathValue("id")})
	if err != nil {
		return oc, nil, err
	}
	rec := asRecord(resp.Payload)
	if recordID(rec) == "" {
		rec["id"] = r.PathValue("id")
	}
	return oc, rec, nil
}

// GET /m/{module}/{object}/{id}/edit
func (s *server) editForm(w http.ResponseWriter, r *http.Request) {
	oc, rec, err := s.loadItem(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if _, err := need(oc, metamodel.KindUpdate); err != nil {
		s.fail(w, r, err)
		return
	}
	values := map[string]string{}
	for _, f := range oc.Def.Fields {
		values[f.Key] = formValue(rec, f)
	}
	v := s.editView(r, oc, rec, values, nil, r.URL.Query().Get("view"))
	s.render(w, r, http.StatusOK, "form", v, v.FormTitle, oc.Object)
}

// editView: viewParam row (Tabelle), detail (Detailansicht) oder refresh
// (eingebetteter Abschnitt einer Master-Detail-Ansicht).
func (s *server) editView(r *http.Request, oc objectCtx, rec record, values, errs map[string]string, viewParam string) view {
	if viewParam != "row" && viewParam != "refresh" {
		viewParam = "detail"
	}
	id := recordID(rec)
	target := "#detail"
	switch viewParam {
	case "row":
		target = "#row-" + hex.EncodeToString([]byte(id))
	case "refresh":
		target = "#modal"
	}
	locked, lockList := lockedFields(oc.Def, r.FormValue("_lock"))
	acc := accessOf(rec)
	if acc.empty() {
		acc = decodeAccess(r.FormValue("_access")) // Neuauswertung, erneutes Anzeigen
	}
	m := s.mask(r, oc, "edit", id, values, locked, acc)
	_, section := refOf(r)
	return view{
		Access: acc.encode(), SectionRef: section,
		objectCtx: oc, Record: rec, Mode: "edit", Modal: isHTMX(r), ViewParam: viewParam, Target: target, Locked: lockList,
		FormTitle:  s.T(r, "core.form.title", oc.Def.Title, oc.Has["update"].Label),
		FormAction: oc.URL + "/" + pathEscape(id), CancelURL: oc.URL + "/" + pathEscape(id),
		FormMessage: m.message, FormStateURL: formStateURL(oc),
		FormFields: buildFields(m.def, "edit", m.values, errs, formOpts{locked: locked,
			readonly: m.readonly,
			labels:   s.lookupLabels(r, m.def, m.values, labelsOf(rec)), trigger: formStateURL(oc)}),
	}
}

// PUT /m/{module}/{object}/{id}
func (s *server) update(w http.ResponseWriter, r *http.Request) {
	oc, err := s.loadObject(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	act, err := need(oc, metamodel.KindUpdate)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, fmt.Errorf("%w: %v", sdk.ErrInvalidArgument, err))
		return
	}
	id := r.PathValue("id")
	data, raw, errs := s.parseMasked(r, oc, "edit", id)
	if len(errs) > 0 {
		s.formAgain(w, r, s.editView(r, oc, record{"id": id}, raw, errs, r.PostForm.Get("_view")), "")
		return
	}
	resp, err := s.call(r, oc.Object, act.Name, map[string]any{"id": id, "data": data})
	if err != nil {
		if errors.Is(err, sdk.ErrInvalidArgument) {
			s.formAgain(w, r, s.editView(r, oc, record{"id": id}, raw, nil, r.PostForm.Get("_view")), err.Error())
			return
		}
		s.fail(w, r, err)
		return
	}
	if !isHTMX(r) {
		http.Redirect(w, r, oc.URL+"/"+pathEscape(id), http.StatusSeeOther)
		return
	}
	rec := asRecord(resp.Payload)
	if recordID(rec) == "" {
		rec["id"] = id
	}
	viewParam := r.PostForm.Get("_view")
	if viewParam == "refresh" {
		s.refreshedToast(w, r, savedToast(resp.Payload, s.T(r, "core.toast.saved", oc.Def.Title)))
		return
	}
	if viewParam != "row" {
		viewParam = "detail"
	}
	oc = oc.forRow(rec, viewParam)
	v := view{objectCtx: oc, Record: rec, ViewParam: viewParam, Toast: savedToast(resp.Payload, s.T(r, "core.toast.saved", oc.Def.Title))}
	s.render(w, r, http.StatusOK, "updated", v, "", "")
}

// DELETE /m/{module}/{object}/{id}: Physisches Löschen gibt es nicht – immer
// 405. Die Meldung nennt den Weg, den der Lebenszyklus des Objects vorsieht
// (siehe lifecycle.go).
func (s *server) delete(w http.ResponseWriter, r *http.Request) {
	oc, err := s.loadObject(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Allow", "GET, PUT, POST")
	s.fail(w, r, deleteNotAllowed(oc))
}

// POST /m/{module}/{object}/{id} mit _method=PUT|DELETE – für Formulare ohne JavaScript.
func (s *server) methodOverride(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, fmt.Errorf("%w: %v", sdk.ErrInvalidArgument, err))
		return
	}
	switch strings.ToUpper(r.PostForm.Get("_method")) {
	case http.MethodPut:
		s.update(w, r)
	case http.MethodDelete:
		s.delete(w, r)
	default:
		http.Error(w, "_method muss PUT oder DELETE sein", http.StatusMethodNotAllowed)
	}
}

// GET /action/{module}/{object}/{name}
func (s *server) actionForm(w http.ResponseWriter, r *http.Request) {
	oc, act, err := s.loadAction(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if ids := bulkIDs(r.URL.Query()["_ids"]); act.Bulk && act.Record && len(ids) > 0 {
		s.render(w, r, http.StatusOK, "form", s.bulkView(r, oc, act, ids, nil, nil), "", oc.Object)
		return
	}
	v := s.actionView(r, oc, act, r.URL.Query().Get("id"), nil, nil)
	if r.URL.Query().Get("inline") != "" {
		v.InlineButtons = visibleButtons(oc.inlineButtons(act.Name), v.HideButtons)
		s.render(w, r, http.StatusOK, "action-inline", v, "", "")
		return
	}
	s.render(w, r, http.StatusOK, "form", v, v.FormTitle, oc.Object)
}

func (s *server) loadAction(r *http.Request) (objectCtx, *metamodel.ActionConfig, error) {
	oc, err := s.loadObject(r)
	if err != nil {
		return oc, nil, err
	}
	act := oc.custom(r.PathValue("name"))
	if act == nil {
		if oc.Denied["custom:"+r.PathValue("name")] {
			return oc, nil, fmt.Errorf("%w: %s", sdk.ErrPermissionDenied, s.T(r, "core.error.no_permission_action", oc.Object, r.PathValue("name")))
		}
		return oc, nil, fmt.Errorf("%w: %s bietet die Aktion %q nicht an", sdk.ErrUnimplemented, oc.Def.Title, r.PathValue("name"))
	}
	return oc, act, nil
}

func (s *server) actionView(r *http.Request, oc objectCtx, act *metamodel.ActionConfig, id string, values, errs map[string]string) view {
	st := s.actionState(r, oc, act, id, values)
	if values == nil {
		values = map[string]string{}
		if st != nil {
			for k, fs := range st.Fields {
				if fs.Value != nil {
					values[k] = *fs.Value
				}
			}
		}
	}
	def, trigger, readonly := oc.ActionDef, "", map[string]bool{}
	v := view{objectCtx: oc, Mode: "action", Modal: isHTMX(r), Action: *act, ActionID: id,
		FormTitle: s.T(r, "core.form.title", oc.Def.Title, act.Label), FormAction: oc.ActionURL + "/" + act.Name, CancelURL: oc.URL}
	v.RowRef, v.SectionRef = refOf(r)
	keys := act.Fields
	if st != nil {
		def = withExtra(applyFormState(oc.ActionDef, *st), st)
		trigger = oc.ActionURL + "/" + act.Name + "/_form"
		v.FormMessage, v.FormLinks, v.HideButtons, v.FormButtons = st.Message, appLinks(st.Links), st.HideButtons, st.Buttons
		if len(keys) > 0 && len(st.Extra) > 0 {
			keys = append(slices.Clone(keys), extraKeys(st)...)
		}
		// FieldState.ReadOnly: angezeigt, nicht änderbar (z. B. Vorschau vor dem Anlegen).
		for k, fs := range st.Fields {
			if fs.ReadOnly != nil && *fs.ReadOnly {
				readonly[k] = true
			}
		}
		for _, f := range st.Extra {
			if _, ok := values[f.Key]; !ok {
				if fs, ok := st.Fields[f.Key]; ok && fs.Value != nil {
					values[f.Key] = *fs.Value
				}
			}
		}
		// Seit 0.64.6: beim Nachladen (Trigger) füllt die Maske leere Felder vor, z. B. Vertrag
		// und Partner aus dem gewählten Vorgang – Eingaben bleiben, Häkchen bleiben wie gesetzt.
		for _, f := range def.Fields {
			if fs, ok := st.Fields[f.Key]; ok && fs.Value != nil && values[f.Key] == "" && f.Type != metamodel.TypeBoolean {
				values[f.Key] = *fs.Value
			}
		}
	}
	v.FormFields = actionFields(buildFields(def, "action", values, errs, formOpts{trigger: trigger, readonly: readonly,
		labels: s.lookupLabels(r, def, values, nil)}), keys) // seit 0.65.0: Text zur gewählten Nummer auch im Dialog einer Aktion
	return v
}

// actionState: Maske einer eigenen Aktion (ActionConfig.FormState) für die
// aktuellen Werte – Vorbelegung, Auswahlwerte, sichtbar, Pflicht, Hinweis, Links.
// Ohne FormState: nil.
func (s *server) actionState(r *http.Request, oc objectCtx, act *metamodel.ActionConfig, id string, values map[string]string) *metamodel.FormState {
	if !act.FormState || oc.Def.FormState == "" {
		return nil
	}
	if values == nil {
		values = map[string]string{}
	}
	req := metamodel.FormStateRequest{Mode: "action", Action: act.Name, ID: id, Values: values}
	resp, err := s.call(r, oc.Object, oc.Def.FormState, req)
	if err != nil {
		s.logError(r, "FormState", err)
		return nil
	}
	var st metamodel.FormState
	if err := sdk.Decode(resp.Payload, &st); err != nil {
		return nil
	}
	return &st
}

// formButton: Knopf der Maske mit dem Wert (nil = gibt es nicht).
func formButton(st *metamodel.FormState, value string) *metamodel.FormButton {
	if st == nil {
		return nil
	}
	for i := range st.Buttons {
		if st.Buttons[i].Value == value {
			return &st.Buttons[i]
		}
	}
	return nil
}

// applyFormState: Felder nach der Maske – ausgeblendete entfallen, Pflicht und
// Auswahlwerte wie geliefert.
func applyFormState(d metamodel.ObjectDefinition, st metamodel.FormState) metamodel.ObjectDefinition {
	out := d
	out.Fields = nil
	for _, f := range d.Fields {
		fs, ok := st.Fields[f.Key]
		if ok && fs.Visible != nil && !*fs.Visible {
			continue
		}
		if ok && fs.Required != nil {
			f.Required = *fs.Required
		}
		if ok && fs.Options != nil {
			f.Options = fs.Options
		}
		out.Fields = append(out.Fields, f)
	}
	return out
}

// appLinks: nur Pfade der Anwendung (kein javascript:, keine fremden Seiten).
func appLinks(links []metamodel.FormLink) []metamodel.FormLink {
	var out []metamodel.FormLink
	for _, l := range links {
		if strings.HasPrefix(l.URL, "/") && !strings.HasPrefix(l.URL, "//") && l.Label != "" {
			out = append(out, l)
		}
	}
	return out
}

// POST /action/{module}/{object}/{name}/_form – Formular der Aktion für die
// aktuellen Eingaben neu aufbauen (Feld mit Trigger geändert).
func (s *server) actionRefresh(w http.ResponseWriter, r *http.Request) {
	oc, act, err := s.loadAction(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, err)
		return
	}
	values := formValues(actionDef(oc.ActionDef, act.Fields), r.PostForm)
	if ids := bulkIDs(r.PostForm["_ids"]); act.Bulk && len(ids) > 0 {
		s.render(w, r, http.StatusOK, "form-body", s.bulkView(r, oc, act, ids, values, nil), "", "")
		return
	}
	v := s.actionView(r, oc, act, r.PostForm.Get("_id"), values, nil)
	s.render(w, r, http.StatusOK, "form-body", v, "", "")
}

// GET /open/{object}/{id} – Detailansicht eines Datensatzes in seinem Modul (fester Link,
// z. B. „Rechnung bearbeiten“ aus einem Workflow-Schritt).
func (s *server) openByObject(w http.ResponseWriter, r *http.Request) {
	module, ok := s.moduleOf(w, r, r.PathValue("object"))
	if ok {
		http.Redirect(w, r, moduleURL(module, r.PathValue("object"))+"/"+pathEscape(r.PathValue("id")), http.StatusSeeOther)
	}
}

// moduleOf: Modul (Oberfläche) eines Objects aus dem Katalog.
func (s *server) moduleOf(w http.ResponseWriter, r *http.Request, object string) (string, bool) {
	resp, err := s.call(r, sdk.ObjectCatalog, "GetDefinition", map[string]any{"object": object})
	if err != nil {
		s.fail(w, r, err)
		return "", false
	}
	var def struct {
		Available bool   `json:"available"`
		Module    string `json:"ui_module"`
	}
	if err := sdk.Decode(resp.Payload, &def); err != nil || !def.Available || def.Module == "" {
		s.fail(w, r, fmt.Errorf("%w: %s", sdk.ErrNotFound, object))
		return "", false
	}
	return def.Module, true
}

// GET /new/{object} – Formular „Neu“ des Objects in seinem Modul (fester Link,
// z. B. aus einem Workflow-Schritt im neuen Fenster).
func (s *server) newByObject(w http.ResponseWriter, r *http.Request) {
	object := r.PathValue("object")
	resp, err := s.call(r, sdk.ObjectCatalog, "GetDefinition", map[string]any{"object": object})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var def struct {
		Available bool   `json:"available"`
		Module    string `json:"ui_module"`
	}
	if err := sdk.Decode(resp.Payload, &def); err != nil || !def.Available || def.Module == "" {
		s.fail(w, r, fmt.Errorf("%w: %s", sdk.ErrNotFound, object))
		return
	}
	http.Redirect(w, r, moduleURL(def.Module, object)+"/new", http.StatusSeeOther)
}

// POST /action/{module}/{object}/{name}
func (s *server) runAction(w http.ResponseWriter, r *http.Request) {
	oc, act, err := s.loadAction(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := parseActionForm(r, s.maxUpload()); err != nil {
		s.fail(w, r, fmt.Errorf("%w: %v", sdk.ErrInvalidArgument, err))
		return
	}
	id := r.PostForm.Get("_id")
	// Sammelaktion mit Feldern: ein Formular, die Aktion für jede angekreuzte Zeile.
	ids := bulkIDs(r.PostForm["_ids"])
	bulk := act.Bulk && act.Record && len(ids) > 0 && id == ""
	if bulk {
		id = ids[0] // Maske (FormState) wie für die erste Zeile
	}
	// Aktion ohne Formular (Confirm ohne Fields): nur bestätigt, keine Eingaben.
	// Ohne Formular: bestätigte Aktion ohne Felder oder Knopf im Aktionsabschnitt
	// (SectionDefinition.Buttons) – keine Eingaben, nicht „alle Felder“. Ebenso eine
	// Aktion am Datensatz ohne Felder und ohne Maske (z. B. „Rechnen“): der Schlüssel
	// steht im Datensatz, nichts ist abzufragen.
	// Seit 0.64.5 ebenso eine Aktion der Übersicht ohne Felder und ohne Maske (z. B. „Aktualisieren“).
	direct := len(act.Fields) == 0 && (act.Confirm != "" || !act.FormState || r.PostForm.Get("_button") != "")
	// Knopf der Maske (FormState.Buttons): Wert als button im Payload; ohne Prüfung
	// (NoValidate) kommen keine Eingaben mit.
	pressed := strings.TrimSpace(r.PostForm.Get("_submit"))
	var st *metamodel.FormState
	if !direct || pressed != "" {
		st = s.actionState(r, oc, act, id, formValues(oc.ActionDef, r.PostForm))
	}
	if pressed != "" {
		btn := formButton(st, pressed)
		if btn == nil {
			s.fail(w, r, fmt.Errorf("%w: Knopf %q passt nicht zum Stand – bitte neu laden", sdk.ErrInvalidArgument, pressed))
			return
		}
		direct = direct || btn.NoValidate
	}
	data, raw, errs := map[string]any{}, map[string]string{}, map[string]string{}
	if !direct {
		def := actionDef(oc.ActionDef, act.Fields)
		// Maske beim Absenden wie beim Anzeigen: ausgeblendete Felder entfallen, Pflicht
		// laut Maske; Zusatzfelder (FormState.Extra) gehören zum Formular.
		if st != nil {
			def = withExtra(applyFormState(def, *st), st)
		}
		data, raw, errs = parseFields(def, r.PostForm)
		readFiles(r, def, s.maxUpload(), data, errs)
	}
	inline := r.PostForm.Get("_inline") != ""
	if bulk {
		if len(errs) > 0 {
			s.formAgain(w, r, s.bulkView(r, oc, act, ids, raw, errs), "")
			return
		}
		s.runBulk(w, r, oc, act, ids, data)
		return
	}
	if len(errs) > 0 {
		if inline {
			v := s.actionView(r, oc, act, id, raw, errs)
			v.InlineButtons = visibleButtons(oc.inlineButtons(act.Name), v.HideButtons)
			s.render(w, r, http.StatusOK, "action-inline", v, "", "")
			return
		}
		s.formAgain(w, r, s.actionView(r, oc, act, id, raw, errs), "")
		return
	}
	payload := map[string]any{"data": data}
	if id != "" {
		payload["id"] = id
	}
	if pressed != "" {
		payload["button"] = pressed
	}
	resp, err := s.call(r, oc.Object, act.Name, payload)
	if inline {
		if err != nil {
			if !errors.Is(err, sdk.ErrInvalidArgument) {
				s.fail(w, r, err)
				return
			}
			// Fehler eines Knopfs (z. B. „Zurück“): Formular der Abschnitts-Aktion mit Meldung.
			target := act
			for _, sec := range oc.Def.Sections {
				if slices.Contains(sec.Buttons, act.Name) {
					if a := oc.custom(sec.Action); a != nil {
						target = a
					}
				}
			}
			var values map[string]string
			if target == act {
				values = raw // Eingaben behalten
			}
			v := s.actionView(r, oc, target, id, values, nil)
			v.FormError = err.Error()
			v.InlineButtons = visibleButtons(oc.inlineButtons(target.Name), v.HideButtons)
			s.render(w, r, http.StatusOK, "action-inline", v, "", "")
			return
		}
		// Detailansicht neu: Kopfdaten und das Formular des nächsten Schritts.
		loc, _ := json.Marshal(map[string]string{"path": oc.URL + "/" + pathEscape(id), "target": "#main-content"})
		w.Header().Set("HX-Location", string(loc))
		w.WriteHeader(http.StatusOK)
		return
	}
	if err != nil {
		if errors.Is(err, sdk.ErrInvalidArgument) && !direct {
			s.formAgain(w, r, s.actionView(r, oc, act, id, raw, nil), err.Error())
			return
		}
		s.fail(w, r, err)
		return
	}
	// Ergebnis „open“ (seit 0.59.0): {"object", "id"} – weiter zum Datensatz, z. B. zum
	// Entwurf, den die Aktion angelegt hat.
	if o, ok := openOf(resp.Payload); ok && isHTMX(r) {
		loc, _ := json.Marshal(map[string]string{"path": "/open/" + pathEscape(o[0]) + "/" + pathEscape(o[1]), "target": "#main-content"})
		w.Header().Set("HX-Location", string(loc))
		w.Header().Set("HX-Trigger", `{"coremesh-close-modal": true}`)
		w.WriteHeader(http.StatusOK)
		return
	}
	v := view{objectCtx: oc, Action: *act, Result: resp.Payload, Modal: isHTMX(r),
		Toast: &toast{Level: "success", Message: s.T(r, "core.toast.executed", act.Label)}}
	if m, ok := resp.Payload.(map[string]any); ok {
		v.Message, _ = m["message"].(string)
	}
	v.ResultTable, v.Downloads, v.QRCodes = tableOf(resp.Payload), downloadsOf(resp.Payload), qrCodesOf(resp.Payload)
	v.CopyFields, v.Blocks = copyFieldsOf(resp.Payload), blocksOf(resp.Payload)
	if rep := oc.reportAction(); rep != nil && rep.Name == act.Name && id == "" {
		// Bericht: Maske mit den Eingaben, darunter das Ergebnis.
		rv := s.actionView(r, oc, act, "", raw, nil)
		rv.Modal, rv.Report = false, true
		rv.Result, rv.Message, rv.ResultTable, rv.Downloads, rv.QRCodes = v.Result, v.Message, v.ResultTable, v.Downloads, v.QRCodes
		rv.CopyFields, rv.Blocks = v.CopyFields, v.Blocks
		s.render(w, r, http.StatusOK, "report", rv, oc.Def.Title, oc.Object)
		return
	}
	// Übersicht neu laden: Die Liste hört auf dieses Ereignis; bei einer Aktion
	// am Datensatz lädt auch die Detailansicht neu (Kopfdaten, Abschnitte).
	w.Header().Set("HX-Trigger", changedTrigger(r, id != ""))
	s.render(w, r, http.StatusOK, "result", v, act.Label, oc.Object)
}

// --- Hilfsfunktionen ---------------------------------------------------------

// openOf: Ergebnis {"open": {"object": …, "id": …}} einer Aktion.
func openOf(payload any) ([2]string, bool) {
	m, _ := payload.(map[string]any)
	o, _ := m["open"].(map[string]any)
	obj, id := scalar(o["object"]), scalar(o["id"])
	if !objectRe.MatchString(obj) || id == "" {
		return [2]string{}, false
	}
	return [2]string{obj, id}, true
}

func pathEscape(s string) string { return url.PathEscape(s) }

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// staticHandler liefert /static/: zuerst aus staticDir (falls gesetzt), sonst
// die eingebetteten Dateien.
func staticHandler(staticDir string) http.Handler {
	sub, _ := fs.Sub(embeddedStatic, "static")
	embedded := http.FileServerFS(sub)
	if staticDir == "" {
		return embedded
	}
	local := http.FileServer(http.Dir(staticDir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fi, err := os.Stat(filepath.Join(staticDir, filepath.FromSlash(r.URL.Path))); err == nil && !fi.IsDir() {
			local.ServeHTTP(w, r)
			return
		}
		embedded.ServeHTTP(w, r)
	})
}

// parseActionForm liest ein normales oder ein Multipart-Formular (Dateifeld,
// höchstens limit Bytes im Speicher, der Rest in temporären Dateien).
func parseActionForm(r *http.Request, limit int64) error {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		return r.ParseMultipartForm(limit)
	}
	return r.ParseForm()
}

// readFiles übernimmt die Dateifelder: Inhalt als Text (UTF-8; sonst als
// Latin-1 gelesen), Dateiname in <Feld>_name.
func readFiles(r *http.Request, d metamodel.ObjectDefinition, limit int64, data map[string]any, errs map[string]string) {
	for _, f := range d.Fields {
		if f.Type != metamodel.TypeFile {
			continue
		}
		file, hdr, err := r.FormFile(f.Key)
		if err != nil {
			if f.Required {
				errs[f.Key] = "core.validation.required"
			}
			continue
		}
		b, err := io.ReadAll(io.LimitReader(file, limit+1))
		file.Close()
		switch {
		case err != nil:
			errs[f.Key] = "core.validation.file"
			continue
		case int64(len(b)) > limit:
			errs[f.Key] = "core.validation.file_size"
			continue
		}
		data[f.Key+"_name"] = filepath.Base(hdr.Filename)
		if f.Binary {
			data[f.Key], data[f.Key+"_type"] = base64.StdEncoding.EncodeToString(b), contentType(hdr.Header.Get("Content-Type"), b)
			continue
		}
		data[f.Key] = fileText(b)
	}
}

// contentType: MIME-Typ laut Browser, sonst aus dem Inhalt erkannt.
func contentType(declared string, b []byte) string {
	if t := strings.TrimSpace(declared); t != "" && t != "application/octet-stream" {
		return t
	}
	return http.DetectContentType(b)
}

func fileText(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}
