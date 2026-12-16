package mobile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	sseWriteTimeout = 10 * time.Second
	sseHeartbeat    = 15 * time.Second
)

type sseConnection struct {
	id       uint64
	deviceID string
	stop     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	reason   string
	cancel   context.CancelFunc
}

func (c *sseConnection) closeWithReason(reason string) {
	if c == nil {
		return
	}
	c.once.Do(func() {
		c.mu.Lock()
		if c.reason == "" {
			c.reason = reason
		}
		cancel := c.cancel
		close(c.stop)
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	})
}

func (c *sseConnection) setCancel(cancel context.CancelFunc) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.cancel = cancel
	closed := false
	select {
	case <-c.stop:
		closed = true
	default:
	}
	c.mu.Unlock()
	if closed && cancel != nil {
		cancel()
	}
}

func (c *sseConnection) reasonText() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reason
}

type sseHub struct {
	mu       sync.Mutex
	nextID   uint64
	byDevice map[string]map[uint64]*sseConnection
}

func newSSEHub() *sseHub {
	return &sseHub{byDevice: make(map[string]map[uint64]*sseConnection)}
}

func (h *sseHub) register(deviceID string) *sseConnection {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextID++
	connection := &sseConnection{id: h.nextID, deviceID: deviceID, stop: make(chan struct{})}
	if h.byDevice[deviceID] == nil {
		h.byDevice[deviceID] = make(map[uint64]*sseConnection)
	}
	h.byDevice[deviceID][connection.id] = connection
	return connection
}

func (h *sseHub) unregister(connection *sseConnection) {
	if connection == nil {
		return
	}
	h.mu.Lock()
	delete(h.byDevice[connection.deviceID], connection.id)
	if len(h.byDevice[connection.deviceID]) == 0 {
		delete(h.byDevice, connection.deviceID)
	}
	h.mu.Unlock()
}

func (h *sseHub) revokeDevice(deviceID string) {
	h.mu.Lock()
	connections := make([]*sseConnection, 0, len(h.byDevice[deviceID]))
	for _, connection := range h.byDevice[deviceID] {
		connections = append(connections, connection)
	}
	h.mu.Unlock()
	for _, connection := range connections {
		connection.closeWithReason("revoked")
	}
}

func (h *sseHub) closeAll() {
	h.mu.Lock()
	connections := make([]*sseConnection, 0)
	for _, group := range h.byDevice {
		for _, connection := range group {
			connections = append(connections, connection)
		}
	}
	h.mu.Unlock()
	for _, connection := range connections {
		connection.closeWithReason("server_closed")
	}
}

type sseWriter struct {
	w          http.ResponseWriter
	controller *http.ResponseController
	generation string
	seq        uint64
}

func newSSEWriter(w http.ResponseWriter, generation string) *sseWriter {
	return &sseWriter{
		w: w, controller: http.NewResponseController(w), generation: generation,
	}
}

func (s *sseWriter) writeEvent(eventType string, data any, eventID string) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	var builder strings.Builder
	if eventID != "" {
		builder.WriteString("id: ")
		builder.WriteString(eventID)
		builder.WriteByte('\n')
	}
	builder.WriteString("event: ")
	builder.WriteString(eventType)
	builder.WriteByte('\n')
	builder.WriteString("data: ")
	builder.Write(payload)
	builder.WriteString("\n\n")
	return s.writeRaw(builder.String())
}

func (s *sseWriter) nextEventID() string {
	s.seq++
	return fmt.Sprintf("%s:%d", s.generation, s.seq)
}

func (s *sseWriter) heartbeat() error {
	return s.writeRaw(": keepalive\n\n")
}

func (s *sseWriter) writeRaw(raw string) error {
	if err := s.controller.SetWriteDeadline(time.Now().Add(sseWriteTimeout)); err != nil {
		if !errors.Is(err, http.ErrNotSupported) {
			return err
		}
	}
	if _, err := s.w.Write([]byte(raw)); err != nil {
		return err
	}
	if err := s.controller.Flush(); err != nil {
		return err
	}
	_ = s.controller.SetWriteDeadline(time.Time{})
	return nil
}
