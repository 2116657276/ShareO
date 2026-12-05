package router

import (
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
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

var gzipPool = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

func acceptsGzip(r *http.Request) bool {
	switch path.Ext(r.URL.Path) {
	case ".png", ".gif", ".jpeg", ".jpg":
		return false
	}
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") &&
		!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		!strings.Contains(r.Header.Get("Connection"), "Upgrade")
}

func dynamicResponse(next http.Handler) http.Handler {
	withCacheHeaders := middleware.NoCache()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !acceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		writer := &gzipResponse{ResponseWriter: w, head: r.Method == http.MethodHead}
		defer func() {
			if writer.gzip != nil {
				_ = writer.gzip.Close()
				writer.gzip.Reset(io.Discard)
				gzipPool.Put(writer.gzip)
			} else if writer.status != 0 && !writer.committed {
				w.WriteHeader(writer.status)
			}
		}()
		next.ServeHTTP(writer, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/") && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			next.ServeHTTP(w, r)
			return
		}
		withCacheHeaders.ServeHTTP(w, r)
	})
}

type gzipResponse struct {
	http.ResponseWriter
	gzip      *gzip.Writer
	status    int
	head      bool
	committed bool
}

func (w *gzipResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gzipResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *gzipResponse) Write(body []byte) (int, error) {
	if !w.committed {
		if w.status == 0 {
			w.status = http.StatusOK
		}
		w.committed = true
		if w.status < 400 && w.status != http.StatusNoContent && w.status != http.StatusNotModified && !w.head && len(body) > 0 && w.Header().Get("Content-Encoding") == "" {
			if w.Header().Get("Content-Type") == "" {
				w.Header().Set("Content-Type", http.DetectContentType(body))
			}
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Add("Vary", "Accept-Encoding")
			w.Header().Del("Content-Length")
			w.gzip = gzipPool.Get().(*gzip.Writer)
			w.gzip.Reset(w.ResponseWriter)
		}
		w.ResponseWriter.WriteHeader(w.status)
	}
	if w.gzip != nil {
		return w.gzip.Write(body)
	}
	return w.ResponseWriter.Write(body)
}
