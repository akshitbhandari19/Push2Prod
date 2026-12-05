// Package server is the HTTP front of the routing service: wildcard
// subdomain routing, /site/:slug serving, S3 candidate resolution and
// SPA fallback. Port of services/routing-service/src/index.ts.
package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"push2prod/routing-service-go/internal/keys"
	"push2prod/routing-service-go/internal/resolve"
	"push2prod/routing-service-go/internal/s3store"
)

// ObjectStore is the subset of s3store.Store the handler needs (testable).
type ObjectStore interface {
	GetObject(ctx context.Context, bucket, key string) (body io.ReadCloser, contentLength int64, err error)
}

// Server serves deployed sites from object storage.
type Server struct {
	resolver resolve.Resolver
	store    ObjectStore
	bucket   string
	logger   *slog.Logger
}

// New builds the routing server.
func New(resolver resolve.Resolver, store ObjectStore, bucket string, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{resolver: resolver, store: store, bucket: bucket, logger: logger}
}

var refererSlugRegex = regexp.MustCompile(`/site/([^/?#]+)`)

// Handler is the root HTTP handler (mount it as the mux root handler).
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// CORS (TS used cors() default: allow all origins)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	slug, filePath, action := s.route(r)
	switch action {
	case actionRedirect:
		// filePath carries the redirect target
		s.redirect(w, r, filePath)
	case actionServe:
		s.serveFile(w, r, slug, filePath)
	default:
		http.NotFound(w, r)
	}
}

type routeAction int

const (
	actionNone routeAction = iota
	actionServe
	actionRedirect
)

// route decides how to handle the request, mirroring the TS middleware:
//
//   - Host <slug>.localhost / <slug>.nip.io → serve that slug at root;
//     a direct /site/<slug>/… visit on the subdomain 301-redirects to the clean URL.
//   - Path /site/<slug> (no trailing slash) → 301 to /site/<slug>/.
//   - Path /site/<slug>/<file> → serve file.
//   - Raw IP/localhost asset hits with a /site/<slug> Referer → serve that slug
//     (referer fallback for root-relative asset URLs).
func (s *Server) route(r *http.Request) (slug, filePath string, action routeAction) {
	host := stripPort(r.Host)
	urlPath := r.URL.Path

	// Wildcard subdomain mode
	if strings.Contains(host, ".localhost") || strings.Contains(host, ".nip.io") {
		subSlug := strings.Split(host, ".")[0]
		if subSlug != "" {
			sitePrefix := "/site/" + subSlug
			if urlPath == sitePrefix || strings.HasPrefix(urlPath, sitePrefix+"/") {
				// Direct /site/<slug>/… on subdomain → strip prefix via 301.
				target := strings.TrimPrefix(urlPath, sitePrefix)
				if target == "" {
					target = "/"
				}
				return "", withQuery(target, r), actionRedirect
			}
			if urlPath == "" || urlPath == "/" {
				return subSlug, "index.html", actionServe
			}
			return subSlug, strings.TrimPrefix(urlPath, "/"), actionServe
		}
	}

	// Path mode: /site/<slug>[/<file...>]
	if strings.HasPrefix(urlPath, "/site/") {
		rest := strings.TrimPrefix(urlPath, "/site/")
		parts := strings.SplitN(rest, "/", 2)
		slug = parts[0]
		if len(parts) == 1 {
			// /site/<slug> without trailing slash → canonicalize with 301.
			return "", withQuery("/site/"+slug+"/", r), actionRedirect
		}
		file := parts[1]
		if file == "" {
			file = "index.html"
		}
		return slug, file, actionServe
	}

	// Referer fallback (raw IP asset requests)
	if match := refererSlugRegex.FindStringSubmatch(r.Header.Get("Referer")); match != nil {
		return match[1], strings.TrimPrefix(urlPath, "/"), actionServe
	}

	return "", "", actionNone
}

