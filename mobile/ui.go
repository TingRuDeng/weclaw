package mobile

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

const mobileContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

// 显式列出生产静态文件，避免测试文件或未来误加入的非运行时资产进入二进制。
//
//go:embed static/index.html static/manifest.webmanifest static/icon.svg static/app.css static/app.js static/bridge.js static/render.js static/state.js
var mobileStaticFS embed.FS

func (s *Server) isStaticUIPath(requestPath string) bool {
	return requestPath == "/" || requestPath == "/manifest.webmanifest" || strings.HasPrefix(requestPath, "/static/")
}

func (s *Server) handleStaticUI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "方法不允许", http.StatusMethodNotAllowed)
		return
	}
	switch {
	case r.URL.Path == "/":
		serveMobileAsset(w, r, "static/index.html", "text/html; charset=utf-8", "no-store")
	case r.URL.Path == "/manifest.webmanifest":
		serveMobileAsset(w, r, "static/manifest.webmanifest", "application/manifest+json; charset=utf-8", "no-store")
	default:
		relative := strings.TrimPrefix(r.URL.Path, "/static/")
		if !isCleanStaticPath(relative) {
			http.NotFound(w, r)
			return
		}
		contentType, cacheControl, ok := staticAssetHeaders(relative)
		if !ok {
			http.NotFound(w, r)
			return
		}
		serveMobileAsset(w, r, "static/"+relative, contentType, cacheControl)
	}
}

func isCleanStaticPath(relative string) bool {
	if relative == "" || strings.HasPrefix(relative, "/") || strings.Contains(relative, "\\") ||
		strings.ContainsRune(relative, '\x00') {
		return false
	}
	cleaned := path.Clean(relative)
	return cleaned == relative && cleaned != "." && cleaned != ".." && !strings.HasPrefix(cleaned, "../")
}

func staticAssetHeaders(relative string) (string, string, bool) {
	switch path.Ext(relative) {
	case ".css":
		return "text/css; charset=utf-8", "no-cache", true
	case ".js":
		return "text/javascript; charset=utf-8", "no-cache", true
	case ".svg":
		return "image/svg+xml", "no-cache", true
	default:
		return "", "", false
	}
}

func serveMobileAsset(w http.ResponseWriter, r *http.Request, name, contentType, cacheControl string) {
	payload, err := fs.ReadFile(mobileStaticFS, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	headers := w.Header()
	headers.Set("Content-Type", contentType)
	headers.Set("Cache-Control", cacheControl)
	headers.Set("Content-Security-Policy", mobileContentSecurityPolicy)
	headers.Set("Referrer-Policy", "no-referrer")
	headers.Set("X-Content-Type-Options", "nosniff")
	headers.Set("X-WeClaw-Mobile", "1")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(payload)
}
