package main

import (
	"io"
	"net/http"
	"os"
	"regexp"
)

// --- Versions ---

// GET /version — release version + build SHA, no auth.
func handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, obj("version", serverVersion, "sha", serverSHA))
}

// GET /install/version — the version as text, for sc-update.sh. In server.ts
// c.text() plus the header middleware loses the text/plain type, so this
// goes out as application/octet-stream; kept for parity.
func handleInstallVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, serverVersion+"\n")
}

// GET /install/mcp-version — the MCP clients' version probe.
func handleMcpVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, obj(
		"server_version", serverVersion,
		"schema_rev", MCP_SCHEMA_REV,
		"expected_client_build_sha", MCP_EXPECTED_CLIENT_BUILD_SHA,
		"server_now", serverNow(),
	))
}

// serverNow is included on responses a bot reads for staleness reasoning.
func serverNow() string { return nowISO() }

// --- GET /install/* — client install files, no auth ---
// Each route has a strict filename pattern, so nothing outside install/ is
// reachable. Files are served verbatim.

var (
	installMdRe     = regexp.MustCompile(`^[a-z0-9_-]+\.md$`)
	installHookRe   = regexp.MustCompile(`^[a-z0-9_-]+\.sh$`)
	installScriptRe = regexp.MustCompile(`^[a-z0-9_-]+\.(sh|py)$`)
)

// serveFile streams path with contentType, or 404s JSON when it's missing.
func serveFile(w http.ResponseWriter, path, contentType string, extra ...string) {
	f, err := os.Open(path)
	if err != nil {
		errJSON(w, 404, "Not found")
		return
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.IsDir() {
		errJSON(w, 404, "Not found")
		return
	}
	w.Header().Set("Content-Type", contentType)
	for i := 0; i+1 < len(extra); i += 2 {
		w.Header().Set(extra[i], extra[i+1])
	}
	io.Copy(w, f)
}

const textPlain = "text/plain; charset=utf-8"

// installFile serves INSTALL_DIR/<dir>/<name> when name matches re.
func installFile(dir, param string, re *regexp.Regexp) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue(param)
		if !re.MatchString(name) {
			errJSON(w, 404, "Not found")
			return
		}
		serveFile(w, cfg.InstallDir+dir+"/"+name, textPlain)
	}
}

// fixedInstallFile serves one named file from INSTALL_DIR.
func fixedInstallFile(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		serveFile(w, cfg.InstallDir+"/"+name, textPlain)
	}
}

// --- Static assets (vendored JS libraries served from /static/) ---

// The allowlist keeps the attack surface tiny: any other name 404s.
var STATIC_ASSETS = map[string]string{
	"marked.min.js":    "application/javascript; charset=utf-8",
	"dompurify.min.js": "application/javascript; charset=utf-8",
	"js-yaml.min.js":   "application/javascript; charset=utf-8",
}

func handleStatic(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("filename")
	mime, ok := STATIC_ASSETS[name]
	if !ok {
		errJSON(w, 404, "Not found")
		return
	}
	serveFile(w, appDir+"/static/"+name, mime, "Cache-Control", "public, max-age=86400")
}
