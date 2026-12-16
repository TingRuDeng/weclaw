package mobile

import (
	"crypto/subtle"
	"errors"
	"mime"
	"net/http"
	"strings"
	"time"
)

const (
	cookieNameSecure = "__Host-weclaw-mobile"
	cookieNameHTTP   = "weclaw-mobile"
	csrfHeader       = "X-WeClaw-CSRF"
)

type authContext struct {
	Device    Device
	RawToken  string
	CSRFToken string
}

func (s *Server) cookieName() string {
	if s.secureOrigin {
		return cookieNameSecure
	}
	return cookieNameHTTP
}

func (s *Server) cookieMaxAge() int {
	if s.secureOrigin {
		return int(webHTTPSDeviceTTL.Seconds())
	}
	return int(webHTTPDeviceTTL.Seconds())
}

func (s *Server) setSessionCookie(w http.ResponseWriter, rawToken string) {
	cookie := &http.Cookie{
		Name:     s.cookieName(),
		Value:    rawToken,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   s.secureOrigin,
		MaxAge:   s.cookieMaxAge(),
	}
	http.SetCookie(w, cookie)
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	cookie := &http.Cookie{
		Name:     s.cookieName(),
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   s.secureOrigin,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
	}
	http.SetCookie(w, cookie)
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (authContext, bool) {
	bearer := bearerToken(r)
	hasBearerHeader := strings.TrimSpace(r.Header.Get("Authorization")) != ""
	cookieSecure, hasSecureCookie := readCookie(r, cookieNameSecure)
	cookieHTTP, hasHTTPCookie := readCookie(r, cookieNameHTTP)

	if hasBearerHeader {
		if hasSecureCookie || hasHTTPCookie {
			writeAPIError(w, http.StatusUnauthorized, "session_expired", "凭证类型与传输方式不匹配")
			return authContext{}, false
		}
		if bearer == "" {
			writeAPIError(w, http.StatusUnauthorized, "session_expired", "缺少有效的 Bearer 凭证")
			return authContext{}, false
		}
		device, err := s.manager.Authenticate(bearer)
		if err != nil {
			writeDeviceAuthError(w, err)
			return authContext{}, false
		}
		if device.ClientType != "native" {
			writeAPIError(w, http.StatusUnauthorized, "session_expired", "凭证类型与传输方式不匹配")
			return authContext{}, false
		}
		return authContext{Device: device, RawToken: bearer}, true
	}

	expectedName := s.cookieName()
	var rawToken string
	var hasExpected bool
	if expectedName == cookieNameSecure {
		rawToken, hasExpected = cookieSecure, hasSecureCookie
	} else {
		rawToken, hasExpected = cookieHTTP, hasHTTPCookie
	}
	if !hasExpected {
		if hasSecureCookie || hasHTTPCookie {
			writeAPIError(w, http.StatusUnauthorized, "session_expired", "凭证类型与传输方式不匹配")
			return authContext{}, false
		}
		writeAPIError(w, http.StatusUnauthorized, "session_expired", "需要有效的设备会话")
		return authContext{}, false
	}
	device, err := s.manager.Authenticate(rawToken)
	if err != nil {
		writeDeviceAuthError(w, err)
		return authContext{}, false
	}
	if device.ClientType != "web" {
		writeAPIError(w, http.StatusUnauthorized, "session_expired", "凭证类型与传输方式不匹配")
		return authContext{}, false
	}
	auth := authContext{Device: device, RawToken: rawToken, CSRFToken: CSRFToken(rawToken)}
	if isWriteMethod(r.Method) {
		if !s.hasExpectedOrigin(r) {
			writeAPIError(w, http.StatusForbidden, "origin_forbidden", "写请求必须来自已配置的公网 Origin")
			return authContext{}, false
		}
		if requestHasBody(r) && !isJSONContentType(r.Header.Get("Content-Type")) {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "写请求必须使用 application/json")
			return authContext{}, false
		}
		provided := strings.TrimSpace(r.Header.Get(csrfHeader))
		if provided == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(auth.CSRFToken)) != 1 {
			writeAPIError(w, http.StatusForbidden, "csrf_invalid", "CSRF 校验失败")
			return authContext{}, false
		}
	}
	return auth, true
}

func writeDeviceAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrDeviceRevoked):
		writeAPIError(w, http.StatusUnauthorized, "session_revoked", "设备会话已吊销")
	case errors.Is(err, ErrDeviceExpired), errors.Is(err, ErrDeviceUnknown):
		writeAPIError(w, http.StatusUnauthorized, "session_expired", "设备会话已过期或无效")
	default:
		writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "设备会话校验失败")
	}
}

func bearerToken(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if raw == "" {
		return ""
	}
	fields := strings.Fields(raw)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return ""
	}
	return strings.TrimSpace(fields[1])
}

func readCookie(r *http.Request, name string) (string, bool) {
	cookie, err := r.Cookie(name)
	if err != nil || cookie == nil || strings.TrimSpace(cookie.Value) == "" {
		return "", false
	}
	return cookie.Value, true
}

func isWriteMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func requestHasBody(r *http.Request) bool {
	if r.ContentLength != 0 {
		return true
	}
	return len(r.TransferEncoding) > 0
}

func isJSONContentType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(value))
	return err == nil && strings.EqualFold(mediaType, "application/json")
}
