package router

import (
	"bytes"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/klauspost/compress/gzip"
	"github.com/zhoujianlin/ShareO/internal/middleware"
)

func redirectTrailingSlash(router chi.Router, w http.ResponseWriter, r *http.Request) bool {
	current := r.URL.Path
	if current == "/" || router.Match(chi.NewRouteContext(), r.Method, current) {
		return false
	}
	alternate := strings.TrimSuffix(current, "/")
	if alternate == current {
		alternate += "/"
	}
	if !router.Match(chi.NewRouteContext(), r.Method, alternate) {
		return false
	}
	target := *r.URL
	target.Path, target.RawPath = alternate, ""
	status := http.StatusTemporaryRedirect
	if r.Method == http.MethodGet {
		status = http.StatusMovedPermanently
	}
	http.Redirect(w, r, target.RequestURI(), status)
	return true
}

func notFound(w http.ResponseWriter, r *http.Request) {
	if acceptsGzip(r) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, "404 page not found")
}

type noListingDir struct{ http.FileSystem }

func (fs noListingDir) Open(name string) (http.File, error) {
	file, err := fs.FileSystem.Open(name)
	if err != nil {
		return nil, err
	}
	return noListingFile{file}, nil
}

type noListingFile struct{ http.File }

func (noListingFile) Readdir(int) ([]os.FileInfo, error) { return nil, nil }

type precompressedStatic struct {
	data        []byte
	contentType string
}

func buildPrecompressedStatic(staticFS fs.FS) map[string]precompressedStatic {
	result := make(map[string]precompressedStatic)
	_ = fs.WalkDir(staticFS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		ext := strings.ToLower(path.Ext(p))
		switch ext {
		case ".css", ".js", ".svg", ".html", ".txt", ".json", ".map":
		default:
			return nil
		}
		raw, err := fs.ReadFile(staticFS, p)
		if err != nil || len(raw) < minGzipResponseBytes {
			return nil
		}
		var buf bytes.Buffer
		gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err != nil {
			return nil
		}
		if _, err := gw.Write(raw); err != nil {
			return nil
		}
		if err := gw.Close(); err != nil {
			return nil
		}
		ct := mime.TypeByExtension(ext)
		if ct == "" {
			ct = http.DetectContentType(raw)
		}
		result[p] = precompressedStatic{data: buf.Bytes(), contentType: ct}
		return nil
	})
	return result
}

func embeddedStaticFiles(staticFS fs.FS) http.HandlerFunc {
	httpFS := http.FS(staticFS)
	precompressed := buildPrecompressedStatic(staticFS)
	server := http.StripPrefix("/static", http.FileServer(noListingDir{httpFS}))
	return func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(path.Clean("/"+chi.URLParam(r, "*")), "/")
		if rel == "" || rel == "." {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if gz, ok := precompressed[rel]; ok && acceptsGzip(r) {
			w.Header().Set("Content-Type", gz.contentType)
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Add("Vary", "Accept-Encoding")
			w.Header().Set("Cache-Control", "public, max-age=86400")
			w.Header().Set("Content-Length", strconv.Itoa(len(gz.data)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(gz.data)
			}
			return
		}
		file, err := httpFS.Open(rel)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		info, err := file.Stat()
		_ = file.Close()
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if info.IsDir() && strings.HasSuffix(r.URL.Path, "/") {
			index, err := httpFS.Open(path.Join(rel, "index.html"))
			if err != nil {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusNotFound)
				if r.Method != http.MethodHead {
					_, _ = io.WriteString(w, "<!doctype html>\n<meta name=\"viewport\" content=\"width=device-width\">\n<pre>\n</pre>\n")
				}
				return
			}
			_ = index.Close()
		}
		server.ServeHTTP(w, r)
	}
}

func staticFiles(fs http.FileSystem) http.HandlerFunc {
	server := http.StripPrefix("/static", http.FileServer(noListingDir{fs}))
	return func(w http.ResponseWriter, r *http.Request) {
		file, err := fs.Open(chi.URLParam(r, "*"))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		info, err := file.Stat()
		_ = file.Close()
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if info.IsDir() && strings.HasSuffix(r.URL.Path, "/") {
			index, err := fs.Open(path.Join(chi.URLParam(r, "*"), "index.html"))
			if err != nil {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusNotFound)
				if r.Method != http.MethodHead {
					_, _ = io.WriteString(w, "<!doctype html>\n<meta name=\"viewport\" content=\"width=device-width\">\n<pre>\n</pre>\n")
				}
				return
			}
			_ = index.Close()
		}
		server.ServeHTTP(w, r)
	}
}

const minGzipResponseBytes = 1024

