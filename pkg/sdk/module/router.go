package module

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"

	"github.com/coremesh-labs/coremesh/pkg/sdk"
	"github.com/coremesh-labs/coremesh/pkg/sdk/metamodel"
)

// HandlerFunc bedient eine Action eines Objects.
type HandlerFunc func(ctx context.Context, req sdk.Request) (sdk.Response, error)

// ReadFunc liefert eine Action eines Objects als Datenstrom (sdk.Reader).
type ReadFunc func(ctx context.Context, req sdk.Request, w sdk.RowWriter) (sdk.ReadEnd, error)

// Router nimmt die Routen eines Moduls auf. Jedes Modul erhält einen eigenen
// Router; ein Object gehört genau einem Modul.
//
//	func (m *Module) RegisterRoutes(r *module.Router) {
//		r.Object("BusinessPartner").
//			Describe(bpDefinition).
//			Handle("list", m.list).
//			Handle("get", m.get)
//		r.Object("PartnerRoleType").Section("Kataloge").Describe(…).Handle(…)
//	}
type Router struct {
	module    string
	objects   []*ObjectRoutes
	commands  []metamodel.CommandDefinition
	dashboard *metamodel.DashboardRef
	errs      *[]error
	owners    map[string]string // Object -> Modul (über alle Module eines Plugins)
	menus     map[string]string // Object -> Bereich der Navigation (Router.Menu)
}

// Menu ordnet Objects des Moduls einem Bereich der Navigation zu – metamodel.MenuPosition
// (Positionen: Unter-Tabellen wie Rechnungspositionen, unten im Menü) bzw.
// metamodel.MenuSettings (bei den Einstellungen, ohne die Rechte von Customizing).
// Eine Zeile je Plugin hält die Zuordnung an einer Stelle; Objects dürfen später
// registriert werden (z. B. über crud.Set.Register).
func (r *Router) Menu(area string, objects ...string) {
	if r.menus == nil {
		r.menus = map[string]string{}
	}
	for _, o := range objects {
		r.menus[o] = area
	}
}

// ObjectRoutes sind die Actions eines Objects.
type ObjectRoutes struct {
	r        *Router
	name     string
	section  string
	custom   bool   // Einstellung (ModuleDefinition.Customizing)
	menu     string // Bereich der Navigation (ModuleObject.Menu)
	def      *metamodel.ObjectDefinition
	actions  []string
	handlers map[string]HandlerFunc
	reads    []string // Actions, die zusätzlich als Datenstrom abrufbar sind
	readers  map[string]ReadFunc
}

var (
	objectRe = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
	actionRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)
)

// reserved sind Objects der Lebenszyklus- bzw. Core-Plugins.
var reserved = map[string]bool{sdk.ObjectDBSchema: true, sdk.ObjectCatalog: true, "SystemEvent": true}

func (r *Router) fail(format string, args ...any) {
	*r.errs = append(*r.errs, fmt.Errorf("Modul %s: "+format, append([]any{r.module}, args...)...))
}

// Object meldet ein Object des Moduls an.
func (r *Router) Object(name string) *ObjectRoutes {
	o := &ObjectRoutes{r: r, name: name, handlers: map[string]HandlerFunc{}, readers: map[string]ReadFunc{}}
	switch {
	case !objectRe.MatchString(name):
		r.fail("Object %q muss %s entsprechen", name, objectRe)
	case reserved[name]:
		r.fail("Object %s ist reserviert", name)
	case r.owners[name] != "":
		r.fail("Object %s gehört bereits zu Modul %s", name, r.owners[name])
	default:
		r.owners[name] = r.module
		r.objects = append(r.objects, o)
	}
	return o
}

// Section ordnet das Object in der Navigation des Moduls einer Gruppe zu.
func (o *ObjectRoutes) Section(title string) *ObjectRoutes {
	o.section = title
	return o
}

// Menu ordnet das Object einem Bereich der Navigation zu (metamodel.MenuPosition:
// Positionen, metamodel.MenuSettings: Einstellungen ohne Customizing-Rechte).
func (o *ObjectRoutes) Menu(area string) *ObjectRoutes {
	o.menu = area
	return o
}

// Customizing kennzeichnet das Object (bzw. den Service) als Einstellung –
// Kategorien, Arten, Kataloge, Einrichtung (ModuleDefinition.Customizing).
func (o *ObjectRoutes) Customizing() *ObjectRoutes {
	o.custom = true
	return o
}

// Describe hinterlegt das Metamodell (Oberfläche). Objects ohne Metamodell
// sind nur per API erreichbar und erscheinen nicht in der Navigation.
func (o *ObjectRoutes) Describe(def metamodel.ObjectDefinition) *ObjectRoutes {
	if def.Name == "" {
		def.Name = o.name
	}
	if def.Name != o.name {
		o.r.fail("Metamodell %s passt nicht zu Object %s", def.Name, o.name)
		return o
	}
	o.def = &def
	return o
}

