package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// --- Ordered JSON objects ---
//
// Hono's c.json is JSON.stringify, which keeps insertion order. Row keeps the
// order of a SELECT's columns or of the keys passed to obj(), so responses
// come out byte-for-byte like the TypeScript server's.

type row struct {
	keys []string
	vals []any
}

// Row is nil for "no row" (bun's `.get()` returning null); Get on a nil Row
// is undefined, like `row?.name`.
type Row = *row

// obj("a", 1, "b", "x") is the JS literal {a: 1, b: "x"}. A value of
// undefined (the sentinel) drops the key, as JSON.stringify does.
func obj(kv ...any) Row {
	r := &row{}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == undefined {
			continue
		}
		r.keys = append(r.keys, kv[i].(string))
		r.vals = append(r.vals, kv[i+1])
	}
	return r
}

// Get returns the value for k, or undefined when there's no such key.
func (r *row) Get(k string) any {
	if r == nil {
		return undefined
	}
	for i, key := range r.keys {
		if key == k {
			return r.vals[i]
		}
	}
	return undefined
}

func (r *row) Str(k string) string {
	switch v := r.Get(k).(type) {
	case string:
		return v
	case nil, undefinedT:
		return ""
	default:
		return jsonString(v)
	}
}

func (r *row) Int(k string) int64 {
	switch v := r.Get(k).(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	}
	return 0
}

// Set replaces k's value, or appends k.
func (r *row) Set(k string, v any) {
	for i, key := range r.keys {
		if key == k {
			r.vals[i] = v
			return
		}
	}
	r.keys = append(r.keys, k)
	r.vals = append(r.vals, v)
}

func (r *row) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	n := 0
	for i, k := range r.keys {
		if r.vals[i] == undefined {
			continue
		}
		if n > 0 {
			b.WriteByte(',')
		}
		n++
		b.Write(marshal(k))
		b.WriteByte(':')
		b.Write(marshal(r.vals[i]))
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// marshal is JSON.stringify for one value: no HTML escaping of <, >, &.
func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func jsonString(v any) string { return string(marshal(v)) }

// --- Responses ---

// writeJSON is c.json(v, status): Content-Type application/json, no charset.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(marshal(v))
}

func errJSON(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, obj("error", msg))
}

// writeHTML is c.html(s).
func writeHTML(w http.ResponseWriter, status int, s string) {
	w.Header().Set("Content-Type", "text/html; charset=UTF-8")
	w.WriteHeader(status)
	io.WriteString(w, s)
}

// redirect is c.redirect(location, status): Location only, empty body.
func redirect(w http.ResponseWriter, location string, status int) {
	w.Header().Set("Location", location)
	w.WriteHeader(status)
}

// --- Request bodies, with JavaScript's loose semantics ---

// undefinedT is JavaScript's undefined: a missing key or a property read on
// something that isn't an object. JSON null decodes to Go nil, so the two stay
// apart the way they do in server.ts (logEvent drops undefined, keeps null).
type undefinedT struct{}

var undefined = undefinedT{}

// readJSON is `await c.req.json()`: the body parsed as JSON whatever the
// Content-Type. Objects come back as map[string]any, numbers as float64.
func readJSON(r *http.Request) (any, error) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// parseJsonBody: 415 for a non-JSON Content-Type, 400 for a missing, empty,
// malformed or non-object body. ok=false means the response was written.
// Arrays pass, as `typeof [] === "object"` lets them through in TypeScript.
func parseJsonBody(w http.ResponseWriter, r *http.Request) (body any, ok bool) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if !strings.HasPrefix(ct, "application/json") {
		errJSON(w, 415, "Content-Type must be application/json")
		return nil, false
	}
	v, err := readJSON(r)
	if err != nil {
		errJSON(w, 400, "Invalid JSON body")
		return nil, false
	}
	switch v.(type) {
	case map[string]any, []any:
		return v, true
	}
	errJSON(w, 400, "Request body must be a JSON object")
	return nil, false
}

// jsGet is `v?.[k]`: undefined unless v is an object with key k.
func jsGet(v any, k string) any {
	if m, ok := v.(map[string]any); ok {
		if x, ok := m[k]; ok {
			return x
		}
	}
	return undefined
}

func nullish(v any) bool { return v == nil || v == undefined }

// coalesce is `a ?? b`.
func coalesce(a, b any) any {
	if nullish(a) {
		return b
	}
	return a
}

// truthy is JavaScript truthiness for decoded JSON values.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil, undefinedT:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case int64:
		return x != 0
	case string:
		return x != ""
	}
	return true
}

// strictEqual is `a === b` for decoded JSON values (objects never equal).
func strictEqual(a, b any) bool {
	switch a.(type) {
	case nil, undefinedT, bool, float64, string:
		return a == b
	}
	return false
}

// sqlArg is how bun:sqlite binds a JSON value: integral numbers as integers,
// booleans as 0/1, undefined as NULL. Objects and arrays bind as NULL here;
// bun throws on arrays (a 500) and matches nothing with objects.
func sqlArg(v any) any {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return int64(x)
		}
		return x
	case bool:
		if x {
			return int64(1)
		}
		return int64(0)
	}
	return nil
}
