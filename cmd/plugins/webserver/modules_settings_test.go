package main

import (
	"fmt"
	"testing"

	"github.com/coremesh-labs/coremesh/pkg/sdk/metamodel"
)

func TestWorkOnly(t *testing.T) {
	m := moduleInfo{Name: "partner", Customizing: []string{"Group"},
		Objects: []moduleObject{{Object: "Group"}, {Object: "Partner"}}}
	if got := m.workOnly(&user{}); len(got.Objects) != 2 {
		t.Fatalf("ohne Person: %v", got.Objects)
	}
	got := m.workOnly(&user{PersonaHideSettings: true})
	if len(got.Objects) != 1 || got.Objects[0].Object != "Partner" {
		t.Fatalf("Person ohne Einstellungen: %v", got.Objects)
	}
	if len(m.Objects) != 2 {
		t.Fatal("Original verändert")
	}
}

// TestNavAreas (0.70.0): Arbeit oben in den Gruppen des Moduls, darunter Einstellungen
// (Customizing und Menu settings), zuletzt Positionen; offen, wenn das aktive Object darin liegt.
func TestNavAreas(t *testing.T) {
	m := moduleInfo{Name: "proc", Customizing: []string{"InvoiceType"}, Objects: []moduleObject{
		{Object: "InvoiceType", Section: "Einstellungen"},
		{Object: "Invoice", Section: "Beschaffung"},
		{Object: "InvoiceItem", Section: "Beschaffung", Menu: metamodel.MenuPosition},
		{Object: "Keyword", Section: "Einstellungen", Menu: metamodel.MenuSettings},
		{Object: "Order", Section: "Beschaffung"},
		{Object: "Obligo", Section: "Auswertungen"},
	}}
	got := navSections(m, "InvoiceItem", "Einstellungen", "Positionen")
	var line []string
	for _, s := range got {
		var items []string
		for _, it := range s.Items {
			items = append(items, it.Object)
		}
		line = append(line, fmt.Sprintf("%s/%s%v open=%v", s.Area, s.Title, items, s.Open))
	}
	want := "[/Beschaffung[Invoice Order] open=false /Auswertungen[Obligo] open=false settings/Einstellungen[InvoiceType Keyword] open=false position/Positionen[InvoiceItem] open=true]"
	if fmt.Sprint(line) != want {
		t.Fatalf("Bereiche:\n %v\nerwartet\n %s", line, want)
	}
	if w := m.workOnly(&user{PersonaHideSettings: true}); len(w.Objects) != 4 {
		t.Fatalf("ohne Einstellungen: %v", w.Objects)
	}
}

// TestNavWork (0.73.0): Menu work holt ein Customizing-Object nach oben (Datensicherung) –
// auch für Personen ohne Einstellungen im Menü.
func TestNavWork(t *testing.T) {
	m := moduleInfo{Name: "backup", Customizing: []string{"BackupSetting"}, Objects: []moduleObject{
		{Object: "BackupSetting", Section: "Datensicherung", Menu: metamodel.MenuWork},
		{Object: "BackupSnapshot", Section: "Datensicherung"},
	}}
	got := navSections(m, "", "Einstellungen", "Positionen")
	if len(got) != 1 || got[0].Area != "" || len(got[0].Items) != 2 || got[0].Items[0].Object != "BackupSetting" {
		t.Fatalf("Bereiche: %+v", got)
	}
	if w := m.workOnly(&user{PersonaHideSettings: true}); len(w.Objects) != 2 {
		t.Fatalf("ohne Einstellungen: %v", w.Objects)
	}
}