func (s *Server) redirect(w http.ResponseWriter, r *http.Request, target string) {
	http.Redirect(w, r, target, http.StatusMovedPermanently)
}

func withQuery(target string, r *http.Request) string {
	if r.URL.RawQuery != "" {
		return target + "?" + r.URL.RawQuery
	}
	return target
}

func stripPort(host string) string {
	if i := strings.IndexByte(host, ':'); i >= 0 {
		return host[:i]
	}
	return host
}

// serveFile resolves the slug, then tries candidate S3 keys in order.
func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, slug, filePath string) {
	if filePath == "" || filePath == "/" {
		filePath = "index.html"
	}
	filePath = strings.TrimPrefix(filePath, "/")

	root, err := s.resolver.Resolve(r.Context(), slug)
	if err != nil {
		s.logger.Error("resolve slug failed", "slug", slug, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	if root == nil {
		http.Error(w, "Project not found or no successful deployment available.", http.StatusNotFound)
		return
	}

	candidates := keys.CandidateKeys(root.Prefix, root.ServeDir, filePath)
	for _, key := range candidates {
		body, length, err := s.store.GetObject(r.Context(), s.bucket, key)
		if err != nil {
			if s3store.IsNotFound(err) {
				continue
			}
			s.logger.Error("s3 fetch failed", "key", key, "error", err)
			http.Error(w, "Internal Server Error fetching from storage.", http.StatusInternalServerError)
			return
		}
		s.streamObject(w, r, body, length, contentTypeFor(filePath, key))
		return
	}

	// Real missing asset (has a file extension) → 404, no SPA fallback.
	if keys.HasExtension(filePath) {
		http.Error(w, "File not found: "+filePath, http.StatusNotFound)
		return
	}

	// SPA fallback: client-side route → serve index.html.
	for _, fbKey := range keys.SPAFallbackKeys(root.Prefix, root.ServeDir) {
		body, length, err := s.store.GetObject(r.Context(), s.bucket, fbKey)
		if err != nil {
			if s3store.IsNotFound(err) {
				continue
			}
			s.logger.Error("s3 spa fallback fetch failed", "key", fbKey, "error", err)
			http.Error(w, "Internal Server Error fetching from storage.", http.StatusInternalServerError)
			return
		}
		s.streamObject(w, r, body, length, "text/html")
		return
	}

	http.Error(w, "Not Found: index.html missing from deployment artifacts.", http.StatusNotFound)
}

func (s *Server) streamObject(w http.ResponseWriter, r *http.Request, body io.ReadCloser, length int64, contentType string) {
	defer body.Close()
	w.Header().Set("Content-Type", contentType)
	if length > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, body); err != nil {
		s.logger.Error("stream object failed", "error", err)
	}
}

// contentTypeFor prefers the requested path's extension, then the matched
// S3 key's (a request for "/about" may match "about.html").
func contentTypeFor(filePath, matchedKey string) string {
	if ct := mimeByExtension(keys.Extension(filePath)); ct != "" {
		return ct
	}
	if ct := mimeByExtension(keys.Extension(matchedKey)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

var mimeTypes = map[string]string{
	".html":  "text/html; charset=utf-8",
	".htm":   "text/html; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".mjs":   "text/javascript; charset=utf-8",
	".json":  "application/json",
	".map":   "application/json",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".gif":   "image/gif",
	".svg":   "image/svg+xml",
	".ico":   "image/x-icon",
	".webp":  "image/webp",
	".avif":  "image/avif",
	".txt":   "text/plain; charset=utf-8",
	".xml":   "application/xml",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".otf":   "font/otf",
	".eot":   "application/vnd.ms-fontobject",
	".mp4":   "video/mp4",
	".webm":  "video/webm",
	".pdf":   "application/pdf",
}

func mimeByExtension(ext string) string {
	return mimeTypes[strings.ToLower(ext)]
}
