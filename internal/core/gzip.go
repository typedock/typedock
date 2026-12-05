package core

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
		return w
	},
}

func isCompressibleContentType(ct string) bool {
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		mediaType = strings.TrimSpace(strings.Split(ct, ";")[0])
	}
	mediaType = strings.ToLower(mediaType)
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/javascript",
		"application/x-javascript",
		"application/json",
		"application/ld+json",
		"application/xml",
		"application/rss+xml",
		"application/atom+xml",
		"application/xhtml+xml",
		"image/svg+xml":
		return true
	default:
		return strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")
	}
}

func acceptsGzip(r *http.Request) bool {
	if r.Method == http.MethodHead || r.Header.Get("Upgrade") != "" {
		return false
	}
	ae := r.Header.Get("Accept-Encoding")
	if ae == "" {
		return false
	}
	for _, part := range strings.Split(ae, ",") {
		part = strings.TrimSpace(part)
		enc, params, _ := strings.Cut(part, ";")
		if strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			// Reject explicit q=0
			p := strings.ReplaceAll(strings.ToLower(params), " ", "")
			if strings.Contains(p, "q=0") && !strings.Contains(p, "q=0.") {
				return false
			}
			if p == "q=0.0" || p == "q=0.00" || p == "q=0.000" {
				return false
			}
			return true
		}
	}
	return false
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	decided     bool
	compress    bool
	statusCode  int
}

func (w *gzipResponseWriter) decide(status int, sample []byte) {
	if w.decided {
		return
	}
	w.decided = true
	h := w.ResponseWriter.Header()

	// Never compress 1xx, 204, 206, 3xx, or already-encoded / range responses.
	if (status >= 100 && status < 200) ||
		status == http.StatusNoContent ||
		status == http.StatusPartialContent ||
		(status >= 300 && status < 400) {
		w.compress = false
		return
	}
	if h.Get("Content-Encoding") != "" || h.Get("Content-Range") != "" {
		w.compress = false
		return
	}

	ct := h.Get("Content-Type")
	if ct == "" && len(sample) > 0 {
		ct = http.DetectContentType(sample)
		h.Set("Content-Type", ct)
	}
	if !isCompressibleContentType(ct) {
		w.compress = false
		return
	}

	w.compress = true
	h.Set("Content-Encoding", "gzip")
	h.Del("Content-Length")
	appendVary(h, "Accept-Encoding")

	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(w.ResponseWriter)
	w.gz = gz
}

func appendVary(h http.Header, token string) {
	for _, existing := range h.Values("Vary") {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.statusCode = code
	// If Content-Type is already known (or status forbids a body), decide now.
	if w.ResponseWriter.Header().Get("Content-Type") != "" ||
		(code >= 100 && code < 200) || code == http.StatusNoContent || code == http.StatusNotModified {
		w.decide(code, nil)
		w.wroteHeader = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		code := w.statusCode
		if code == 0 {
			code = http.StatusOK
		}
		w.decide(code, p)
		w.wroteHeader = true
		w.ResponseWriter.WriteHeader(code)
	}
	if w.compress && w.gz != nil {
		return w.gz.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *gzipResponseWriter) Flush() {
	if w.compress && w.gz != nil {
		_ = w.gz.Flush()
	}
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *gzipResponseWriter) close() {
	if w.wroteHeader {
		if w.compress && w.gz != nil {
			_ = w.gz.Close()
			w.gz.Reset(io.Discard)
			gzipWriterPool.Put(w.gz)
			w.gz = nil
		}
		return
	}
	// Handler called WriteHeader with deferred decision and wrote no body.
	if w.statusCode != 0 {
		w.ResponseWriter.WriteHeader(w.statusCode)
	}
}

// GzipMiddleware compresses compressible HTTP responses (HTML, CSS, JS, JSON, XML, SVG)
// when the client advertises gzip support in Accept-Encoding.
func GzipMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !acceptsGzip(r) {
				next.ServeHTTP(w, r)
				return
			}
			gw := &gzipResponseWriter{ResponseWriter: w}
			defer gw.close()
			next.ServeHTTP(gw, r)
		})
	}
}
