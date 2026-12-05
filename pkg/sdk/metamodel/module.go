package metamodel

import (
	"errors"
	"fmt"
	"regexp"
)

// ModuleDefinition beschreibt ein fachliches Modul: eine Gruppe
// zusammengehöriger Business-Objects mit eigenem Namensraum.
//
// Ein Plugin (Prozess) bedient ein oder mehrere Module. Der WebServer
// registriert ausschließlich Module: Er bindet jedes unter
// /m/<Name>/… (Oberfläche) und /api/v1/<Name>/… (JSON) ein. Objects, die
// keinem Modul angehören, sind über den WebServer nicht erreichbar.
type ModuleDefinition struct {
	Name           string         `json:"name"`                      // Namensraum (URL-Segment), z. B. "businesspartner"
	Title          string         `json:"title"`                     // z. B. "Geschäftspartner"
	Icon           string         `json:"icon,omitempty"`            // Icon-CSS-Klasse
	Description    string         `json:"description,omitempty"`     // Kurzbeschreibung (Startseite)
	TitleKey       string         `json:"title_key,omitempty"`       // Übersetzungsschlüssel (i18n)
	DescriptionKey string         `json:"description_key,omitempty"` // Übersetzungsschlüssel (i18n)
	Objects        []ModuleObject `json:"objects"`                   // Reihenfolge = Navigation; das erste ist die Einstiegsseite
	// Services sind Objects des Moduls ohne Metamodell (z. B. Tags): nur über die
	// JSON-API /api/v1/<Name>/<Object>/<Action> erreichbar, nicht in der Navigation.
	Services []string `json:"services,omitempty"`
	// Customizing sind die Objects und Services des Moduls, die Einstellungen sind
	// (Kategorien, Arten, Kataloge, Kontenplan, Einrichtung). Modulrollen (iam):
	// Sachbearbeiter lesen sie nur, Fachverantwortliche dürfen sie ändern.
	Customizing []string `json:"customizing,omitempty"`
	// Commands sind Konsolenbefehle des Moduls: `console <modul>:<befehl> --param=wert`
	// ruft Object.Action mit den Parametern auf (z. B. ledger:load-coa).
	Commands []CommandDefinition `json:"commands,omitempty"`
	// Dashboard: Action, die den Status des Moduls liefert (DashboardResponse) –
	// Zahlen an der Kachel der Startseite und die Übersicht des Moduls.
	Dashboard *DashboardRef `json:"dashboard,omitempty"`
}

// DashboardRef nennt die Action eines Objects bzw. Services des Moduls, die den
// Status liefert. Aufruf ohne Payload; die Action zählt nur, was der Benutzer lesen darf.
type DashboardRef struct {
	Object string `json:"object"`
	Action string `json:"action"`
}

// DashboardResponse ist der Status eines Moduls: Summary steht an der Kachel des
// Moduls auf der Startseite (wenige Zahlen: was ist zu tun), Tiles sind die Kacheln
// der Übersicht des Moduls (z. B. Rechnungen, Aufträge bzw. je Vorgangsart).
type DashboardResponse struct {
	Summary []DashboardFigure `json:"summary,omitempty"`
	Tiles   []DashboardTile   `json:"tiles,omitempty"`
}

// DashboardTile ist eine Kachel der Übersicht eines Moduls. Object und Query
// führen zur Liste (Filter wie in der Filterleiste).
type DashboardTile struct {
	Key      string            `json:"key"`
	Title    string            `json:"title"`
	TitleKey string            `json:"title_key,omitempty"` // Übersetzungsschlüssel (i18n)
	Icon     string            `json:"icon,omitempty"`
	Object   string            `json:"object,omitempty"`
	Query    map[string]string `json:"query,omitempty"`
	Figures  []DashboardFigure `json:"figures,omitempty"`
}

// DashboardFigure ist eine Zahl mit Beschriftung, z. B. „fällig 3“. Text ergänzt
// sie (etwa ein Betrag), Tone färbt sie (ToneAttention, ToneDanger …), wenn sie
// nicht null ist. Object und Query führen zur gefilterten Liste.
type DashboardFigure struct {
	Label    string            `json:"label"`
	LabelKey string            `json:"label_key,omitempty"` // Übersetzungsschlüssel (i18n)
	Count    int64             `json:"count"`
	Text     string            `json:"text,omitempty"`
	Tone     string            `json:"tone,omitempty"`
	Object   string            `json:"object,omitempty"`
	Query    map[string]string `json:"query,omitempty"`
	// First (seit WebServer 0.72.0): steht auf den Kacheln der Personen vor den Zahlen der
	// anderen Module, z. B. neue Eingänge.
	First bool `json:"first,omitempty"`
}

// CommandDefinition ist ein Konsolenbefehl eines Moduls.
type CommandDefinition struct {
	Name        string         `json:"name"`   // kebab-case, z. B. "load-coa"
	Object      string         `json:"object"` // eigenes Object oder eigener Service
	Action      string         `json:"action"`
	Description string         `json:"description,omitempty"`
	Params      []CommandParam `json:"params,omitempty"`
}

