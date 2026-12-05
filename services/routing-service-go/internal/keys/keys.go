// Package keys builds the ordered S3 candidate keys for a requested file.
//
// Port of getCandidateS3Keys from the TypeScript routing-service
// (services/routing-service/src/index.ts). Deployed sites come from many
// frameworks (Next.js static export, Vite, plain HTML), so one URL can map
// to several plausible S3 keys — the server tries them in priority order
// and buffers nothing: duplicates are removed while preserving order.
package keys

import (
	"path"
	"strings"
)

// Normalize collapses repeated slashes in an S3 key ("a//b" -> "a/b").
func Normalize(key string) string {
	for strings.Contains(key, "//") {
		key = strings.ReplaceAll(key, "//", "/")
	}
	return key
}

// HasExtension reports whether the last path segment has an extension,
// mirroring Node's path.extname() semantics (".hidden" has no extension,
// "file." has extension ".").
func HasExtension(filePath string) bool {
	base := path.Base(filePath)
	idx := strings.LastIndexByte(base, '.')
	return idx > 0
}

// Extension returns the extension (with dot) of the last segment, or "".
func Extension(filePath string) string {
	base := path.Base(filePath)
	idx := strings.LastIndexByte(base, '.')
	if idx <= 0 {
		return ""
	}
	return base[idx:]
}

// CandidateKeys returns the ordered S3 keys to try for filePath under
// prefix/serveDir. Priority (highest first):
//
//  1. serveDir-rooted path (where index.html was auto-detected)
//  2. prefix-rooted path
//  3. Next.js server/app and server/pages output layouts
//  4. _next/ asset remapping (both prefix-rooted and serveDir-rooted)
//  5. public/ assets fallback
//
// Extensionless paths also try "<path>.html" and "<path>/index.html"
// (clean-URL page routes).
func CandidateKeys(prefix, serveDir, filePath string) []string {
	clean := strings.TrimPrefix(filePath, "/")
	clean = strings.TrimSuffix(clean, "/")

	var variations []string
	if clean != "" && clean != "index.html" {
		variations = append(variations, clean)
		if !HasExtension(clean) {
			variations = append(variations, clean+".html", clean+"/index.html")
		}
	} else {
		variations = append(variations, "index.html")
	}

	var candidates []string
	for _, p := range variations {
		if serveDir != "" {
			candidates = append(candidates, Normalize(prefix+"/"+serveDir+"/"+p))
		}
		candidates = append(candidates, Normalize(prefix+"/"+p))
		candidates = append(candidates, Normalize(prefix+"/server/app/"+p))
		candidates = append(candidates, Normalize(prefix+"/server/pages/"+p))

		if strings.HasPrefix(p, "_next/") {
			withoutNext := strings.TrimPrefix(p, "_next/")
			candidates = append(candidates, Normalize(prefix+"/"+withoutNext))
			if serveDir != "" {
				candidates = append(candidates, Normalize(prefix+"/"+serveDir+"/"+withoutNext))
			}
		}

		candidates = append(candidates, Normalize(prefix+"/public/"+p))
	}

	return dedupe(candidates)
}

// SPAFallbackKeys are the index.html locations tried when an extensionless
// client-side route did not match any candidate directly.
func SPAFallbackKeys(prefix, serveDir string) []string {
	var keys []string
	if serveDir != "" {
		keys = append(keys, Normalize(prefix+"/"+serveDir+"/index.html"))
	}
	keys = append(keys,
		Normalize(prefix+"/index.html"),
		Normalize(prefix+"/server/app/index.html"),
		Normalize(prefix+"/server/pages/index.html"),
		Normalize(prefix+"/public/index.html"),
	)
	return dedupe(keys)
}

// ServeDirFromIndexKey converts a discovered index.html S3 key into the
// serveDir relative to prefix: "deployments/<id>/public/index.html" with
// prefix "deployments/<id>" -> "public". Root index -> "".
func ServeDirFromIndexKey(prefix, bestMatch string) string {
	relative := strings.TrimPrefix(bestMatch, prefix)
	relative = strings.TrimPrefix(relative, "/")
	relative = strings.TrimSuffix(relative, "index.html")
	relative = strings.TrimSuffix(relative, "/")
	return relative
}

func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, k := range in {
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}
