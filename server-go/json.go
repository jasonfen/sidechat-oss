package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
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
	return unescapeLineSeps(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
}

// unescapeLineSeps undoes Go's \u2028 / \u2029 escapes: JSON.stringify
// writes those two characters raw. An escaped backslash (\\) is skipped as a
// pair, so a literal `\u2028` in a string stays as it was.
func unescapeLineSeps(b []byte) []byte {
	if !bytes.Contains(b, []byte(`\u202`)) {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' || i+1 == len(b) {
			out = append(out, b[i])
			continue
		}
		if s := string(b[i:min(i+6, len(b))]); s == `\u2028` || s == `\u2029` {
			out = append(out, string(rune(0x2028+int(s[5]-'8')))...)
			i += 5
			continue
		}
		out = append(out, b[i], b[i+1])
		i++
	}
	return out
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

// --- More JavaScript built-ins, for request values ---

// isInteger is Number.isInteger: a JSON number with no fraction.
func isInteger(v any) bool {
	f, ok := v.(float64)
	return ok && f == math.Trunc(f) && !math.IsInf(f, 0)
}

// jsParseInt is parseInt(s, 10): leading whitespace, a sign, then as many
// digits as there are; ok=false is NaN. Huge values stay floats, as in JS.
func jsParseInt(s string) (float64, bool) {
	s = strings.TrimLeft(s, jsSpace)
	end := 0
	if end < len(s) && (s[0] == '-' || s[0] == '+') {
		end++
	}
	digits := end
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == digits {
		return 0, false
	}
	f, _ := strconv.ParseFloat(s[:end], 64)
	return f, true
}

// jsSpace is what String.prototype.trim and Number() strip.
const jsSpace = " \t\n\v\f\r\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff"

var jsDecimalRe = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$`)

// jsNumber is Number(s) for a string; NaN for anything it can't read.
func jsNumber(s string) float64 {
	s = strings.Trim(s, jsSpace)
	if s == "" {
		return 0
	}
	switch s {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if len(s) > 2 && s[0] == '0' {
		base := map[byte]int{'x': 16, 'X': 16, 'o': 8, 'O': 8, 'b': 2, 'B': 2}[s[1]]
		if base != 0 {
			if n, ok := new(big.Int).SetString(s[2:], base); ok && !strings.ContainsAny(s[2:], "+-_") {
				f, _ := new(big.Float).SetInt(n).Float64()
				return f
			}
			return math.NaN()
		}
	}
	if !jsDecimalRe.MatchString(s) {
		return math.NaN()
	}
	f, _ := strconv.ParseFloat(s, 64) // out of range gives ±Inf, as in JS
	return f
}

func isFinite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// jsNumString is String(n): the shortest round-trip digits, in exponent form
// below 1e-6 and from 1e21 up.
func jsNumString(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0" // -0 too
	}
	if a := math.Abs(f); a >= 1e-6 && a < 1e21 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	// Go pads the exponent to two digits (1e-07); JavaScript doesn't.
	s := strconv.FormatFloat(f, 'e', -1, 64)
	return strings.Replace(strings.Replace(s, "e-0", "e-", 1), "e+0", "e+", 1)
}

// jsISO is new Date(ms).toISOString(), which throws (a 500) outside the
// range a Date can hold.
func jsISO(ms float64) string {
	ms = math.Trunc(ms)
	if !(math.Abs(ms) <= 8.64e15) {
		panic("RangeError: Invalid Date")
	}
	return isoTime(time.UnixMilli(int64(ms)))
}

// nowMs is Date.now().
func nowMs() float64 { return float64(time.Now().UnixMilli()) }

// encodeURIComponent: everything but A-Z a-z 0-9 - _ . ! ~ * ' ( ) is %XX.
func encodeURIComponent(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// localDateKey is the server-local YYYY-MM-DD of a stored timestamp, as the
// TypeScript getFullYear/getMonth/getDate keys compute it.
func localDateKey(ts string) string {
	t, ok := parseISO(ts)
	if !ok {
		return "NaN-NaN-NaN"
	}
	return t.Local().Format("2006-01-02")
}

// jsToNumber is Number(v) for a decoded JSON value.
func jsToNumber(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		return jsNumber(x)
	case bool:
		if x {
			return 1
		}
		return 0
	case nil:
		return 0
	case []any:
		return jsNumber(jsTemplateString(x))
	}
	return math.NaN() // undefined, objects
}

// jsNum is a number as JSON.stringify writes it: NaN and ±Infinity are null.
func jsNum(f float64) any {
	if !isFinite(f) {
		return nil
	}
	return f
}