var gzipPool = sync.Pool{New: func() any {
	w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return w
}}

var gzipBufPool = sync.Pool{New: func() any {
	return bytes.NewBuffer(make([]byte, 0, minGzipResponseBytes))
}}

func acceptsGzip(r *http.Request) bool {
	switch strings.ToLower(path.Ext(r.URL.Path)) {
	case ".png", ".gif", ".jpeg", ".jpg", ".webp":
		return false
	}
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") &&
		!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		!strings.Contains(r.Header.Get("Connection"), "Upgrade")
}

func compressibleContentType(ct string) bool {
	if ct == "" {
		return true
	}
	ct = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	return strings.HasPrefix(ct, "text/") ||
		ct == "application/json" ||
		ct == "application/javascript" ||
		ct == "application/xml" ||
		ct == "image/svg+xml"
}

func dynamicResponse(next http.Handler) http.Handler {
	withCacheHeaders := middleware.NoCache()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !acceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		writer := &gzipResponse{ResponseWriter: w, head: r.Method == http.MethodHead}
		defer writer.finish()
		next.ServeHTTP(writer, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (strings.HasPrefix(r.URL.Path, "/static/") || strings.HasPrefix(r.URL.Path, "/api/v1/images/")) &&
			(r.Method == http.MethodGet || r.Method == http.MethodHead) {
			next.ServeHTTP(w, r)
			return
		}
		withCacheHeaders.ServeHTTP(w, r)
	})
}

type gzipResponse struct {
	http.ResponseWriter
	gzip      *gzip.Writer
	buf       *bytes.Buffer
	status    int
	head      bool
	decided   bool
	committed bool
}

func (w *gzipResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gzipResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *gzipResponse) canCompress() bool {
	if w.head {
		return false
	}
	if w.status >= 400 || w.status == http.StatusNoContent || w.status == http.StatusNotModified {
		return false
	}
	if w.Header().Get("Content-Encoding") != "" {
		return false
	}
	return compressibleContentType(w.Header().Get("Content-Type"))
}

func (w *gzipResponse) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if !w.decided {
		if w.Header().Get("Content-Type") == "" && len(body) > 0 {
			w.Header().Set("Content-Type", http.DetectContentType(body))
		}
		if !w.canCompress() {
			w.decided = true
			w.committed = true
			w.ResponseWriter.WriteHeader(w.status)
			return w.ResponseWriter.Write(body)
		}
		if w.buf == nil {
			if len(body) >= minGzipResponseBytes {
				return w.startGzip(body)
			}
			buf := gzipBufPool.Get().(*bytes.Buffer)
			buf.Reset()
			w.buf = buf
		}
		if w.buf.Len()+len(body) < minGzipResponseBytes {
			return w.buf.Write(body)
		}
		// Threshold reached: switch to streaming gzip.
		buffered := w.buf.Bytes()
		if _, err := w.startGzip(buffered); err != nil {
			w.releaseBuf()
			return 0, err
		}
		w.releaseBuf()
		return w.gzip.Write(body)
	}
	if w.gzip != nil {
		return w.gzip.Write(body)
	}
	return w.ResponseWriter.Write(body)
}

func (w *gzipResponse) startGzip(initial []byte) (int, error) {
	w.decided = true
	w.committed = true
	if w.Header().Get("Content-Type") == "" && len(initial) > 0 {
		w.Header().Set("Content-Type", http.DetectContentType(initial))
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Add("Vary", "Accept-Encoding")
	w.Header().Del("Content-Length")
	w.ResponseWriter.WriteHeader(w.status)
	w.gzip = gzipPool.Get().(*gzip.Writer)
	w.gzip.Reset(w.ResponseWriter)
	if len(initial) == 0 {
		return 0, nil
	}
	return w.gzip.Write(initial)
}

func (w *gzipResponse) releaseBuf() {
	if w.buf != nil {
		if w.buf.Cap() <= 64*1024 {
			w.buf.Reset()
			gzipBufPool.Put(w.buf)
		}
		w.buf = nil
	}
}

func (w *gzipResponse) finish() {
	if w.gzip != nil {
		_ = w.gzip.Close()
		w.gzip.Reset(io.Discard)
		gzipPool.Put(w.gzip)
		w.gzip = nil
		return
	}
	if w.buf != nil {
		if !w.committed {
			if w.status == 0 {
				w.status = http.StatusOK
			}
			w.committed = true
			w.ResponseWriter.WriteHeader(w.status)
		}
		if w.buf.Len() > 0 {
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
		}
		w.releaseBuf()
		return
	}
	if w.status != 0 && !w.committed {
		w.committed = true
		w.ResponseWriter.WriteHeader(w.status)
	}
}
