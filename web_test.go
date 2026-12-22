package main

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestAssetsServed(t *testing.T) {
	mux := http.NewServeMux()
	webRoutes(mux)
	get := func(path string, hdr ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Everything the page links to exists, with the right type.
	page, _ := webFS.ReadFile("web/index.html")
	refs := regexp.MustCompile(`(?:src|href)="(/assets/[^"]+)"`).FindAllStringSubmatch(string(page), -1)
	if len(refs) < 2 {
		t.Fatalf("index.html links %d assets", len(refs))
	}
	for _, m := range refs {
		rec := get(m[1])
		want := "text/javascript"
		if strings.HasSuffix(m[1], ".css") {
			want = "text/css"
		}
		if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), want) || rec.Body.Len() == 0 {
			t.Errorf("%s: %d %q (%d bytes)", m[1], rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
	}

	// An unchanged file is a 304 on reload.
	first := get("/assets/core.js")
	if again := get("/assets/core.js", "If-None-Match", first.Header().Get("ETag")); again.Code != http.StatusNotModified {
		t.Errorf("revalidation = %d", again.Code)
	}

	for _, p := range []string{"/assets/nope.js", "/assets/", "/assets/..%2findex.html", "/assets/app.txt"} {
		if rec := get(p); rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", p, rec.Code)
		}
	}
}
