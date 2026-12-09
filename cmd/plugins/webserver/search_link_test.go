package main

import "testing"

func TestSafeLinkInternal(t *testing.T) {
	for href, want := range map[string]bool{
		"/open/DmsDocument/5aab5017": true,
		"/m/ftss/FtssEntry?q=umlauf": true,
		"/open/":                     false,
		"//evil.example/x":           false,
		"/open//evil.example":        false,
		"/open/../login":             false,
		"/open/X/\"><script>":        false,
		"/login":                     false,
		"javascript:alert(1)":        false,
		"https://example.org":        true,
	} {
		if got := safeLink(href); got != want {
			t.Errorf("safeLink(%q) = %v, erwartet %v", href, got, want)
		}
	}
}
