package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Ausprägungen mit eigener Pluginliste (Package.Plugins): Der Stand bringt die
// Konfiguration aller Plugins mit, der Host scheitert aber an einem konfigurierten
// Plugin ohne Programm. Darum legt das Werkzeug beim Einrichten eines Stands die
// Konfigurationsdateien beiseite, deren Plugins alle nicht zur Ausprägung gehören –
// nach releases/<stand>/configs/<excludedDir>/ (der Host liest keine Unterordner).
// Interne Plugins des Hosts (keine Bausteine im Manifest) bleiben immer.

const excludedDir = "nicht-in-auspraegung"

// packageConfigs stellt die Konfiguration eines Stands auf die Ausprägung ein und
// liefert die beiseitegelegten Plugins.
func (in *installation) packageConfigs(m *Manifest, pkg string) ([]string, error) {
	p, ok := m.Packages[pkg]
	if !ok {
		return nil, fmt.Errorf("Stand %s hat keine Ausprägung %q", m.Release, pkg)
	}
	dir := in.path("releases", m.Release, "configs")
	off := filepath.Join(dir, excludedDir)
	// zuerst alles zurück (die Ausprägung kann sich geändert haben)
	if back, _ := filepath.Glob(filepath.Join(off, "*.yaml")); len(back) > 0 {
		for _, f := range back {
			if err := os.Rename(f, filepath.Join(dir, filepath.Base(f))); err != nil {
				return nil, err
			}
		}
	}
	if len(p.Plugins) == 0 {
		return nil, nil
	}
	component := map[string]bool{}
	for _, c := range m.Components {
		if c.Kind == kindPlugin {
			component[c.Name] = true
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.yaml"))
	sort.Strings(files)
	var dropped []string
	for _, f := range files {
		names, err := configPlugins(f)
		if err != nil || len(names) == 0 {
			continue
		}
		keep := false
		for _, n := range names {
			if !component[n] || contains(p.Plugins, n) {
				keep = true
			}
		}
		if keep {
			continue
		}
		if err := os.MkdirAll(off, 0o755); err != nil {
			return nil, err
		}
		if err := os.Rename(f, filepath.Join(off, filepath.Base(f))); err != nil {
			return nil, err
		}
		dropped = append(dropped, names...)
	}
	sort.Strings(dropped)
	return dropped, nil
}

// configPlugins: die Plugins einer Konfigurationsdatei (Schlüssel unter plugins:).
func configPlugins(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Plugins map[string]any `yaml:"plugins"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	var out []string
	for n := range doc.Plugins {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

func joinNames(l []string) string { return strings.Join(l, ", ") }
