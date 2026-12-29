package main

import (
	"embed"
	"net/http"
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

var chatTmpl = mustPage("chat.html")

type chatPageData struct {
	Username, Token, Nonce string
	CanPost, IsAdmin       bool
}

// GET / — the chat page, for a User's cookie session. 2.10.0: ?room= names
// the room to show; one this User can't read (left it, or superuser switched
// off) redirects to their first readable room, general if they're in it.
func handleChatPage(w http.ResponseWriter, r *http.Request) {
	obs := st(r).observer
	token := getCookie(r, "observer_session")
	ref := r.URL.Query().Get("room")
	p := principalOf(r)
	if room, _, _ := resolveRoomRef(p, ref, false); room == nil || roomAccess(p, room) == "none" {
		var first Row
		ids := readableRoomIds(p)
		for _, id := range ids {
			if id == int64(GENERAL_ROOM_ID) {
				first = getRoom(GENERAL_ROOM_ID)
			}
		}
		if first == nil && len(ids) > 0 {
			first = getRoom(ids[0])
		}
		// In no room at all: serve the empty page rather than loop.
		if first != nil && first.Str("slug") != ref {
			redirect(w, "/?room="+encodeURIComponent(first.Str("slug")), 302)
			return
		}
	}
	writeHTML(w, 200, renderPage(chatTmpl, chatPageData{
		Username: obs.Str("username"), Token: token, Nonce: st(r).cspNonce,
		CanPost: truthy(obs.Get("can_post")), IsAdmin: obs.Str("role") == "admin",
	}))
}
