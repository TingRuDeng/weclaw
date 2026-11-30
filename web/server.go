package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/internal/auththrottle"
)

//go:embed static/*
var staticFS embed.FS

// Options 配置 web 面板服务。
type Options struct {
	Addr              string
	Token             string
	AllowInsecureHTTP bool
}

// Server 提供本机配置面板的 HTTP 服务。
type Server struct {
	addr              string
	token             string
	cfg               *configService
	wechatLogins      *wechatLoginStore
	authThrottle      *auththrottle.Throttle
	allowInsecureHTTP bool
}

const (
	httpReadHeaderTimeout = 5 * time.Second
	httpReadTimeout       = 15 * time.Second
	httpWriteTimeout      = 2 * time.Minute
	httpIdleTimeout       = 60 * time.Second
)

// NewServer 创建配置面板服务。
func NewServer(opts Options) *Server {
	addr := strings.TrimSpace(opts.Addr)
	if addr == "" {
		addr = "127.0.0.1:39282"
	}
	return &Server{
		addr:              addr,
		token:             strings.TrimSpace(opts.Token),
		cfg:               newConfigService(),
		wechatLogins:      newWechatLoginStore(),
		authThrottle:      auththrottle.New(),
		allowInsecureHTTP: opts.AllowInsecureHTTP,
	}
}

// Addr 返回监听地址。
func (s *Server) Addr() string { return s.addr }

// Validate 默认只允许回环监听；非回环明文 HTTP 必须同时显式确认风险并配置 token。
func (s *Server) Validate() error {
	if isLoopbackListenAddr(s.addr) {
		return nil
	}
	if s.token == "" {
		return fmt.Errorf("web panel token is required when addr %q is not loopback", s.addr)
	}
	if !s.allowInsecureHTTP {
		return fmt.Errorf("web panel addr %q is non-loopback but the built-in server uses plain HTTP; pass --allow-insecure-http only on a trusted network or use an HTTPS tunnel", s.addr)
	}
	return nil
}

// Listen 校验配置并同步绑定 TCP 监听端口，避免打开浏览器时端口尚未就绪或被占用。
func (s *Server) Listen() (net.Listener, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return net.Listen("tcp", s.addr)
}

// Serve 在已绑定的监听端口上启动 HTTP 服务，阻塞直到 ctx 取消。
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if err := s.Validate(); err != nil {
		return err
	}
	mux := http.NewServeMux()
	s.routes(mux)

	srv := newHTTPServer(ln.Addr().String(), s.guard(mux))
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// Run 启动 HTTP 服务，阻塞直到 ctx 取消。
func (s *Server) Run(ctx context.Context) error {
	ln, err := s.Listen()
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln)
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
	}
}

func (s *Server) routes(mux *http.ServeMux) {
	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(sub))))
	mux.HandleFunc("/", s.handleIndex(sub))

	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/feishu/credentials", s.handleFeishuCredentials)
	mux.HandleFunc("/api/validate/feishu", s.handleValidateFeishu)
	mux.HandleFunc("/api/wechat/login/start", s.handleWeChatLoginStart)
	mux.HandleFunc("/api/wechat/login/status", s.handleWeChatLoginStatus)
	mux.HandleFunc("/api/wechat/login/qr", s.handleWeChatLoginQR)
}

// guard 应用同源防护 + 常量时间 token 校验；静态资源与首页放行 token 但仍做同源。
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSensitiveResponseHeaders(w)
		if s.token == "" && !isLoopbackHostAuthority(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if !s.sameOrigin(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			client := auththrottle.ClientKey(r)
			if s.authThrottle.Blocked(client) {
				http.Error(w, "too many failed auth attempts, slow down", http.StatusTooManyRequests)
				return
			}
			if !s.authorized(r) {
				s.authThrottle.Fail(client)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			s.authThrottle.Reset(client)
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackHostAuthority(authority string) bool {
	authority = strings.TrimSpace(authority)
	host, _, err := net.SplitHostPort(authority)
	if err != nil {
		host = strings.Trim(authority, "[]")
	}
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) authorized(r *http.Request) bool {
	if s.token == "" {
		return true
	}
	return constantTimeEqual(tokenFromRequest(r), s.token)
}

// sameOrigin 拒绝来自其它源的请求，防 DNS rebinding / CSRF。无 Origin/Referer 的同机直连放行。
func (s *Server) sameOrigin(r *http.Request) bool {
	originHeader := strings.TrimSpace(r.Header.Get("Origin"))
	origin := originHeader
	if origin == "" {
		origin = strings.TrimSpace(r.Header.Get("Referer"))
	}
	if origin == "" {
		return true // 非浏览器跨站场景(如本地 curl)；token 仍是主防线
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.User != nil || u.Host == "" || !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func tokenFromRequest(r *http.Request) string {
	if t := strings.TrimSpace(r.Header.Get("X-WeClaw-Token")); t != "" {
		return t
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if fields := strings.Fields(auth); len(fields) == 2 && strings.EqualFold(fields[0], "Bearer") {
		return strings.TrimSpace(fields[1])
	}
	return ""
}

func setSensitiveResponseHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
}

func constantTimeEqual(got, want string) bool {
	if got == "" || want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func isLoopbackListenAddr(addr string) bool {
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}
