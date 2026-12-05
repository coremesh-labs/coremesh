package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestPackageConfigs: Konfiguration fremder Plugins beiseite, interne und eigene bleiben,
// gemischte Dateien bleiben; ein Wechsel der Ausprägung holt alles zurück.
func TestPackageConfigs(t *testing.T) {
	in := &installation{dir: t.TempDir()}
	dir := in.path("releases", "R1", "configs")
	os.MkdirAll(dir, 0o755)
	files := map[string]string{
		"02-backup-plugin.yaml": "plugins:\n  backup:\n    kind: internal\n",
		"10-ledger.yaml":        "plugins:\n  ledger:\n    version: 1.0.0\n",
		"20-realestate.yaml":    "plugins:\n  realestate:\n    version: 1.0.0\n",
		"29-heatcost.yaml":      "plugins:\n  heatcost:\n    version: 1.0.0\n",
		"30-mixed.yaml":         "plugins:\n  contract:\n    version: 1.0.0\n  opcost:\n    version: 1.0.0\n",
		"01-system.yaml":        "host:\n  plugin_dir: x\n",
	}
	for n, c := range files {
		os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644)
	}
	var comps []Component
	for _, n := range []string{"ledger", "realestate", "heatcost", "contract", "opcost"} {
		comps = append(comps, Component{Kind: kindPlugin, Name: n})
	}
	m := &Manifest{Release: "R1", Components: comps, Packages: map[string]Package{
		"vuv": {}, "privat": {Plugins: []string{"ledger", "contract"}}}}
	dropped, err := in.packageConfigs(m, "privat")
	if err != nil || joinNames(dropped) != "heatcost, realestate" {
		t.Fatalf("beiseite: %v %v", dropped, err)
	}
	for n := range files {
		_, err := os.Stat(filepath.Join(dir, n))
		gone := n == "20-realestate.yaml" || n == "29-heatcost.yaml"
		if gone != (err != nil) {
			t.Errorf("%s: beiseite=%v", n, err != nil)
		}
	}
	v, _ := readConfigs([]string{dir})
	if _, ok := v["realestate"]; ok {
		t.Fatal("readConfigs sieht beiseitegelegte Datei")
	}
	if dropped, _ := in.packageConfigs(m, "vuv"); len(dropped) != 0 {
		t.Fatalf("vuv: %v", dropped)
	}
	if _, err := os.Stat(filepath.Join(dir, "20-realestate.yaml")); err != nil {
		t.Fatal("beim Wechsel nicht zurückgeholt")
	}
}
