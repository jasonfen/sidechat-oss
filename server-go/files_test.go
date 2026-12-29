package main

import "testing"

// Expected values are what Bun 1.3 / Node gave for the same input.

func TestBunDisposition(t *testing.T) {
	type want struct {
		name, filename string
		hasFile, ok    bool
	}
	for in, w := range map[string]want{
		`form-data; name="file"; filename="note.txt"`:        {"file", "note.txt", true, true},
		`form-data; name="file"; filename="a\"b.txt"`:        {"file", `a\"b.txt`, true, true},
		`form-data; name="file"; filename="\\"`:              {"file", `\\"`, true, true},
		`form-data; name="file"; filename="a"b.txt"`:         {"file", "a", true, true},
		`form-data; name="file"; filename=plain.txt; foo=1`:  {"file", "plain.txt; foo=1", true, true},
		`form-data; name="file"; filename = "sp.txt"`:        {"file", " ", true, true},
		`form-data; name=file; filename="nq.txt"`:            {"file; filename=", "", false, true},
		`form-data; name="file"; FILENAME="up.txt"`:          {"file", "up.txt", true, true},
		`form-data; name="file"; filename="x"; filename="y"`: {"file", "x", true, true},
		`form-data; name="file"; xfilename="sub.txt"`:        {"file", "", false, true},
		`form-data; name="file"; filename=`:                  {"file", "", true, true},
		`form-data; name="file" filename="nosemi.txt"`:       {"file", "", false, true},
		`form-data; filename="x.txt"`:                        {"", "x.txt", true, false},
		`Form-Data; name="file"; filename="x.txt"`:           {"", "", false, false},
	} {
		n, f, h, ok := bunDisposition(in)
		if (want{n, f, h, ok}) != w {
			t.Errorf("%s: got %q %q %v %v, want %v", in, n, f, h, ok, w)
		}
	}
}

func TestExtAndMime(t *testing.T) {
	for in, w := range map[string]string{".bashrc": "", "a.b.c": ".c", "a.": ".", "dir/.x": "", "foo.txt/": ".txt", "..": "", "..x": ".x", "a.b/c": "", "": ""} {
		if got := nodeExtname(in); got != w {
			t.Errorf("nodeExtname(%q) = %q, want %q", in, got, w)
		}
	}
	for in, w := range map[string]string{"x.txt": "text/plain", "x.PNG": "application/octet-stream", ".png": "application/octet-stream",
		"..png": "image/png", "dir.png/x": "application/octet-stream", "a\\b.png": "image/png", "x.tar.gz": "application/gzip", "x.html": "application/octet-stream", "": "application/octet-stream"} {
		if got := uploadMime(in); got != w {
			t.Errorf("uploadMime(%q) = %q, want %q", in, got, w)
		}
	}
}

func TestWhatwgURL(t *testing.T) {
	for in, w := range map[string]string{
		"http://100.64.0.1:80/":      "http://100.64.0.1/",
		"https://100.64.0.1:80/x":    "https://100.64.0.1:80/x",
		"http://100.64.0.1:00/":      "http://100.64.0.1:0/",
		"http://Ab_c.ts.net:0443/x":  "http://ab_c.ts.net:443/x",
		"https://ab.ts.net:443/x":    "https://ab.ts.net/x",
		"http://100.64.010.1/":       "http://100.64.8.1/",
		"http://100.64.08.1/":        "",
		"http://100.64.300.1/":       "",
		"http://x.ts.net:99999/":     "",
		"http://100.64.0.1.ts.net/a": "http://100.64.0.1.ts.net/a",
	} {
		got, ok := whatwgURL(in)
		if !ok {
			got = ""
		}
		if got != w {
			t.Errorf("whatwgURL(%q) = %q, want %q", in, got, w)
		}
	}
}

func TestJSONLineSeparators(t *testing.T) {
	if got := jsonString("a\u2028b\u2029c" + `\u2028`); got != "\"a\u2028b\u2029c\\\\u2028\"" {
		t.Errorf("got %s", got)
	}
	for f, w := range map[float64]string{1e21: "1e+21", 9.5367431640625e-7: "9.5367431640625e-7", 0.000001: "0.000001", 50: "50", 0.5: "0.5"} {
		if got := jsNumString(f); got != w {
			t.Errorf("jsNumString(%v) = %s, want %s", f, got, w)
		}
	}
}
