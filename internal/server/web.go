package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

type webAsset struct {
	data, compressed                  []byte
	contentType, etag, compressedETag string
}

func newWebHandler(web fs.FS) http.Handler {
	files := http.FileServer(http.FS(web))
	var assets sync.Map
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || strings.HasSuffix(r.URL.Path, "/index.html") {
			files.ServeHTTP(w, r)
			return
		}
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name == "" {
			name = "index.html"
		} else if strings.HasSuffix(r.URL.Path, "/") {
			files.ServeHTTP(w, r)
			return
		}
		cached, ok := assets.Load(name)
		if !ok {
			asset, err := loadWebAsset(web, name)
			if err != nil {
				files.ServeHTTP(w, r)
				return
			}
			// Embedded files are immutable; retain their encoded representations.
			cached, _ = assets.LoadOrStore(name, asset)
		}
		asset := cached.(*webAsset)
		data, etag := asset.data, asset.etag
		if len(asset.compressed) > 0 {
			w.Header().Add("Vary", "Accept-Encoding")
			if r.Header.Get("Range") == "" && acceptsWebGzip(strings.Join(r.Header.Values("Accept-Encoding"), ",")) {
				data, etag = asset.compressed, asset.compressedETag
				w.Header().Set("Content-Encoding", "gzip")
			}
		}
		// Stable URLs must be revalidated after an application update.
		w.Header().Set("Cache-Control", "public, no-cache")
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", asset.contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	})
}

func loadWebAsset(web fs.FS, name string) (*webAsset, error) {
	data, err := fs.ReadFile(web, name)
	if err != nil {
		return nil, err
	}
	asset := &webAsset{
		data:        data,
		contentType: mime.TypeByExtension(path.Ext(name)),
		etag:        fmt.Sprintf("\"%x\"", sha256.Sum256(data)),
	}
	if asset.contentType == "" {
		asset.contentType = http.DetectContentType(data)
	}
	compressible := false
	switch path.Ext(name) {
	case ".html", ".css", ".js", ".json", ".svg":
		compressible = len(data) >= 1024
	}
	if compressible {
		var output bytes.Buffer
		compressor := gzip.NewWriter(&output)
		_, writeErr := compressor.Write(data)
		closeErr := compressor.Close()
		if writeErr == nil && closeErr == nil && output.Len() < len(data) {
			asset.compressed = output.Bytes()
			asset.compressedETag = fmt.Sprintf("\"%x\"", sha256.Sum256(asset.compressed))
		}
	}
	return asset, nil
}

func acceptsWebGzip(value string) bool {
	wildcard := false
	for _, item := range strings.Split(value, ",") {
		parts := strings.Split(item, ";")
		coding := strings.TrimSpace(parts[0])
		if !strings.EqualFold(coding, "gzip") && coding != "*" {
			continue
		}
		quality := 1.0
		for _, parameter := range parts[1:] {
			key, value, ok := strings.Cut(parameter, "=")
			if ok && strings.EqualFold(strings.TrimSpace(key), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err != nil || q < 0 || q > 1 {
					quality = 0
				} else {
					quality = q
				}
			}
		}
		if strings.EqualFold(coding, "gzip") {
			return quality > 0
		}
		wildcard = quality > 0
	}
	return wildcard
}
