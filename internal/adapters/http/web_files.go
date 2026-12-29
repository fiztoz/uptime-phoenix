package http

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/labstack/echo/v4"
)

const (
	// webImmutablePrefix holds the files whose names contain a content hash. A
	// changed file gets a new name, so a browser may keep them without asking.
	webImmutablePrefix = "_app/immutable/"
	webCacheImmutable  = "public, max-age=31536000, immutable"
	// webCacheRevalidate lets a browser keep a file but ask before each use. The
	// answer is an empty 304 until the file changes.
	webCacheRevalidate = "no-cache"
	// webGzipMinSize is the size below which compression does not save a packet.
	webGzipMinSize = 1400
)

// webFile is one embedded frontend file, prepared once for all requests.
type webFile struct {
	data        []byte
	gzip        []byte // nil when compression does not help
	contentType string
	tag         string
}

// webFiles prepares embedded frontend files on first use. They cannot change
// while the process runs.
type webFiles struct {
	fsys  fs.FS
	files sync.Map // name -> *webFile
}

func newWebFiles(fsys fs.FS) *webFiles { return &webFiles{fsys: fsys} }

func (w *webFiles) load(name string) (*webFile, error) {
	if file, ok := w.files.Load(name); ok {
		return file.(*webFile), nil
	}
	data, err := fs.ReadFile(w.fsys, name)
	if err != nil {
		return nil, err
	}
	contentType := mime.TypeByExtension(filepath.Ext(name))
	if contentType == "" {
		contentType = "text/html; charset=utf-8"
	}
	file := &webFile{data: data, contentType: contentType, tag: webTag(data)}
	if webCompressible(contentType) && len(data) >= webGzipMinSize {
		if packed, err := webGzip(data); err == nil && len(packed) < len(data) {
			file.gzip = packed
		}
	}
	// Two first requests may both prepare the file. Either result is the same.
	stored, _ := w.files.LoadOrStore(name, file)
	return stored.(*webFile), nil
}

// webTag identifies content for If-None-Match, without the quotes.
func webTag(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

func webCompressible(contentType string) bool {
	kind, _, _ := strings.Cut(contentType, ";")
	switch strings.TrimSpace(kind) {
	case "application/javascript", "application/json", "application/manifest+json", "image/svg+xml":
		return true
	}
	return strings.HasPrefix(kind, "text/")
}

func webGzip(data []byte) ([]byte, error) {
	var out bytes.Buffer
	writer, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := writer.Write(data); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// writeWebFile sends a prepared file. name is the file that is served, not the
// requested path: a missing asset is answered with index.html, and a browser
// must not keep that page under the asset's name.
func writeWebFile(c echo.Context, name string, file *webFile) error {
	header := c.Response().Header()
	if strings.HasPrefix(name, webImmutablePrefix) {
		header.Set("Cache-Control", webCacheImmutable)
	} else {
		header.Set("Cache-Control", webCacheRevalidate)
	}
	body, tag := file.data, file.tag
	if file.gzip != nil {
		header.Add(echo.HeaderVary, echo.HeaderAcceptEncoding)
		if acceptsGzip(c.Request().Header.Values(echo.HeaderAcceptEncoding)) {
			body, tag = file.gzip, file.tag+"-gzip"
		}
	}
	header.Set("ETag", `"`+tag+`"`)
	if matchesTag(c.Request().Header.Values("If-None-Match"), tag) {
		return c.NoContent(http.StatusNotModified)
	}
	if tag != file.tag {
		header.Set(echo.HeaderContentEncoding, "gzip")
	}
	return c.Blob(http.StatusOK, file.contentType, body)
}

// acceptsGzip reports whether the request allows a gzip body.
func acceptsGzip(values []string) bool {
	wildcard := false
	for _, part := range strings.Split(strings.Join(values, ","), ",") {
		coding, params, _ := strings.Cut(part, ";")
		allowed := true
		if key, value, ok := strings.Cut(strings.TrimSpace(params), "="); ok && strings.EqualFold(strings.TrimSpace(key), "q") {
			q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			allowed = err == nil && q > 0
		}
		switch strings.ToLower(strings.TrimSpace(coding)) {
		case "gzip":
			return allowed
		case "*":
			wildcard = allowed
		}
	}
	return wildcard
}

// matchesTag applies the weak comparison that If-None-Match uses. A proxy may
// have marked the tag as weak.
func matchesTag(values []string, tag string) bool {
	for _, part := range strings.Split(strings.Join(values, ","), ",") {
		part = strings.TrimPrefix(strings.TrimSpace(part), "W/")
		if part == "*" || part == `"`+tag+`"` {
			return true
		}
	}
	return false
}
