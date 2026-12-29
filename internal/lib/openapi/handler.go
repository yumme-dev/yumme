package openapi

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
)

// Handler pre-builds the OpenAPI document once and returns an http.Handler
// serving the cached JSON bytes. The handler:
//
//   - answers GET and HEAD only (405 with an Allow header otherwise);
//   - sets Content-Type: application/json; charset=utf-8,
//     Cache-Control: public, max-age=300 and a strong SHA-256 ETag;
//   - answers 304 Not Modified for GET requests whose If-None-Match header
//     matches the ETag (including "*" and weak W/ variants).
//
// The returned handler is read-only over immutable cached state and is safe
// for concurrent use.
func Handler(opts SpecOptions) (http.Handler, error) {
	_, body, err := Build(opts)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	contentLength := strconv.Itoa(len(body))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Method == http.MethodGet && ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", "public, max-age=300")
			w.WriteHeader(http.StatusNotModified)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "application/json; charset=utf-8")
		h.Set("Cache-Control", "public, max-age=300")
		h.Set("ETag", etag)
		h.Set("Content-Length", contentLength)
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		if _, writeErr := w.Write(body); writeErr != nil {
			return
		}
	}), nil
}

// ifNoneMatchMatches reports whether an If-None-Match header value matches
// the given strong ETag, tolerating "*", weak "W/" prefixes, and
// comma-separated candidate lists echoed by clients and proxies.
func ifNoneMatchMatches(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "" {
		return false
	}
	if header == "*" {
		return true
	}
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == etag {
			return true
		}
	}
	return false
}
