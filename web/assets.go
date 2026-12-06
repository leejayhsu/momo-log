package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"
)

// StaticFiles contains the web package's self-hosted assets.
//
//go:embed static/*
var StaticFiles embed.FS

var staticHashes sync.Map

// OfflineHandlers publishes an account-free logger and versions its cache with
// the rendered shell and the exact assets that the shell uses.
func OfflineHandlers() (http.Handler, http.Handler) {
	var page bytes.Buffer
	if err := offlinePage().Render(context.Background(), &page); err != nil {
		panic(err)
	}
	queue := staticURL("trip-queue.js")
	assets := []string{
		"/offline", queue, staticURL("app.js"), staticURL("app.css"), staticURL("shadcn.css"),
		staticURL("manifest.webmanifest"), staticURL("apple-touch-icon.png"),
		staticURL("animations/momo-poo-loop.webp"),
	}
	assetList, _ := json.Marshal(assets)
	queueURL, _ := json.Marshal(queue)
	script, err := StaticFiles.ReadFile("static/sw.js")
	if err != nil {
		panic(err)
	}
	hash := sha256.New()
	hash.Write(page.Bytes())
	hash.Write(assetList)
	hash.Write(script)
	worker := fmt.Sprintf("const offlineCache = 'momo-offline-%x';\nconst offlineAssets = %s;\nimportScripts(%s);\n%s",
		hash.Sum(nil)[:8], assetList, queueURL, script)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeContent(w, r, "offline.html", time.Time{}, bytes.NewReader(page.Bytes()))
		}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeContent(w, r, "sw.js", time.Time{}, strings.NewReader(worker))
		})
}

func staticURL(name string) string {
	hash, err := staticHash(name)
	if err != nil {
		panic(err)
	}
	return "/static/" + hash + "/" + name
}

func staticHash(name string) (string, error) {
	if hash, ok := staticHashes.Load(name); ok {
		return hash.(string), nil
	}
	data, err := StaticFiles.ReadFile("static/" + name)
	if err != nil {
		return "", fmt.Errorf("hash static asset %q: %w", name, err)
	}
	sum := sha256.Sum256(data)
	hash := fmt.Sprintf("%x", sum[:6])
	staticHashes.Store(name, hash)
	return hash, nil
}

// StaticHandler serves embedded assets at paths relative to /static/.
func StaticHandler() http.Handler {
	static, err := fs.Sub(StaticFiles, "static")
	if err != nil {
		panic(err)
	}
	files := http.FileServer(http.FS(static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		hash, name, hashed := strings.Cut(path, "/")
		if hashed && len(hash) == 12 {
			expected, err := staticHash(name)
			if err != nil || hash != expected {
				http.NotFound(w, r)
				return
			}
			r = r.Clone(r.Context())
			r.URL.Path = "/" + name
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
}
