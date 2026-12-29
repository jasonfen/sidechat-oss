package main

import (
	"embed"
	"strings"
	"text/template"
)

// The HTML pages, copied byte for byte from server.ts's template literals
// with each ${…} turned into a template action.
//
// text/template, not html/template: html/template strips CSS and JS comments,
// so the pages would no longer match server.ts, and it would re-quote values
// that server.ts interpolates raw. Every value is raw here too, so pass only
// what server.ts passes: hex tokens and nonces, validated names, JSON.

//go:embed pages/*.html
var pagesFS embed.FS

var (
	watchLoginTmpl = mustPage("watch_login.html")
	adminLoginTmpl = mustPage("admin_login.html")
	healthTmpl     = mustPage("health.html")
)

func mustPage(name string) *template.Template {
	return template.Must(template.ParseFS(pagesFS, "pages/"+name))
}

type pageData struct {
	CSRF, Nonce string
}

func renderPage(t *template.Template, data any) string {
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		panic(err)
	}
	return b.String()
}
