package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/TingRuDeng/weclaw/mobile"
)

const maxMobileAdminRequestBytes = 32 * 1024

func (s *Server) handleMobilePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 POST")
		return
	}
	if !s.authorizeLocalControl(w, r) || !s.requireMobileDevices(w) {
		return
	}
	pair, err := s.mobileDevices.CreatePair()
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "mobile_unavailable", "手机配对暂不可用")
		return
	}
	writeJSONResponse(w, pair)
}

func (s *Server) handleMobileDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 GET")
		return
	}
	if !s.authorizeLocalControl(w, r) || !s.requireMobileDevices(w) {
		return
	}
	writeJSONResponse(w, map[string]any{"devices": s.mobileDevices.ListDevices()})
}

func (s *Server) handleMobileDevicePath(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeLocalControl(w, r) || !s.requireMobileDevices(w) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/mobile/devices/")
	if rest == "revoke" {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 POST")
			return
		}
		var request struct {
			ID string `json:"id"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMobileAdminRequestBytes))
		if err := decoder.Decode(&request); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "请求 JSON 无效")
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "请求只能包含一个 JSON 值")
			return
		}
		s.revokeMobileDevice(w, request.ID)
		return
	}
	if r.Method != http.MethodDelete {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 DELETE")
		return
	}
	id, err := url.PathUnescape(strings.Trim(rest, "/"))
	if err != nil || id == "" || strings.Contains(id, "/") {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "设备 ID 无效")
		return
	}
	s.revokeMobileDevice(w, id)
}

func (s *Server) revokeMobileDevice(w http.ResponseWriter, id string) {
	device, err := s.mobileDevices.Revoke(strings.TrimSpace(id))
	if err != nil {
		if errors.Is(err, mobile.ErrDeviceNotFound) {
			writeJSONError(w, http.StatusNotFound, "device_not_found", "设备不存在")
			return
		}
		writeJSONError(w, http.StatusServiceUnavailable, "mobile_unavailable", "吊销设备失败")
		return
	}
	writeJSONResponse(w, map[string]any{"status": "ok", "device": device})
}

func (s *Server) requireMobileDevices(w http.ResponseWriter) bool {
	if s.mobileDevices != nil {
		return true
	}
	writeJSONError(w, http.StatusServiceUnavailable, "mobile_disabled", "手机控制面未启用")
	return false
}
