package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestVerbArgs: Ziel und Muster sind Positionsargumente, CLI-Optionen gehen an
// flag, alles andere ist Parameter der Action (auch --param k=v).
func TestVerbArgs(t *testing.T) {
	p := params{}
	pos, flags := verbArgs([]string{"CompanyCode.get", "--id=2000", "--out", "x.json", "--format=json", "--param", "q=1", "--flag"}, p)
	if !reflect.DeepEqual(pos, []string{"CompanyCode.get"}) || !reflect.DeepEqual(flags, []string{"--out=x.json", "--format=json"}) {
		t.Fatalf("pos %v flags %v", pos, flags)
	}
	if p["id"] != "2000" || p["q"] != 1.0 || p["flag"] != "true" {
		t.Fatalf("Parameter: %v", p)
	}
	if pos, _ := verbArgs([]string{"hook", "contract.activate"}, params{}); len(pos) != 2 {
		t.Fatalf("details hook: %v", pos)
	}
}

func TestMatches(t *testing.T) {
	for _, c := range []struct {
		pattern, name string
		want          bool
	}{
		{"", "Contract", true}, {"contract*", "ContractLoan", true}, {"*loan", "ContractLoan", true},
		{"Bank", "BankAccount", true}, {"Bank?ccount", "BankAccount", true}, {"Loan*", "ContractLoan", false},
	} {
		if got := matches(c.pattern, c.name); got != c.want {
			t.Errorf("matches(%q, %q) = %v", c.pattern, c.name, got)
		}
	}
}

// TestFieldParams: Textfelder bleiben Text (--company_code=2000), Zahl und
// Schalter nach Feldtyp, id immer Text, data als JSON; Datei-Felder lokal gelesen.
func TestFieldParams(t *testing.T) {
	var def defResponse
	def.Definition.Name = "X"
	for _, f := range []struct{ key, typ string }{{"company_code", "text"}, {"amount", "number"}, {"active", "boolean"}, {"file", "file"}} {
		def.Definition.Fields = append(def.Definition.Fields, fieldDef{Key: f.key, Type: f.typ})
	}
	path := filepath.Join(t.TempDir(), "k.csv")
	if err := os.WriteFile(path, []byte("a;b\n1;2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := params{"company_code": "2000", "amount": "12,5", "active": "true", "id": "1000", "data": `{"a":1}`, "file": path, "other": "7"}
	if err := convertParams(fieldParams(&def), p); err != nil {
		t.Fatal(err)
	}
	if err := readFileFields(&def, p); err != nil {
		t.Fatal(err)
	}
	want := params{"company_code": "2000", "amount": 12.5, "active": true, "id": "1000", "data": map[string]any{"a": 1.0},
		"file": "a;b\n1;2\n", "file_name": "k.csv", "other": 7.0}
	if !reflect.DeepEqual(p, want) {
		t.Fatalf("%v", p)
	}
}

// TestBinaryFileField: Binary-Dateifelder gehen Base64-kodiert mit MIME-Typ –
// ein Kontoauszug in ISO-8859-1 ist kein gültiges UTF-8 und scheiterte sonst im Protokoll.
func TestBinaryFileField(t *testing.T) {
	var def defResponse
	def.Definition.Fields = []fieldDef{{Key: "file", Type: "file", Binary: true}}
	path := filepath.Join(t.TempDir(), "auszug.csv")
	raw := []byte("\"Ums\xe4tze\";1\n")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	p := params{"file": path}
	if err := readFileFields(&def, p); err != nil {
		t.Fatal(err)
	}
	if p["file"] != base64.StdEncoding.EncodeToString(raw) || p["file_name"] != "auszug.csv" || !strings.HasPrefix(p["file_type"].(string), "text/csv") {
		t.Fatalf("%v", p)
	}
}

// TestActionData: Felder einer Aktion am Datensatz gehen nach data, id bleibt oben.
func TestActionData(t *testing.T) {
	var def defResponse
	def.Definition.Actions = append(def.Definition.Actions, struct {
		Name   string   `json:"name"`
		Kind   string   `json:"kind"`
		Label  string   `json:"label"`
		Fields []string `json:"fields"`
		Record bool     `json:"record"`
	}{Name: "importFile", Record: true, Fields: []string{"import_format", "file"}})
	p := params{"id": "1000|GIRO", "file": "eA==", "file_name": "a.csv", "file_type": "text/csv", "import_format": "COBA"}
	actionData(&def, "importFile", p)
	want := params{"id": "1000|GIRO", "data": map[string]any{"file": "eA==", "file_name": "a.csv", "file_type": "text/csv", "import_format": "COBA"}}
	if !reflect.DeepEqual(p, want) {
		t.Fatalf("%v", p)
	}
	p = params{"id": "1", "data": map[string]any{"x": 1}, "file": "y"}
	actionData(&def, "importFile", p)
	if p["file"] != "y" {
		t.Fatalf("data vorgegeben: %v", p)
	}
}
