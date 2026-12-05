package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"push2prod/routing-service-go/internal/resolve"
)

// fakeStore is an in-memory ObjectStore.
type fakeStore struct {
	objects map[string]string
}

var errFakeNotFound = errors.New("NoSuchKey")

func (f *fakeStore) GetObject(_ context.Context, _, key string) (io.ReadCloser, int64, error) {
	content, ok := f.objects[key]
	if !ok {
		// s3store.IsNotFound needs a real AWS 404 shape; handler treats any
		// non-404 error as 500 — so fakes must return a smithy-style 404.
		// We use a sentinel the handler recognizes via a wrapper below.
		return nil, 0, errFakeNotFound
	}
	return io.NopCloser(strings.NewReader(content)), int64(len(content)), nil
}

type fakeResolver struct {
	root *resolve.ServeRoot
	err  error
}

func (f fakeResolver) Resolve(_ context.Context, _ string) (*resolve.ServeRoot, error) {
	return f.root, f.err
}

func newTestServer(objects map[string]string) *Server {
	// Wrap store so errFakeNotFound maps to a real 404-classified error.
	return &Server{
		resolver: fakeResolver{root: &resolve.ServeRoot{Prefix: "deployments/d1", ServeDir: "out"}},
		store:    &notFoundMappingStore{inner: &fakeStore{objects: objects}},
		bucket:   "test-bucket",
	}
}

type notFoundMappingStore struct{ inner *fakeStore }

func (s *notFoundMappingStore) GetObject(ctx context.Context, bucket, key string) (io.ReadCloser, int64, error) {
	body, length, err := s.inner.GetObject(ctx, bucket, key)
	if errors.Is(err, errFakeNotFound) {
		return nil, 0, &fakeNotFoundError{}
	}
	return body, length, err
}

// fakeNotFoundError mimics an AWS 404 (smithyhttp.ResponseError shape is
// checked by interface in s3store.IsNotFound via HTTPStatusCode()).
type fakeNotFoundError struct{}

func (e *fakeNotFoundError) Error() string       { return "NotFound" }
func (e *fakeNotFoundError) HTTPStatusCode() int { return 404 }

func doRequest(s *Server, method, host, target string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	if host != "" {
		req.Host = host
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestServeIndexViaSubdomainRoot(t *testing.T) {
	s := newTestServer(map[string]string{
		"deployments/d1/out/index.html": "<h1>hello</h1>",
	})
	rec := doRequest(s, "GET", "myapp.localhost:4002", "/", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "hello") {
		t.Fatalf("unexpected body %q", rec.Body.String())
	}
}

func TestServeAssetContentTypeFromMatchedKey(t *testing.T) {
	s := newTestServer(map[string]string{
		"deployments/d1/out/about.html": "<p>about</p>",
	})
	rec := doRequest(s, "GET", "myapp.localhost:4002", "/about", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	// Requested path has no extension → content type comes from matched key (.html)
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("expected text/html content type, got %q", ct)
	}
}

func TestMissingAssetWithExtension404(t *testing.T) {
	s := newTestServer(map[string]string{
		"deployments/d1/out/index.html": "<h1>home</h1>",
	})
	rec := doRequest(s, "GET", "myapp.localhost:4002", "/assets/missing.css", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestSPAfallbackForClientRoute(t *testing.T) {
	s := newTestServer(map[string]string{
		"deployments/d1/out/index.html": "<h1>spa</h1>",
	})
	rec := doRequest(s, "GET", "myapp.localhost:4002", "/dashboard/settings", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected SPA fallback 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "spa") {
		t.Fatalf("expected index.html body, got %q", rec.Body.String())
	}
}

func TestSitePrefixStripRedirectOnSubdomain(t *testing.T) {
	s := newTestServer(nil)
	rec := doRequest(s, "GET", "myapp.localhost:4002", "/site/myapp/about?x=1", nil)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("expected 301, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/about?x=1" {
		t.Fatalf("expected redirect to /about?x=1, got %q", loc)
	}
}

func TestBareSiteSlugRedirectsToSlash(t *testing.T) {
	s := newTestServer(nil)
	rec := doRequest(s, "GET", "localhost:4002", "/site/myapp", nil)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("expected 301, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/site/myapp/" {
		t.Fatalf("expected /site/myapp/, got %q", loc)
	}
}

func TestRefererFallbackServesAsset(t *testing.T) {
	s := newTestServer(map[string]string{
		"deployments/d1/out/_next/static/css/app.css": "body{}",
	})
	rec := doRequest(s, "GET", "127.0.0.1:4002", "/_next/static/css/app.css", map[string]string{
		"Referer": "http://127.0.0.1:4002/site/myapp/",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 via referer fallback, got %d (%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Fatalf("expected css content type, got %q", ct)
	}
}

func TestUnknownProject404(t *testing.T) {
	s := &Server{
		resolver: fakeResolver{root: nil},
		store:    &notFoundMappingStore{inner: &fakeStore{objects: nil}},
		bucket:   "test-bucket",
	}
	rec := doRequest(s, "GET", "nope.localhost:4002", "/", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown slug, got %d", rec.Code)
	}
}
