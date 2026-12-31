package main

// Presto (Opera 12.16) compatibility guard for the embedded web pages: the
// JS must stay ES5 and the layout must stay CSS2.1.

import (
	"regexp"
	"strings"
	"testing"
)

func TestFedletPagePrestoCompatible(t *testing.T) {
	pages := map[string]string{
		"fedlet.html":     fedletHTML,
		"fedconfig.html":  fedconfigHTML,
		"stfiledir.html":  stfiledirHTML,
		"sysinfo.html":    sysinfoHTML,
		"aryterlink.html": aryterlinkHTML,
		"plainapp.html":   plainappHTML,
		"nav.js":          navJS,
		"fedchat.html":    fedchatHTML,
	}
	cases := []struct {
		re   string
		what string
	}{
		{`=>`, "ES6 arrow function"},
		{`\b(let|const)\s`, "ES6 let/const"},
		{`\basync\s`, "ES6 async"},
		{`\bawait\s`, "ES6 await"},
		{`\bfetch\(`, "ES6 fetch()"},
		{`new Set`, "ES6 Set"},
		{`\.includes\(`, "ES6 includes()"},
		{`\.endsWith\(`, "ES6 endsWith()"},
		{`Object\.entries`, "ES2017 Object.entries"},
		{`\?\.`, "optional chaining"},
		{`catch\s*\(\s*_`, "ES2019 optional catch binding"},
		{"`", "ES6 template literal"},
		{`display:\s*(flex|grid)`, "modern flexbox/grid"},
		{`gap:`, "flex/grid gap"},
	}
	for name, page := range pages {
		for _, c := range cases {
			if regexp.MustCompile(c.re).MatchString(page) {
				t.Errorf("%s uses %s (%s); Opera 12.16/Presto does not support it", name, c.what, c.re)
			}
		}
	}
}

// TestButtonTitles keeps every button on the interactive pages self-describing:
// both are dense tool grids where an unlabeled button is unusable.
func TestButtonTitles(t *testing.T) {
	pages := map[string]string{
		"aryterlink.html": aryterlinkHTML,
		"plainapp.html":   plainappHTML,
	}
	re := regexp.MustCompile(`<button\b[^>]*>`)
	for name, page := range pages {
		for _, tag := range re.FindAllString(page, -1) {
			if !strings.Contains(tag, "title=") {
				t.Errorf("%s: button without title: %s", name, tag)
			}
		}
	}
}
