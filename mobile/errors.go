package mobile

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
)

type apiError struct {
	Status    int
	Code      string
	Message   string
	Retryable bool
}

func (e *apiError) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

func newAPIError(status int, code string, message string) *apiError {
	return &apiError{Status: status, Code: code, Message: message, Retryable: false}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	if payload == nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("[mobile] failed to encode JSON response: %v", err)
	}
}

func writeRawJSON(w http.ResponseWriter, status int, payload []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(payload); err != nil {
		log.Printf("[mobile] failed to write JSON response: %v", err)
	}
}

func writeAPIError(w http.ResponseWriter, status int, code string, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code": code, "message": message, "retryable": false,
		},
	})
}

func writeError(w http.ResponseWriter, err error) {
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		writeJSON(w, apiErr.Status, map[string]any{
			"error": map[string]any{
				"code": apiErr.Code, "message": apiErr.Message, "retryable": apiErr.Retryable,
			},
		})
		return
	}
	writeAPIError(w, http.StatusServiceUnavailable, "runtime_draining", "服务暂不可用")
}
