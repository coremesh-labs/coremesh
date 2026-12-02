package main

import (
	"encoding/base64"
	"fmt"
	"mime"
	"net/http"
	"strings"

	"github.com/coremesh-labs/coremesh/pkg/sdk"
	"github.com/coremesh-labs/coremesh/pkg/sdk/metamodel"
)

// Dateien von Datensätzen (SectionDefinition.Viewer, fester Link):
//
//	GET /file/{object}/{id}             Inhalt eingebettet (inline)
//	GET /file/{object}/{id}?download=1  als Download
//
// Der Inhalt kommt aus der Action metamodel.ContentAction des Objects – mit
// den Rechten des Benutzers; das Modul prüft wie bei get.

// inlineTypes: MIME-Typen, die der Browser eingebettet zeigen darf. Alles andere
// (HTML, SVG, Skripte …) geht nur als Download – kein fremdes Skript im
// Ursprung der Anwendung.
var inlineTypes = map[string]bool{
	"application/pdf": true, "image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true,
	"image/tiff": true, "image/bmp": true, "text/plain": true,
}

// pageCSP: HTML-Seite eines Moduls (Content.Page) – auch im eigenen Fenster abgeschottet.
const pageCSP = "sandbox; default-src 'none'; img-src data:; style-src 'unsafe-inline'; form-action 'none'; base-uri 'none'; frame-ancestors 'self'"

func (s *server) fileContent(w http.ResponseWriter, r *http.Request) {
	object, id := r.PathValue("object"), r.PathValue("id")
	resp, err := s.call(r, object, metamodel.ContentAction, map[string]any{"id": id})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var c metamodel.Content
	if err := sdk.Decode(resp.Payload, &c); err != nil {
		s.fail(w, r, err)
		return
	}
	b, err := base64.StdEncoding.DecodeString(c.Content)
	if err != nil {
		s.fail(w, r, fmt.Errorf("%w: Inhalt ist nicht Base64-kodiert: %v", sdk.ErrFailedPrecondition, err))
		return
	}
	typ, _, _ := mime.ParseMediaType(c.ContentType)
	if typ == "" {
		typ = http.DetectContentType(b)
		typ, _, _ = mime.ParseMediaType(typ)
	}
	// seit 0.64.7: Mail (.eml) als Ansicht mit Anhängen statt Download
	if (typ == "message/rfc822" || strings.HasSuffix(strings.ToLower(c.FileName), ".eml")) && r.URL.Query().Get("download") == "" {
		s.serveEML(w, r, object, id, c.FileName, b)
		return
	}
	// seit 0.71.0: Seite des Moduls (Content.Page), z. B. die Mail im Postausgang
	page := c.Page && typ == "text/html" && r.URL.Query().Get("download") == ""
	disposition := "inline"
	if page {
		typ += "; charset=utf-8"
	} else if r.URL.Query().Get("download") != "" || !inlineTypes[typ] {
		disposition = "attachment"
		if !inlineTypes[typ] {
			typ = "application/octet-stream"
		}
	}
	if typ == "text/plain" {
		typ += "; charset=utf-8"
	}
	h := w.Header()
	h.Set("Content-Type", typ)
	h.Set("X-Content-Type-Options", "nosniff")
	// Der Viewer bettet die Datei ein (iframe): nur aus der eigenen Anwendung,
	// sonst bleibt es bei DENY (securityHeaders).
	h.Set("X-Frame-Options", "SAMEORIGIN")
	csp := "frame-ancestors 'self'"
	if page { // eigener Ursprung, keine Skripte, nichts nachladen
		csp = pageCSP
	}
	h.Set("Content-Security-Policy", csp)
	h.Set("Cache-Control", "private, no-store")
	if name := strings.TrimSpace(c.FileName); name != "" {
		h.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": name}))
	} else {
		h.Set("Content-Disposition", disposition)
	}
	_, _ = w.Write(b)
}

// GET /preview/{object}/{id}?title=… (seit 0.60.0): Dialog mit dem eingebetteten Inhalt
// (Viewer) – z. B. ein Anhang direkt aus der Mail, ohne Herunterladen.
func (s *server) filePreview(w http.ResponseWriter, r *http.Request) {
	object, id := r.PathValue("object"), r.PathValue("id")
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	if title == "" {
		title = id
	}
	s.render(w, r, http.StatusOK, "preview", map[string]any{"Title": title, "URL": fileURL(object, id)}, title, "")
}

// FileURL: fester Link auf den Inhalt eines Datensatzes.
func fileURL(object, id string) string { return "/file/" + object + "/" + pathEscape(id) }
