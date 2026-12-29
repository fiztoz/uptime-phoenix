package http

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

const (
	testScript = "_app/immutable/chunks/a1b2c3.js"
	testIndex  = "<!doctype html><html><head><title>Phoenix</title></head><body></body></html>"
)

func testWebFiles() *webFiles {
	return newWebFiles(fstest.MapFS{
		"index.html":             {Data: []byte(testIndex)},
		testScript:               {Data: []byte(strings.Repeat("export const value = 1;\n", 400))},
		"_app/immutable/tiny.js": {Data: []byte("export{}")},
		"_app/version.json":      {Data: []byte(`{"version":"1"}`)},
		"brand/favicon.png":      {Data: bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 1000)},
	})
}

func getWebFile(t *testing.T, files *webFiles, resolver StatusPageMetaResolver, path string, header map[string]string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/"+path, nil)
	for key, value := range header {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	if err := serveEmbeddedFile(echo.New().NewContext(req, rec), files, path, resolver, "https://phoenix.example"); err != nil {
		t.Fatal(path, err)
	}
	return rec.Result()
}

func webBody(t *testing.T, res *http.Response) string {
	t.Helper()
	var reader io.Reader = res.Body
	if res.Header.Get("Content-Encoding") == "gzip" {
		unpacked, err := gzip.NewReader(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		reader = unpacked
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestWebFilesCacheHeaders(t *testing.T) {
	files := testWebFiles()
	for _, tc := range []struct{ path, cache string }{
		{testScript, webCacheImmutable},
		{"_app/version.json", webCacheRevalidate},
		{"brand/favicon.png", webCacheRevalidate},
		{"index.html", webCacheRevalidate},
		{"monitors/3", webCacheRevalidate},
		// An asset of another version is answered with the page. Keeping that
		// under the asset's name would break the app until the cache is cleared.
		{"_app/immutable/chunks/gone.js", webCacheRevalidate},
	} {
		res := getWebFile(t, files, nil, tc.path, nil)
		if got := res.Header.Get("Cache-Control"); res.StatusCode != http.StatusOK || got != tc.cache {
			t.Errorf("%s: status %d, Cache-Control %q, want 200 and %q", tc.path, res.StatusCode, got, tc.cache)
		}
	}
	if body := webBody(t, getWebFile(t, files, nil, "_app/immutable/chunks/gone.js", nil)); body != testIndex {
		t.Errorf("missing asset body = %q, want index.html", body)
	}
}

func TestWebFilesCompression(t *testing.T) {
	files := testWebFiles()
	plain := getWebFile(t, files, nil, testScript, nil)
	want := webBody(t, plain)
	if plain.Header.Get("Content-Encoding") != "" || plain.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("plain headers = %v", plain.Header)
	}
	for accept, compressed := range map[string]bool{
		"gzip": true, "gzip, deflate, br, zstd": true, "br;q=1.0, GZIP;q=0.5": true, "*": true,
		"": false, "br": false, "gzip;q=0": false, "gzip; q=0.0, *": false, "identity": false,
	} {
		res := getWebFile(t, files, nil, testScript, map[string]string{"Accept-Encoding": accept})
		if got := res.Header.Get("Content-Encoding") == "gzip"; got != compressed {
			t.Errorf("Accept-Encoding %q: compressed = %v, want %v", accept, got, compressed)
		}
		if compressed == (res.Header.Get("ETag") == plain.Header.Get("ETag")) {
			t.Errorf("Accept-Encoding %q: both forms need their own ETag, got %s", accept, res.Header.Get("ETag"))
		}
		if res.Header.Get("Content-Type") != plain.Header.Get("Content-Type") {
			t.Errorf("Accept-Encoding %q: Content-Type = %s", accept, res.Header.Get("Content-Type"))
		}
		if webBody(t, res) != want {
			t.Errorf("Accept-Encoding %q: the content differs", accept)
		}
	}
	for _, path := range []string{"brand/favicon.png", "_app/immutable/tiny.js"} {
		if res := getWebFile(t, files, nil, path, map[string]string{"Accept-Encoding": "gzip"}); res.Header.Get("Content-Encoding") != "" || res.Header.Get("Vary") != "" {
			t.Errorf("%s should be sent as it is, headers %v", path, res.Header)
		}
	}
}

func TestWebFilesRevalidation(t *testing.T) {
	files := testWebFiles()
	for _, accept := range []string{"", "gzip"} {
		for _, path := range []string{testScript, "brand/favicon.png", "index.html"} {
			first := getWebFile(t, files, nil, path, map[string]string{"Accept-Encoding": accept})
			tag := first.Header.Get("ETag")
			for _, value := range []string{tag, "W/" + tag, `"other", ` + tag, "*"} {
				res := getWebFile(t, files, nil, path, map[string]string{"Accept-Encoding": accept, "If-None-Match": value})
				if res.StatusCode != http.StatusNotModified || webBody(t, &http.Response{Header: http.Header{}, Body: res.Body}) != "" {
					t.Errorf("%s with If-None-Match %s: status %d, want an empty 304", path, value, res.StatusCode)
				}
				if res.Header.Get("ETag") != tag || res.Header.Get("Cache-Control") != first.Header.Get("Cache-Control") {
					t.Errorf("%s: 304 headers = %v", path, res.Header)
				}
			}
			if res := getWebFile(t, files, nil, path, map[string]string{"Accept-Encoding": accept, "If-None-Match": `"other"`}); res.StatusCode != http.StatusOK {
				t.Errorf("%s with another tag: status %d, want 200", path, res.StatusCode)
			}
		}
	}
	changed := newWebFiles(fstest.MapFS{"index.html": {Data: []byte(testIndex + "<!-- next version -->")}})
	old := getWebFile(t, files, nil, "index.html", nil).Header.Get("ETag")
	if res := getWebFile(t, changed, nil, "index.html", map[string]string{"If-None-Match": old}); res.StatusCode != http.StatusOK {
		t.Errorf("a new version answered %d to the old tag, want 200", res.StatusCode)
	}
}

// The prepared page is shared by all requests. The details of one status page
// must not reach another page or the application shell.
func TestWebFilesKeepStatusPageMetaApart(t *testing.T) {
	files := testWebFiles()
	resolver := &fakeMetaResolver{bySlug: map[string]*domain.StatusPage{
		"one": {Slug: "one", Title: "First customer", Published: true},
		"two": {Slug: "two", Title: "Second customer", Published: true},
	}}
	tags := map[string]string{}
	for _, path := range []string{"status/one", "status/two", "dashboard", "status/one"} {
		res := getWebFile(t, files, resolver, path, nil)
		body := webBody(t, res)
		if got, want := strings.Contains(body, "First customer"), path == "status/one"; got != want {
			t.Errorf("%s names the first page: %v, want %v", path, got, want)
		}
		if got, want := strings.Contains(body, "Second customer"), path == "status/two"; got != want {
			t.Errorf("%s names the second page: %v, want %v", path, got, want)
		}
		tag := res.Header.Get("ETag")
		if before, ok := tags[path]; ok && before != tag {
			t.Errorf("%s: ETag changed from %s to %s", path, before, tag)
		}
		tags[path] = tag
	}
	if tags["status/one"] == tags["status/two"] || tags["status/one"] == tags["dashboard"] {
		t.Errorf("pages with different content share a tag: %v", tags)
	}
}
