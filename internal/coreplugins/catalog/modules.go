package catalog

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	"github.com/coremesh-labs/coremesh/pkg/sdk"
	"github.com/coremesh-labs/coremesh/pkg/sdk/metamodel"
)

// ModuleInfo ist ein fachliches Modul mit Darstellung und Verfügbarkeit.
type ModuleInfo struct {
	Name        string                        `json:"name"`
	Title       string                        `json:"title"`
	Icon        string                        `json:"icon,omitempty"`
	Description string                        `json:"description,omitempty"`
	Plugin      string                        `json:"plugin"`    // Plugin, das das Modul bedient
	Available   bool                          `json:"available"` // mindestens ein Object aufrufbar
	Objects     []ModuleObjectInfo            `json:"objects"`
	Services    []string                      `json:"services,omitempty"`    // Objects ohne Metamodell (nur JSON-API)
	Commands    []metamodel.CommandDefinition `json:"commands,omitempty"`    // Konsolenbefehle (console <modul>:<befehl>)
	Customizing []string                      `json:"customizing,omitempty"` // Einstellungen (Modulrollen in iam)
	Dashboard   *metamodel.DashboardRef       `json:"dashboard,omitempty"`   // Action mit dem Status des Moduls

	TitleKey       string `json:"title_key,omitempty"`
	DescriptionKey string `json:"description_key,omitempty"`
}

// ModuleObjectInfo ist ein Object eines Moduls.
type ModuleObjectInfo struct {
	Object     string `json:"object"`
	Title      string `json:"title"`
	Icon       string `json:"icon,omitempty"`
	Section    string `json:"section,omitempty"`
	Available  bool   `json:"available"`
	TitleKey   string `json:"title_key,omitempty"`
	SectionKey string `json:"section_key,omitempty"`
	Menu       string `json:"menu,omitempty"` // Bereich der Navigation (metamodel.ModuleObject.Menu)
}

// moduleOwner sucht das Plugin, das das Modul name in diesem Lauf
// registriert hat. Aufrufer hält p.mu.
func (p *Plugin) moduleOwner(name string) (string, bool) {
	for _, plugin := range slices.Sorted(maps.Keys(p.modules)) {
		for _, md := range p.modules[plugin].Modules {
			if md.Name == name {
				return plugin, true
			}
		}
	}
	return "", false
}

// listModules liefert alle Module, sortiert nach Titel. Verfügbarkeit kommt
// live aus den Routen. includeUnavailable ergänzt Module aus dem Cache
// (Plugin läuft gerade nicht) und Module ohne aufrufbares Object.
func (p *Plugin) listModules(includeUnavailable bool) []ModuleInfo {
	available := map[string]bool{}
	for _, e := range p.source() {
		available[e.Object] = true
	}

	p.mu.RLock()
	entries := map[string]*moduleEntry{}
	if includeUnavailable {
		maps.Copy(entries, p.cached)
	}
	maps.Copy(entries, p.modules) // registriert schlägt Cache
	p.mu.RUnlock()

	out := []ModuleInfo{}
	seen := map[string]bool{}
	for _, plugin := range slices.Sorted(maps.Keys(entries)) {
		e := entries[plugin]
		titles := map[string][3]string{}
		for _, d := range e.Objects {
			titles[d.Name] = [3]string{d.Title, d.Icon, d.TitleKey}
		}
		for _, md := range e.Modules {
			if seen[md.Name] {
				continue
			}
			seen[md.Name] = true
			mi := ModuleInfo{Name: md.Name, Title: md.Title, Icon: md.Icon, Description: md.Description,
				Plugin: plugin, Objects: []ModuleObjectInfo{}, Services: md.Services, Commands: md.Commands, Customizing: md.Customizing, Dashboard: md.Dashboard, TitleKey: md.TitleKey, DescriptionKey: md.DescriptionKey}
			for _, o := range md.Objects {
				t := titles[o.Object]
				oi := ModuleObjectInfo{Object: o.Object, Title: t[0], Icon: t[1], Section: o.Section, Available: available[o.Object],
					TitleKey: t[2], SectionKey: o.SectionKey, Menu: o.Menu}
				mi.Available = mi.Available || oi.Available
				mi.Objects = append(mi.Objects, oi)
			}
			if mi.Available || includeUnavailable {
				out = append(out, mi)
			}
		}
	}
	slices.SortFunc(out, func(a, b ModuleInfo) int { return cmp.Or(cmp.Compare(a.Title, b.Title), cmp.Compare(a.Name, b.Name)) })
	return out
}

func (p *Plugin) getModule(name string) (sdk.Response, error) {
	if name == "" {
		return sdk.Response{}, fmt.Errorf("%w: module fehlt", sdk.ErrInvalidArgument)
	}
	for _, m := range p.listModules(true) {
		if m.Name == name {
			return sdk.Response{Payload: m}, nil
		}
	}
	return sdk.Response{}, fmt.Errorf("%w: Modul %q", sdk.ErrNotFound, name)
}

// moduleOf liefert das Modul, zu dem object gehört ("" = keines).
func (p *Plugin) moduleOf(object string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, src := range []map[string]*moduleEntry{p.modules, p.cached} {
		for _, plugin := range slices.Sorted(maps.Keys(src)) {
			for _, md := range src[plugin].Modules {
				for _, o := range md.Objects {
					if o.Object == object {
						return md.Name
					}
				}
			}
		}
	}
	return ""
}

// translations liefert die Übersetzungen aller Module in einer Sprache –
// mit Rückfall auf de für fehlende Schlüssel. Eingetragen sind Plugins, die
// in diesem Lauf registriert haben, sonst der Stand aus dem Cache.
func (p *Plugin) translations(locale string) (sdk.Response, error) {
	loc := metamodel.NormalizeLocale(locale)
	if loc == "" {
		return sdk.Response{}, fmt.Errorf("%w: Sprache %q nicht unterstützt (%v)", sdk.ErrInvalidArgument, locale, metamodel.Locales)
	}
	p.mu.RLock()
	entries := map[string]*moduleEntry{}
	maps.Copy(entries, p.cached)
	maps.Copy(entries, p.modules)
	p.mu.RUnlock()
	out := map[string]string{}
	for _, plugin := range slices.Sorted(maps.Keys(entries)) {
		tr := entries[plugin].Translations
		for _, l := range []string{metamodel.LocaleDE, loc} { // de zuerst, dann überschreibt die Sprache
			maps.Copy(out, tr[l])
		}
	}
	return sdk.Response{Payload: map[string]any{"locale": loc, "translations": out}}, nil
}