// CommandParam ist ein Parameter eines Konsolenbefehls. File: Der Wert ist ein
// lokaler Dateipfad; die CLI liest die Datei und sendet ihren Inhalt (JSON
// geparst, sonst als Text) – so laden Befehle Daten vom Rechner des Benutzers.
// Type: wie die CLI den Wert umwandelt – text (Standard: immer Text, auch
// --company=2000), number, boolean oder json.
type CommandParam struct {
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Required    bool      `json:"required,omitempty"`
	File        bool      `json:"file,omitempty"`
	Type        ParamType `json:"type,omitempty"`
}

// ParamType: Datentyp eines Befehlsparameters (leer = ParamText).
type ParamType string

const (
	ParamText    ParamType = "text"
	ParamNumber  ParamType = "number"
	ParamBoolean ParamType = "boolean"
	ParamJSON    ParamType = "json"
)

// ModuleObject ordnet ein Business-Object einem Modul zu.
type ModuleObject struct {
	Object     string `json:"object"`
	Section    string `json:"section,omitempty"`     // Gruppe in der Navigation, z. B. "Kataloge"
	SectionKey string `json:"section_key,omitempty"` // Übersetzungsschlüssel der Gruppe (i18n)
	// Menu (seit 2026-12): Bereich in der Navigation – leer = Arbeitsbereich oben
	// (Customizing-Objects stehen bei den Einstellungen), MenuSettings = bei den
	// Einstellungen ohne die Rechte von Customizing, MenuPosition = Positionen
	// (Unter-Tabellen wie Rechnungspositionen) im dritten Bereich, MenuWork (seit
	// WebServer 0.73.0) = Arbeitsbereich oben auch für ein Customizing-Object –
	// die Rechte von Customizing gelten weiter (z. B. Datensicherung: die
	// Einstellung ist der Hauptpunkt des Moduls, ändern nur Fachverantwortliche).
	Menu string `json:"menu,omitempty"`
}

// Bereiche der Navigation (ModuleObject.Menu).
const (
	MenuSettings = "settings"
	MenuPosition = "position"
	MenuWork     = "work"
)

var moduleRe = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

var (
	commandRe = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	paramRe   = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
)

// ValidModuleName: Kleinbuchstaben, Ziffern und "-", beginnt mit einem Buchstaben.
func ValidModuleName(name string) bool {
	return len(name) >= 2 && len(name) <= 40 && moduleRe.MatchString(name) && !reservedModules[name]
}

// Validate prüft ein Modul gegen die Objects, die dasselbe Plugin
// definiert (defined): Ein Modul bündelt nur eigene Objects.
func (m ModuleDefinition) Validate(defined map[string]bool) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if !ValidModuleName(m.Name) {
		add("Modul %q: name muss %s entsprechen (2–40 Zeichen)", m.Name, moduleRe)
	}
	if m.Title == "" {
		add("Modul %s: title fehlt", m.Name)
	}
	if len(m.Objects) == 0 {
		add("Modul %s: enthält keine Objects", m.Name)
	}
	seen := map[string]bool{}
	for _, o := range m.Objects {
		switch {
		case seen[o.Object]:
			add("Modul %s: Object %s doppelt", m.Name, o.Object)
		case !defined[o.Object]:
			add("Modul %s: Object %s ist kein eigenes Object mit Metamodell", m.Name, o.Object)
		}
		if o.Menu != "" && o.Menu != MenuSettings && o.Menu != MenuPosition && o.Menu != MenuWork {
			add("Modul %s: Object %s: menu %q unbekannt (%s, %s, %s)", m.Name, o.Object, o.Menu, MenuSettings, MenuPosition, MenuWork)
		}
		seen[o.Object] = true
	}
	for _, s := range m.Services {
		if !objectRe.MatchString(s) || seen[s] {
			add("Modul %s: Service %q ungültig oder auch als Object eingetragen", m.Name, s)
		}
		seen[s] = true
	}
	for _, c := range m.Customizing {
		if !seen[c] {
			add("Modul %s: Einstellung %s ist kein Object oder Service des Moduls", m.Name, c)
		}
	}
	cmds := map[string]bool{}
	for _, c := range m.Commands {
		switch {
		case !commandRe.MatchString(c.Name) || cmds[c.Name]:
			add("Modul %s: Befehl %q ungültig (kebab-case) oder doppelt", m.Name, c.Name)
		case !seen[c.Object]:
			add("Modul %s: Befehl %s ruft %s – kein Object oder Service des Moduls", m.Name, c.Name, c.Object)
		}
		cmds[c.Name] = true
		for _, p := range c.Params {
			if !paramRe.MatchString(p.Name) {
				add("Modul %s: Befehl %s: Parameter %q ungültig", m.Name, c.Name, p.Name)
			}
		}
	}
	return errors.Join(errs...)
}