// Handle registriert eine Action.
func (o *ObjectRoutes) Handle(action string, h HandlerFunc) *ObjectRoutes {
	switch {
	case !actionRe.MatchString(action):
		o.r.fail("%s: Action %q muss %s entsprechen", o.name, action, actionRe)
	case h == nil:
		o.r.fail("%s.%s: Handler ist nil", o.name, action)
	case o.handlers[action] != nil:
		o.r.fail("%s.%s doppelt registriert", o.name, action)
	default:
		o.handlers[action] = h
		o.actions = append(o.actions, action)
	}
	return o
}

// Read macht eine mit Handle registrierte Action zusätzlich als Datenstrom
// abrufbar (Capability.ReadActions). Berechtigt wird über dieselbe Action:
//
//	r.Object("JournalEntryItem").Handle("list", m.list).Read("list", m.readList)
func (o *ObjectRoutes) Read(action string, f ReadFunc) *ObjectRoutes {
	switch {
	case !actionRe.MatchString(action):
		o.r.fail("%s: Read-Action %q muss %s entsprechen", o.name, action, actionRe)
	case f == nil:
		o.r.fail("%s.%s: Read ist nil", o.name, action)
	case o.readers[action] != nil:
		o.r.fail("%s.%s: Read doppelt registriert", o.name, action)
	default:
		o.readers[action] = f
		o.reads = append(o.reads, action)
	}
	return o
}

// Command meldet einen Konsolenbefehl an: `console <modul>:<name> --param=wert`
// ruft object.action des Moduls mit den Parametern auf.
//
//	r.Command(metamodel.CommandDefinition{Name: "load-coa", Object: "ChartOfAccounts", Action: "load",
//		Params: []metamodel.CommandParam{{Name: "chart", Required: true}, {Name: "file", File: true}}})
func (r *Router) Command(c metamodel.CommandDefinition) {
	r.commands = append(r.commands, c)
}

// Dashboard meldet die Action an, die den Status des Moduls liefert
// (metamodel.DashboardResponse): Zahlen an der Kachel der Startseite und die
// Übersicht des Moduls.
//
//	r.Object("ProcurementDashboard").Handle("status", m.dashboardAction)
//	r.Dashboard("ProcurementDashboard", "status")
func (r *Router) Dashboard(object, action string) {
	r.dashboard = &metamodel.DashboardRef{Object: object, Action: action}
}

// check prüft das Ergebnis von RegisterRoutes.
func (r *Router) check() {
	for name, area := range r.menus {
		if !slices.ContainsFunc(r.objects, func(o *ObjectRoutes) bool { return o.name == name }) {
			r.fail("Menü %s: Object %s gehört nicht zum Modul", area, name)
		}
	}
	if len(r.objects) == 0 {
		r.fail("registriert keine Objects")
	}
	for _, o := range r.objects {
		if len(o.actions) == 0 {
			r.fail("Object %s hat keine Actions", o.name)
		}
		for _, a := range o.reads {
			if o.handlers[a] == nil {
				o.r.fail("Object %s: Read-Action %s ist nicht mit Handle registriert", o.name, a)
			}
		}
		if o.def != nil && o.def.FormState != "" && o.handlers[o.def.FormState] == nil {
			r.fail("Object %s: FormState-Action %s ist nicht registriert", o.name, o.def.FormState)
		}
	}
	if d := r.dashboard; d != nil {
		i := slices.IndexFunc(r.objects, func(o *ObjectRoutes) bool { return o.name == d.Object })
		if i < 0 || r.objects[i].handlers[d.Action] == nil {
			r.fail("Dashboard: %s.%s ist keine Route des Moduls", d.Object, d.Action)
		}
	}
	for _, c := range r.commands {
		i := slices.IndexFunc(r.objects, func(o *ObjectRoutes) bool { return o.name == c.Object })
		if i < 0 || r.objects[i].handlers[c.Action] == nil {
			r.fail("Befehl %s: %s.%s ist keine Route des Moduls", c.Name, c.Object, c.Action)
		}
	}
}

// definition liefert die Modul-Definition für den Catalog: alle Objects mit
// Metamodell, in der Reihenfolge der Registrierung.
func (r *Router) definition(d Descriptor) metamodel.ModuleDefinition {
	md := metamodel.ModuleDefinition{Name: d.Name, Title: d.Title, Icon: d.Icon, Description: d.Description}
	for _, o := range r.objects {
		if o.def != nil {
			md.Objects = append(md.Objects, metamodel.ModuleObject{Object: o.name, Section: o.section, Menu: cmp.Or(o.menu, r.menus[o.name])})
		} else {
			md.Services = append(md.Services, o.name) // ohne Metamodell: nur JSON-API
		}
		if o.custom {
			md.Customizing = append(md.Customizing, o.name)
		}
	}
	md.Commands = r.commands
	md.Dashboard = r.dashboard
	return metamodel.ModuleKeys(md)
}
