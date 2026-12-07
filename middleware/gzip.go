package middleware

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

// DefaultGzipThreshold is the response size, 5 KB, at which responses start being compressed.
const DefaultGzipThreshold = 5 << 10

var errHijackUnsupported = errors.New("middleware: hijack not supported")

// gzipWriters keeps compressors around for reuse so each response does not build a new one.
var gzipWriters = sync.Pool{
	New: func() any {
		return gzip.NewWriter(nil)
	},
}

// GzipHandler compresses large responses for plain net/http handlers when the client supports it.
func GzipHandler(threshold int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Add("Vary", "Accept-Encoding")
			if !gzipEligible(r) {
				next.ServeHTTP(w, r)
				return
			}
			gw := newGzipWriter(w, threshold)
			defer gw.finish()
			next.ServeHTTP(gw, r)
		})
	}
}

// Gzip compresses large responses for Gin routes when the client supports it.
func Gzip(threshold int) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer.Header().Add("Vary", "Accept-Encoding")
		if !gzipEligible(c.Request) {
			c.Next()
			return
		}
		original := c.Writer
		gw := newGzipWriter(original, threshold)
		c.Writer = &ginGzipWriter{ResponseWriter: original, gz: gw}
		defer func() {
			gw.finish()
			c.Writer = original
		}()
		c.Next()
	}
}

// gzipEligible reports whether a request could get a compressed reply.
func gzipEligible(r *http.Request) bool {
	return r.Method != http.MethodHead && !isUpgrade(r) && acceptsGzip(r.Header.Get("Accept-Encoding"))
}

// isUpgrade reports whether the client is asking to switch protocols, such as to websockets.
func isUpgrade(r *http.Request) bool {
	if r.Header.Get("Upgrade") != "" {
		return true
	}
	for token := range strings.SplitSeq(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
			return true
		}
	}
	return false
}

// acceptsGzip reads the Accept-Encoding header and reports whether the client wants gzip.
func acceptsGzip(header string) bool {
	gzipQ, wildcardQ := -1.0, -1.0
	for part := range strings.SplitSeq(header, ",") {
		coding, params, _ := strings.Cut(part, ";")
		q, ok := parseQ(params)
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(coding)) {
		case "gzip", "x-gzip":
			gzipQ = max(gzipQ, q)
		case "*":
			wildcardQ = max(wildcardQ, q)
		}
	}
	if gzipQ >= 0 {
		return gzipQ > 0
	}
	return wildcardQ > 0
}

// parseQ reads the preference weight from an encoding entry, defaulting to 1, and reports false if it is invalid.
func parseQ(params string) (float64, bool) {
	for param := range strings.SplitSeq(params, ";") {
		name, value, _ := strings.Cut(param, "=")
		if !strings.EqualFold(strings.TrimSpace(name), "q") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || q < 0 || q > 1 {
			return 0, false
		}
		return q, true
	}
	return 1, true
}

// compressible reports whether a response has a body of a text-like type that is not already compressed.
func compressible(status int, h http.Header) bool {
	bodyless := status < http.StatusOK || status == http.StatusNoContent || status == http.StatusNotModified
	if bodyless || h.Get("Content-Encoding") != "" {
		return false
	}
	ct := strings.ToLower(h.Get("Content-Type"))
	textual := strings.HasPrefix(ct, "text/") || strings.Contains(ct, "json") || strings.Contains(ct, "xml")
	return ct == "" || textual || strings.Contains(ct, "javascript")
}

// gzipWriter holds back the start of a response until it knows whether it is big enough to compress.
type gzipWriter struct {
	http.ResponseWriter
	threshold   int
	status      int
	size        int
	wroteHeader bool
	decided     bool
	buf         bytes.Buffer
	gz          *gzip.Writer
}

// newGzipWriter wraps a response writer with a default status of 200.
func newGzipWriter(w http.ResponseWriter, threshold int) *gzipWriter {
	return &gzipWriter{ResponseWriter: w, threshold: threshold, status: http.StatusOK}
}

// WriteHeader remembers the first status code without sending it yet.
func (g *gzipWriter) WriteHeader(status int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	g.status = status
}

// Write holds data until the size limit is reached, then sends it compressed or as-is.
func (g *gzipWriter) Write(p []byte) (int, error) {
	g.wroteHeader = true
	g.size += len(p)
	if g.decided {
		if g.gz != nil {
			return g.gz.Write(p)
		}
		return g.ResponseWriter.Write(p)
	}
	g.buf.Write(p)
	if g.buf.Len() >= g.threshold {
		if err := g.decide(true); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// decide sends the headers and held data, switching on compression if the response is large and suitable.
func (g *gzipWriter) decide(large bool) error {
	g.decided = true
	h := g.Header()
	if large && compressible(g.status, h) {
		h.Del("Content-Length")
		h.Set("Content-Encoding", "gzip")
		g.ResponseWriter.WriteHeader(g.status)
		gz := gzipWriters.Get().(*gzip.Writer)
		gz.Reset(g.ResponseWriter)
		g.gz = gz
		_, err := g.gz.Write(g.buf.Bytes())
		g.buf.Reset()
		return err
	}
	g.ResponseWriter.WriteHeader(g.status)
	_, err := g.ResponseWriter.Write(g.buf.Bytes())
	g.buf.Reset()
	return err
}

// Flush makes a decision if one is pending and pushes everything written so far to the client.
func (g *gzipWriter) Flush() {
	if !g.decided {
		_ = g.decide(g.buf.Len() >= g.threshold)
	}
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack hands over the raw connection when the underlying writer allows it.
func (g *gzipWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := g.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errHijackUnsupported
}

// Unwrap returns the original response writer.
func (g *gzipWriter) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
}

// finish sends anything still held, closes the compressor and returns it to the pool.
func (g *gzipWriter) finish() {
	if !g.decided {
		if !g.wroteHeader && g.buf.Len() == 0 {
			return
		}
		_ = g.decide(false)
	}
	if g.gz != nil {
		_ = g.gz.Close()
		gzipWriters.Put(g.gz)
		g.gz = nil
	}
}

// ginGzipWriter lets Gin write through the compressing writer while still reporting status and size.
type ginGzipWriter struct {
	gin.ResponseWriter
	gz *gzipWriter
}

// WriteHeader passes the status code to the compressing writer.
func (w *ginGzipWriter) WriteHeader(status int) {
	w.gz.WriteHeader(status)
}

// WriteHeaderNow marks the headers as written without sending them yet.
func (w *ginGzipWriter) WriteHeaderNow() {
	w.gz.wroteHeader = true
}

// Write sends bytes through the compressing writer.
func (w *ginGzipWriter) Write(p []byte) (int, error) {
	return w.gz.Write(p)
}

// WriteString sends text through the compressing writer.
func (w *ginGzipWriter) WriteString(s string) (int, error) {
	return w.gz.Write([]byte(s))
}

// Status returns the status code the handler chose.
func (w *ginGzipWriter) Status() int {
	return w.gz.status
}

// Size returns how many bytes the handler wrote, before compression.
func (w *ginGzipWriter) Size() int {
	return w.gz.size
}

// Written reports whether the handler has started its response.
func (w *ginGzipWriter) Written() bool {
	return w.gz.wroteHeader
}

// Flush pushes everything written so far to the client.
func (w *ginGzipWriter) Flush() {
	w.gz.Flush()
}
