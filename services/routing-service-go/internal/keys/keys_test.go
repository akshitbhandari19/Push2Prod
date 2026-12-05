package keys

import (
	"reflect"
	"strings"
	"testing"
)

func TestCandidateKeysNextStaticAsset(t *testing.T) {
	// _next/static/css/x.css with serveDir=out (Next static export):
	// serveDir first, then prefix/_next... remapped variants.
	got := CandidateKeys("deployments/d1", "out", "_next/static/css/app.css")
	wantFirst := "deployments/d1/out/_next/static/css/app.css"
	if len(got) == 0 || got[0] != wantFirst {
		t.Fatalf("expected first candidate %q, got %v", wantFirst, got)
	}
	contains := map[string]bool{}
	for _, k := range got {
		contains[k] = true
	}
	for _, want := range []string{
		"deployments/d1/_next/static/css/app.css",
		"deployments/d1/static/css/app.css", // _next/ stripped
		"deployments/d1/out/static/css/app.css",
		"deployments/d1/server/app/_next/static/css/app.css",
		"deployments/d1/public/_next/static/css/app.css",
	} {
		if !contains[want] {
			t.Fatalf("missing candidate %q in %v", want, got)
		}
	}
}

func TestCandidateKeysExtensionlessPage(t *testing.T) {
	got := CandidateKeys("deployments/d1", "", "about")
	contains := map[string]bool{}
	for _, k := range got {
		contains[k] = true
	}
	for _, want := range []string{
		"deployments/d1/about",
		"deployments/d1/about.html",
		"deployments/d1/about/index.html",
	} {
		if !contains[want] {
			t.Fatalf("missing candidate %q in %v", want, got)
		}
	}
	// Extensionless path must NOT try the .html of a file that has an extension.
	gotFile := CandidateKeys("deployments/d1", "", "assets/logo.png")
	for _, k := range gotFile {
		if k == "deployments/d1/assets/logo.png.html" {
			t.Fatalf("file with extension should not get .html variation: %v", gotFile)
		}
	}
}

func TestCandidateKeysRootIndex(t *testing.T) {
	for _, fp := range []string{"", "/", "index.html"} {
		got := CandidateKeys("deployments/d1", "public", fp)
		if len(got) == 0 || got[0] != "deployments/d1/public/index.html" {
			t.Fatalf("path %q: expected public/index.html first, got %v", fp, got)
		}
	}
}

func TestCandidateKeysNoDuplicatesAndNormalized(t *testing.T) {
	got := CandidateKeys("deployments/d1", "", "index.html")
	// serveDir empty: prefix/server/app/index.html appears once, no "//" anywhere.
	seen := map[string]bool{}
	for _, k := range got {
		if seen[k] {
			t.Fatalf("duplicate candidate %q in %v", k, got)
		}
		seen[k] = true
		if strings.Contains(k, "//") {
			t.Fatalf("unnormalized key %q", k)
		}
	}
}

func TestSPAFallbackKeys(t *testing.T) {
	got := SPAFallbackKeys("deployments/d1", "out")
	want := []string{
		"deployments/d1/out/index.html",
		"deployments/d1/index.html",
		"deployments/d1/server/app/index.html",
		"deployments/d1/server/pages/index.html",
		"deployments/d1/public/index.html",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestServeDirFromIndexKey(t *testing.T) {
	cases := []struct{ prefix, key, want string }{
		{"deployments/d1", "deployments/d1/index.html", ""},
		{"deployments/d1", "deployments/d1/public/index.html", "public"},
		{"deployments/d1", "deployments/d1/out/index.html", "out"},
		{"deployments/d1", "deployments/d1/server/app/index.html", "server/app"},
	}
	for _, c := range cases {
		if got := ServeDirFromIndexKey(c.prefix, c.key); got != c.want {
			t.Errorf("ServeDirFromIndexKey(%q,%q) = %q want %q", c.prefix, c.key, got, c.want)
		}
	}
}

func TestHasExtensionNodeSemantics(t *testing.T) {
	cases := map[string]bool{
		"about":                    false,
		"about.html":               true,
		"assets/logo.png":          true,
		"a.b/c":                    false, // dot in directory name does not count
		".hidden":                  false, // Node path.extname(".hidden") == ""
		"file.":                    true,  // Node path.extname("file.") == "."
		"_next/static/css/app.css": true,
	}
	for fp, want := range cases {
		if got := HasExtension(fp); got != want {
			t.Errorf("HasExtension(%q) = %v want %v", fp, got, want)
		}
	}
}
