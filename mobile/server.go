package mobile

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/TingRuDeng/weclaw/config"
	"github.com/TingRuDeng/weclaw/internal/airuns"
	"github.com/TingRuDeng/weclaw/internal/auththrottle"
	"github.com/TingRuDeng/weclaw/messaging"
)

const (
	mobileReadHeaderTimeout = 5 * time.Second
	mobileIdleTimeout       = 60 * time.Second
	mobileRESTTimeout       = 20 * time.Second
	mobileMessageTimeout    = 30 * time.Second

	defaultExtraAddrRebindInterval = 10 * time.Second
	dynamicServerShutdownTimeout   = 2 * time.Second
)

// RunsClient 是手机端只读协作大盘所需的窄接口。
type RunsClient interface {
	Poll(ctx context.Context, request airuns.PollRequest) (json.RawMessage, error)
	Diff(ctx context.Context, runID string) (json.RawMessage, error)
}

// Option 调整手机服务依赖，便于运行时注入共享管理器与本地测试替身。
type Option func(*Server)

func WithDeviceManager(manager *DeviceManager) Option {
	return func(s *Server) {
		if manager != nil {
			s.manager = manager
		}
	}
}

func WithRunsClient(client RunsClient) Option {
	return func(s *Server) { s.runs = client }
}

func WithControlFacade(facade *messaging.ControlFacade) Option {
	return func(s *Server) {
		if facade != nil {
			s.control = facade
		}
	}
}

func WithPairThrottle(throttle *auththrottle.Throttle) Option {
	return func(s *Server) {
		if throttle != nil {
			s.pairThrottle = throttle
		}
	}
}

// Server 是 /mobile/v1/* 独立监听服务，不持有本机高敏 API 控制器。
type Server struct {
	cfg            config.MobileConfig
	manager        *DeviceManager
	control        *messaging.ControlFacade
	runs           RunsClient
	secureOrigin   bool
	addr           string
	addrs          []string
	allowedOrigins []*url.URL
	pairThrottle   *auththrottle.Throttle

	listenFn            func(network, address string) (net.Listener, error)
	listPrivateIPsFn    func() ([]netip.Addr, error)
	extraRebindInterval time.Duration

	stateMu               sync.Mutex
	stopping              bool
	servers               map[*http.Server]struct{}
	extraBound            map[string]bool
	lastExtraRebindErrors map[string]string
	lastDynamicScanError  string
	listenerBindings      []listenerBinding
	dynamicBindings       map[string]*dynamicBinding
	dynamicOrigins        map[string]*url.URL
	dynamicPort           string

	hub             *sseHub
	onRevokeCancel  func()
	generation      string
	handlerInstance http.Handler
}

// listenerBinding 记录 ListenAll 返回的 listener 对应的配置地址，避免用端口 :0 猜测绑定关系。
type listenerBinding struct {
	listener       net.Listener
	configuredAddr string
	extra          bool
	dynamic        bool
}

// dynamicBinding 记录成功绑定的动态私网 listener 及其当前 server 实例。
type dynamicBinding struct {
	addr     string
	origin   string
	listener net.Listener
	server   *http.Server
}

// NewServer 构造手机控制面服务，并在同一设备存储上注册吊销事件。
func NewServer(cfg config.MobileConfig, control *messaging.ControlFacade, options ...Option) (*Server, error) {
	normalized, origin, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg: normalized, control: control, secureOrigin: origin.Scheme == "https",
		addr: normalized.Addr, addrs: normalized.AllAddrs(),
		pairThrottle: auththrottle.New(), hub: newSSEHub(),
		listenFn:            net.Listen,
		listPrivateIPsFn:    listActivePrivateIPv4,
		extraRebindInterval: defaultExtraAddrRebindInterval,
		dynamicBindings:     make(map[string]*dynamicBinding),
		dynamicOrigins:      make(map[string]*url.URL),
	}
	for _, rawOrigin := range normalized.AllOrigins() {
		parsed, err := url.Parse(rawOrigin)
		if err != nil || parsed.Host == "" {
			return nil, fmt.Errorf("invalid mobile origin %q", rawOrigin)
		}
		parsed.Host = stripDefaultPort(parsed.Host, parsed.Scheme)
		s.allowedOrigins = append(s.allowedOrigins, parsed)
	}
	for _, option := range options {
		option(s)
	}
	if s.manager == nil {
		manager, err := NewDeviceManager(normalized)
		if err != nil {
			return nil, err
		}
		s.manager = manager
	}
	rawGeneration := make([]byte, 8)
	if _, err := rand.Read(rawGeneration); err != nil {
		return nil, fmt.Errorf("generate mobile stream generation: %w", err)
	}
	s.generation = fmt.Sprintf("%d", binary.BigEndian.Uint64(rawGeneration)&0x7fffffffffffffff)
	s.onRevokeCancel = s.manager.OnRevoke(func(deviceID string) {
		s.hub.revokeDevice(deviceID)
	})
	s.handlerInstance = s.routes()
	return s, nil
}

// Handler 返回仅包含 /mobile/v1/* 的 HTTP 处理器。
func (s *Server) Handler() http.Handler {
	if s == nil {
		return http.NotFoundHandler()
	}
	return s.handlerInstance
}

// Listen 同步绑定配置的监听地址。
func (s *Server) Listen() (net.Listener, error) {
	if s == nil {
		return nil, fmt.Errorf("mobile server is nil")
	}
	return s.listen("tcp", s.addr)
}

func (s *Server) listen(network, address string) (net.Listener, error) {
	if s.listenFn != nil {
		return s.listenFn(network, address)
	}
	return net.Listen(network, address)
}

// ListenAll 绑定主监听地址与全部附加地址；附加地址不存在时仅警告跳过。
func (s *Server) ListenAll() ([]net.Listener, error) {
	if s == nil {
		return nil, fmt.Errorf("mobile server is nil")
	}
	addrs := s.addrs
	if len(addrs) == 0 {
		addrs = []string{s.addr}
	}
	listeners := make([]net.Listener, 0, len(addrs))
	bindings := make([]listenerBinding, 0, len(addrs))
	for index, addr := range addrs {
		ln, err := s.listen("tcp", addr)
		if err != nil {
			if index > 0 && errors.Is(err, syscall.EADDRNOTAVAIL) {
				log.Printf("[mobile] skipping unavailable extra addr %s: %v", addr, err)
				continue
			}
			for _, opened := range listeners {
				_ = opened.Close()
			}
			s.stateMu.Lock()
			s.listenerBindings = nil
			s.extraBound = nil
			s.dynamicBindings = nil
			s.dynamicOrigins = nil
			s.stateMu.Unlock()
			if s.manager != nil {
				s.manager.SetDynamicOrigins(nil)
			}
			if index == 0 {
				return nil, err
			}
			return nil, fmt.Errorf("listen mobile extra addr %s: %w", addr, err)
		}
		listeners = append(listeners, ln)
		bindings = append(bindings, listenerBinding{listener: ln, configuredAddr: addr, extra: index > 0})
	}
	s.stateMu.Lock()
	s.listenerBindings = bindings
	s.extraBound = make(map[string]bool)
	for _, binding := range bindings {
		if binding.extra {
			s.extraBound[binding.configuredAddr] = true
		}
	}
	s.dynamicBindings = make(map[string]*dynamicBinding)
	s.dynamicOrigins = make(map[string]*url.URL)
	s.lastDynamicScanError = ""
	s.stateMu.Unlock()
	if s.manager != nil {
		s.manager.SetDynamicOrigins(nil)
	}
	if s.cfg.AutoBindPrivateIPs {
		port, portErr := listenerPort(listeners[0])
		if portErr != nil {
			log.Printf("[mobile] cannot determine dynamic bind port: %v", portErr)
		} else {
			s.stateMu.Lock()
			s.dynamicPort = port
			staticAddrs := s.staticDynamicAddrSetLocked()
			s.stateMu.Unlock()
			ips, scanErr := s.listPrivateIPs()
			if scanErr != nil {
				s.recordDynamicScanError(scanErr)
			} else {
				s.stateMu.Lock()
				s.lastDynamicScanError = ""
				s.stateMu.Unlock()
				for _, ip := range ips {
					addr := net.JoinHostPort(ip.Unmap().String(), port)
					if key := canonicalAddrKey(addr); key != "" && staticAddrs[key] {
						continue
					}
					ln, bindErr := s.listen("tcp", addr)
					if bindErr != nil {
						log.Printf("[mobile] skipping private addr %s: %v", addr, bindErr)
						continue
					}
					origin, parsed, originErr := dynamicOriginForAddr(addr)
					if originErr != nil {
						_ = ln.Close()
						log.Printf("[mobile] skipping private addr %s: %v", addr, originErr)
						continue
					}
					s.stateMu.Lock()
					if s.stopping {
						s.stateMu.Unlock()
						_ = ln.Close()
						continue
					}
					if s.dynamicBindings == nil {
						s.dynamicBindings = make(map[string]*dynamicBinding)
					}
					if s.dynamicOrigins == nil {
						s.dynamicOrigins = make(map[string]*url.URL)
					}
					if _, exists := s.dynamicBindings[addr]; exists {
						s.stateMu.Unlock()
						_ = ln.Close()
						continue
					}
					s.dynamicBindings[addr] = &dynamicBinding{
						addr: addr, origin: origin, listener: ln,
					}
					s.dynamicOrigins[origin] = parsed
					s.listenerBindings = append(s.listenerBindings, listenerBinding{
						listener: ln, configuredAddr: addr, dynamic: true,
					})
					s.refreshDynamicOriginsLocked()
					s.stateMu.Unlock()
					listeners = append(listeners, ln)
					log.Printf("[mobile] listening on private addr %s", addr)
				}
			}
		}
	}
	return listeners, nil
}

// Serve 在 ln 上提供服务，并在 ctx 取消时关闭所有 SSE 连接后优雅退出。
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if ln == nil {
		return fmt.Errorf("mobile listener is nil")
	}
	srv := s.newHTTPServer()
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			s.hub.closeAll()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = srv.Shutdown(shutdownCtx)
			cancel()
		case <-done:
		}
	}()
	log.Printf("[mobile] listening on %s", ln.Addr().String())
	err := srv.Serve(ln)
	close(done)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// ServeAll 在每个 listener 上共享同一 Handler 提供服务，ctx 取消时并发优雅关闭全部 server。
func (s *Server) ServeAll(ctx context.Context, listeners []net.Listener) error {
	if s == nil {
		return fmt.Errorf("mobile server is nil")
	}
	if len(listeners) == 0 {
		return fmt.Errorf("mobile listeners are empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, ln := range listeners {
		if ln == nil {
			return fmt.Errorf("mobile listener is nil")
		}
	}
	type listenerPlan struct {
		listener       net.Listener
		server         *http.Server
		extra          bool
		dynamic        bool
		configuredAddr string
	}
	s.stateMu.Lock()
	bindings := append([]listenerBinding(nil), s.listenerBindings...)
	s.stopping = false
	s.servers = make(map[*http.Server]struct{}, len(listeners))
	s.extraBound = make(map[string]bool)
	s.lastExtraRebindErrors = make(map[string]string)
	s.lastDynamicScanError = ""
	if s.dynamicBindings == nil {
		s.dynamicBindings = make(map[string]*dynamicBinding)
	}
	if s.dynamicOrigins == nil {
		s.dynamicOrigins = make(map[string]*url.URL)
	}
	plans := make([]listenerPlan, len(listeners))
	usedConfiguredAddrs := make(map[string]bool)
	for index, ln := range listeners {
		plan := listenerPlan{listener: ln, server: s.newHTTPServer()}
		matched := false
		for _, binding := range bindings {
			if binding.listener == ln {
				matched = true
				plan.extra = binding.extra
				plan.dynamic = binding.dynamic
				plan.configuredAddr = binding.configuredAddr
				if binding.dynamic {
					if dynamic := s.dynamicBindings[binding.configuredAddr]; dynamic != nil && dynamic.listener == ln {
						dynamic.server = plan.server
					}
				}
				break
			}
		}
		if !matched && index > 0 {
			plan.extra = true
			actualAddr := ln.Addr().String()
			for _, addr := range s.addrs[1:] {
				if addr == actualAddr && !usedConfiguredAddrs[addr] {
					plan.configuredAddr = addr
					break
				}
			}
			if plan.configuredAddr == "" && index < len(s.addrs) &&
				s.addrs[index] != "" && !usedConfiguredAddrs[s.addrs[index]] {
				plan.configuredAddr = s.addrs[index]
			}
		}
		if plan.extra && plan.configuredAddr != "" {
			s.extraBound[plan.configuredAddr] = true
			usedConfiguredAddrs[plan.configuredAddr] = true
		}
		plans[index] = plan
		s.servers[plan.server] = struct{}{}
	}
	mainListener := listeners[0]
	for _, plan := range plans {
		if !plan.extra && !plan.dynamic {
			mainListener = plan.listener
			break
		}
	}
	if port, err := listenerPort(mainListener); err == nil {
		s.dynamicPort = port
	}
	s.stateMu.Unlock()

	errCh := make(chan error, len(listeners)+1)
	var serveWG sync.WaitGroup
	serveWG.Add(len(plans))
	stop := make(chan struct{})
	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(func() {
			s.stateMu.Lock()
			s.stopping = true
			servers := make([]*http.Server, 0, len(s.servers))
			for srv := range s.servers {
				servers = append(servers, srv)
			}
			s.stateMu.Unlock()
			close(stop)
			if s.hub != nil {
				s.hub.closeAll()
			}
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var wg sync.WaitGroup
			for _, srv := range servers {
				wg.Add(1)
				go func(srv *http.Server) {
					defer wg.Done()
					_ = srv.Shutdown(shutdownCtx)
				}(srv)
			}
			wg.Wait()
			s.stateMu.Lock()
			s.dynamicBindings = nil
			s.dynamicOrigins = nil
			if len(s.listenerBindings) > 0 {
				filtered := make([]listenerBinding, 0, len(s.listenerBindings))
				for _, binding := range s.listenerBindings {
					if binding.dynamic {
						continue
					}
					filtered = append(filtered, binding)
				}
				s.listenerBindings = filtered
			}
			s.stateMu.Unlock()
			if s.manager != nil {
				s.manager.SetDynamicOrigins(nil)
			}
		})
	}
	for _, plan := range plans {
		log.Printf("[mobile] listening on %s", plan.listener.Addr().String())
		go s.serveListener(plan.server, plan.listener, plan.extra, plan.configuredAddr, plan.dynamic, &serveWG, errCh, shutdown)
	}
	var rebindWG sync.WaitGroup
	if len(s.addrs) > 1 || s.cfg.AutoBindPrivateIPs {
		rebindWG.Add(1)
		go func() {
			defer rebindWG.Done()
			s.runExtraRebindLoop(ctx, stop, &serveWG)
		}()
	}
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			shutdown()
		case <-stop:
		}
	}()
	serveWG.Wait()
	shutdown()
	rebindWG.Wait()
	<-watchDone
	close(errCh)
	var firstErr error
	for err := range errCh {
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Server) serveListener(
	srv *http.Server,
	ln net.Listener,
	extra bool,
	configuredAddr string,
	dynamic bool,
	serveWG *sync.WaitGroup,
	errCh chan<- error,
	shutdown func(),
) {
	defer serveWG.Done()
	err := srv.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		if dynamic {
			if s.handleDynamicListenerFailure(configuredAddr, srv, ln) {
				// Serve 已退出但已建立的 keep-alive/SSE 连接仍挂在旧 server 上，必须立即回收。
				_ = srv.Close()
				log.Printf("[mobile] dynamic listener %s stopped: %v; will retry when available", configuredAddr, err)
			}
		} else if extra {
			if s.handleExtraListenerFailure(configuredAddr) {
				log.Printf("[mobile] extra listener %s stopped: %v; will retry when available", configuredAddr, err)
			}
		} else {
			if errCh != nil {
				errCh <- err
			}
			if shutdown != nil {
				shutdown()
			}
		}
	}
	s.stateMu.Lock()
	if s.servers != nil {
		delete(s.servers, srv)
	}
	s.stateMu.Unlock()
}

func (s *Server) handleExtraListenerFailure(configuredAddr string) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.stopping {
		return false
	}
	if configuredAddr != "" {
		delete(s.extraBound, configuredAddr)
		delete(s.lastExtraRebindErrors, configuredAddr)
	}
	return true
}

func (s *Server) runExtraRebindLoop(ctx context.Context, stop <-chan struct{}, serveWG *sync.WaitGroup) {
	interval := s.extraRebindInterval
	if interval <= 0 {
		interval = defaultExtraAddrRebindInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticker.C:
		}
		s.rebindExtraAddrs(serveWG)
		if s.cfg.AutoBindPrivateIPs {
			s.syncDynamicAddrs(serveWG)
		}
	}
}

func (s *Server) rebindExtraAddrs(serveWG *sync.WaitGroup) {
	addrs := s.addrs
	if len(addrs) <= 1 {
		return
	}
	allBound := true
	s.stateMu.Lock()
	if s.stopping {
		s.stateMu.Unlock()
		return
	}
	for _, addr := range addrs[1:] {
		if !s.extraBound[addr] {
			allBound = false
			break
		}
	}
	s.stateMu.Unlock()
	if allBound {
		return
	}
	for _, addr := range addrs[1:] {
		s.stateMu.Lock()
		if s.stopping {
			s.stateMu.Unlock()
			return
		}
		if s.extraBound[addr] {
			s.stateMu.Unlock()
			continue
		}
		s.stateMu.Unlock()
		ln, err := s.listen("tcp", addr)
		if err != nil {
			s.recordExtraRebindError(addr, err)
			continue
		}
		s.activateExtraListener(ln, addr, serveWG)
	}
}

func (s *Server) recordExtraRebindError(addr string, err error) {
	errText := err.Error()
	s.stateMu.Lock()
	if s.stopping {
		s.stateMu.Unlock()
		return
	}
	if s.lastExtraRebindErrors == nil {
		s.lastExtraRebindErrors = make(map[string]string)
	}
	previous, seen := s.lastExtraRebindErrors[addr]
	s.lastExtraRebindErrors[addr] = errText
	shouldLog := !errors.Is(err, syscall.EADDRNOTAVAIL) && (!seen || previous != errText)
	s.stateMu.Unlock()
	if shouldLog {
		log.Printf("[mobile] rebind extra addr %s failed: %v", addr, err)
	}
}

func (s *Server) activateExtraListener(ln net.Listener, addr string, serveWG *sync.WaitGroup) {
	s.stateMu.Lock()
	if s.stopping {
		s.stateMu.Unlock()
		_ = ln.Close()
		return
	}
	srv := s.newHTTPServer()
	if s.servers == nil {
		s.servers = make(map[*http.Server]struct{})
	}
	s.servers[srv] = struct{}{}
	if s.extraBound == nil {
		s.extraBound = make(map[string]bool)
	}
	s.extraBound[addr] = true
	delete(s.lastExtraRebindErrors, addr)
	serveWG.Add(1)
	s.stateMu.Unlock()
	log.Printf("[mobile] listening on newly available extra addr %s", addr)
	go s.serveListener(srv, ln, true, addr, false, serveWG, nil, nil)
}

func (s *Server) listPrivateIPs() ([]netip.Addr, error) {
	listFn := s.listPrivateIPsFn
	if listFn == nil {
		listFn = listActivePrivateIPv4
	}
	return listFn()
}

func (s *Server) staticDynamicAddrSetLocked() map[string]bool {
	staticAddrs := make(map[string]bool)
	for _, raw := range s.addrs {
		if key := canonicalAddrKey(raw); key != "" {
			staticAddrs[key] = true
		}
	}
	for _, binding := range s.listenerBindings {
		if binding.dynamic || binding.listener == nil {
			continue
		}
		if key := canonicalAddrKey(binding.listener.Addr().String()); key != "" {
			staticAddrs[key] = true
		}
	}
	return staticAddrs
}

func (s *Server) recordDynamicScanError(err error) {
	errText := err.Error()
	s.stateMu.Lock()
	if s.stopping || s.lastDynamicScanError == errText {
		s.stateMu.Unlock()
		return
	}
	s.lastDynamicScanError = errText
	s.stateMu.Unlock()
	log.Printf("[mobile] scan private IPv4 addrs failed: %v", err)
}

func (s *Server) syncDynamicAddrs(serveWG *sync.WaitGroup) {
	if !s.cfg.AutoBindPrivateIPs || serveWG == nil {
		return
	}
	s.stateMu.Lock()
	if s.stopping {
		s.stateMu.Unlock()
		return
	}
	port := s.dynamicPort
	staticAddrs := s.staticDynamicAddrSetLocked()
	s.stateMu.Unlock()
	if port == "" {
		return
	}
	ips, err := s.listPrivateIPs()
	if err != nil {
		s.recordDynamicScanError(err)
		return
	}
	s.stateMu.Lock()
	if s.stopping {
		s.stateMu.Unlock()
		return
	}
	s.lastDynamicScanError = ""
	desired := make(map[string]string, len(ips))
	for _, ip := range ips {
		ip = ip.Unmap()
		if !ip.IsValid() || !ip.Is4() {
			continue
		}
		addr := net.JoinHostPort(ip.String(), port)
		if key := canonicalAddrKey(addr); key != "" && staticAddrs[key] {
			continue
		}
		origin, _, originErr := dynamicOriginForAddr(addr)
		if originErr != nil {
			continue
		}
		desired[addr] = origin
	}
	var retireBindings []*dynamicBinding
	var retireServers []*http.Server
	changed := false
	for addr, binding := range s.dynamicBindings {
		if _, keep := desired[addr]; keep {
			continue
		}
		delete(s.dynamicBindings, addr)
		changed = true
		if binding == nil {
			continue
		}
		delete(s.dynamicOrigins, binding.origin)
		s.removeDynamicListenerBindingLocked(binding.listener)
		retireBindings = append(retireBindings, binding)
		if binding.server != nil {
			retireServers = append(retireServers, binding.server)
			serveWG.Add(1)
		}
	}
	if changed {
		s.refreshDynamicOriginsLocked()
	}
	addAddrs := make([]string, 0, len(desired))
	for addr := range desired {
		if _, exists := s.dynamicBindings[addr]; !exists {
			addAddrs = append(addAddrs, addr)
		}
	}
	sort.Strings(addAddrs)
	s.stateMu.Unlock()

	for _, binding := range retireBindings {
		if binding.listener != nil {
			_ = binding.listener.Close()
		}
	}
	for _, srv := range retireServers {
		go s.shutdownRetiredDynamicServer(srv, serveWG)
	}
	for _, addr := range addAddrs {
		s.stateMu.Lock()
		if s.stopping {
			s.stateMu.Unlock()
			return
		}
		if _, exists := s.dynamicBindings[addr]; exists {
			s.stateMu.Unlock()
			continue
		}
		s.stateMu.Unlock()
		ln, bindErr := s.listen("tcp", addr)
		if bindErr != nil {
			log.Printf("[mobile] bind private addr %s failed: %v", addr, bindErr)
			continue
		}
		origin, parsed, originErr := dynamicOriginForAddr(addr)
		if originErr != nil {
			_ = ln.Close()
			continue
		}
		s.stateMu.Lock()
		if s.stopping {
			s.stateMu.Unlock()
			_ = ln.Close()
			continue
		}
		if _, exists := s.dynamicBindings[addr]; exists {
			s.stateMu.Unlock()
			_ = ln.Close()
			continue
		}
		if s.dynamicBindings == nil {
			s.dynamicBindings = make(map[string]*dynamicBinding)
		}
		if s.dynamicOrigins == nil {
			s.dynamicOrigins = make(map[string]*url.URL)
		}
		srv := s.newHTTPServer()
		s.dynamicBindings[addr] = &dynamicBinding{
			addr: addr, origin: origin, listener: ln, server: srv,
		}
		s.dynamicOrigins[origin] = parsed
		s.listenerBindings = append(s.listenerBindings, listenerBinding{
			listener: ln, configuredAddr: addr, dynamic: true,
		})
		if s.servers == nil {
			s.servers = make(map[*http.Server]struct{})
		}
		s.servers[srv] = struct{}{}
		s.refreshDynamicOriginsLocked()
		serveWG.Add(1)
		s.stateMu.Unlock()
		log.Printf("[mobile] listening on newly available private addr %s", addr)
		go s.serveListener(srv, ln, false, addr, true, serveWG, nil, nil)
	}
}

func (s *Server) shutdownRetiredDynamicServer(srv *http.Server, serveWG *sync.WaitGroup) {
	defer serveWG.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), dynamicServerShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
	}
}

func (s *Server) handleDynamicListenerFailure(addr string, srv *http.Server, ln net.Listener) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	binding := s.dynamicBindings[addr]
	if binding == nil || binding.server != srv || binding.listener != ln {
		return false
	}
	delete(s.dynamicBindings, addr)
	delete(s.dynamicOrigins, binding.origin)
	s.removeDynamicListenerBindingLocked(ln)
	s.refreshDynamicOriginsLocked()
	return true
}

func (s *Server) removeDynamicListenerBindingLocked(ln net.Listener) {
	if ln == nil || len(s.listenerBindings) == 0 {
		return
	}
	filtered := make([]listenerBinding, 0, len(s.listenerBindings))
	for _, binding := range s.listenerBindings {
		if binding.dynamic && binding.listener == ln {
			continue
		}
		filtered = append(filtered, binding)
	}
	s.listenerBindings = filtered
}

func (s *Server) refreshDynamicOriginsLocked() {
	if s.manager == nil {
		return
	}
	if len(s.dynamicOrigins) == 0 {
		s.manager.SetDynamicOrigins(nil)
		return
	}
	origins := make([]string, 0, len(s.dynamicOrigins))
	for origin := range s.dynamicOrigins {
		origins = append(origins, origin)
	}
	sort.Strings(origins)
	s.manager.SetDynamicOrigins(origins)
}

func listenerPort(ln net.Listener) (string, error) {
	if ln == nil {
		return "", fmt.Errorf("listener is nil")
	}
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
		return strconv.Itoa(tcpAddr.Port), nil
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil || port == "" {
		return "", fmt.Errorf("listener %q has no valid port", ln.Addr().String())
	}
	return port, nil
}

func canonicalAddrKey(raw string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	host = strings.Trim(host, "[]")
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		host = ip.Unmap().String()
	} else {
		host = strings.ToLower(host)
	}
	return net.JoinHostPort(host, port)
}

func dynamicOriginForAddr(addr string) (string, *url.URL, error) {
	canonical := canonicalOriginString(&url.URL{Scheme: "http", Host: addr})
	parsed, err := url.Parse(canonical)
	if err != nil || parsed.Host == "" {
		return "", nil, fmt.Errorf("invalid dynamic origin for %q", addr)
	}
	return canonical, parsed, nil
}

func (s *Server) newHTTPServer() *http.Server {
	return &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: mobileReadHeaderTimeout,
		IdleTimeout:       mobileIdleTimeout,
	}
}

// Close 关闭活跃 SSE 并解除吊销监听。
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	if s.hub != nil {
		s.hub.closeAll()
	}
	if s.onRevokeCancel != nil {
		s.onRevokeCancel()
		s.onRevokeCancel = nil
	}
	s.stateMu.Lock()
	s.stopping = true
	var dynamicServers []*http.Server
	var dynamicListeners []net.Listener
	for addr, binding := range s.dynamicBindings {
		if binding == nil {
			delete(s.dynamicBindings, addr)
			continue
		}
		delete(s.dynamicBindings, addr)
		delete(s.dynamicOrigins, binding.origin)
		if binding.server != nil {
			dynamicServers = append(dynamicServers, binding.server)
		} else if binding.listener != nil {
			dynamicListeners = append(dynamicListeners, binding.listener)
		}
	}
	s.dynamicBindings = nil
	s.dynamicOrigins = nil
	if len(s.listenerBindings) > 0 {
		filtered := make([]listenerBinding, 0, len(s.listenerBindings))
		for _, binding := range s.listenerBindings {
			if binding.dynamic {
				continue
			}
			filtered = append(filtered, binding)
		}
		s.listenerBindings = filtered
	}
	s.stateMu.Unlock()
	if s.manager != nil {
		s.manager.SetDynamicOrigins(nil)
	}
	for _, ln := range dynamicListeners {
		_ = ln.Close()
	}
	if len(dynamicServers) > 0 {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var wg sync.WaitGroup
		for _, srv := range dynamicServers {
			wg.Add(1)
			go func(srv *http.Server) {
				defer wg.Done()
				if err := srv.Shutdown(shutdownCtx); err != nil {
					_ = srv.Close()
				}
			}(srv)
		}
		wg.Wait()
		cancel()
	}
	return nil
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /mobile/v1/pair", s.handlePair)
	mux.HandleFunc("GET /mobile/v1/session", s.handleSession)
	mux.HandleFunc("DELETE /mobile/v1/session", s.handleDeleteSession)
	mux.HandleFunc("GET /mobile/v1/inbox", s.handleInbox)
	mux.HandleFunc("GET /mobile/v1/inbox/events", s.handleInboxEvents)
	mux.HandleFunc("GET /mobile/v1/sessions/{kind}/{id}", s.handleSessionSnapshot)
	mux.HandleFunc("GET /mobile/v1/sessions/{kind}/{id}/events", s.handleSessionEvents)
	mux.HandleFunc("POST /mobile/v1/sessions/{kind}/{id}/messages", s.handleSessionMessage)
	mux.HandleFunc("POST /mobile/v1/sessions/{kind}/{id}/interrupt", s.handleSessionInterrupt)
	mux.HandleFunc("POST /mobile/v1/sessions/{kind}/{id}/interactions/{interactionId}", s.handleSessionInteraction)
	mux.HandleFunc("GET /mobile/v1/agy/workspaces", s.handleAgyWorkspaces)
	mux.HandleFunc("POST /mobile/v1/agy/sessions", s.handleAgyCreateSession)
	mux.HandleFunc("GET /mobile/v1/sessions/agy/{id}/config", s.handleAgySessionConfig)
	mux.HandleFunc("PATCH /mobile/v1/sessions/agy/{id}/config", s.handleAgyUpdateSessionConfig)
	mux.HandleFunc("GET /mobile/v1/runs", s.handleRuns)
	mux.HandleFunc("GET /mobile/v1/runs/{runId}/diff", s.handleRunDiff)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.applySecurityHeaders(w, r)
		requestPath := r.URL.Path
		if requestPath == "/api" || strings.HasPrefix(requestPath, "/api/") {
			writeAPIError(w, http.StatusNotFound, "session_not_found", "接口不存在")
			return
		}
		if s.isStaticUIPath(requestPath) {
			if err := s.validateRequestBoundary(r); err != nil {
				writeError(w, err)
				return
			}
			s.handleStaticUI(w, r)
			return
		}
		if !strings.HasPrefix(requestPath, "/mobile/v1/") {
			writeAPIError(w, http.StatusNotFound, "session_not_found", "接口不存在")
			return
		}
		if err := s.validateRequestBoundary(r); err != nil {
			writeError(w, err)
			return
		}
		mux.ServeHTTP(&mobileErrorWriter{ResponseWriter: w, path: r.URL.Path}, r)
	})
}

type mobileErrorWriter struct {
	http.ResponseWriter
	path          string
	headerWritten bool
	intercepted   bool
}

func (w *mobileErrorWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *mobileErrorWriter) WriteHeader(status int) {
	if w.headerWritten {
		return
	}
	w.headerWritten = true
	if (status == http.StatusNotFound || status == http.StatusMethodNotAllowed) &&
		!strings.Contains(w.Header().Get("Content-Type"), "application/json") {
		w.intercepted = true
		w.Header().Set("Content-Type", "application/json")
		w.ResponseWriter.WriteHeader(status)
		code := "session_not_found"
		message := "接口不存在"
		if status == http.StatusMethodNotAllowed {
			code = "invalid_request"
			message = "请求方法不允许"
		}
		_ = json.NewEncoder(w.ResponseWriter).Encode(map[string]any{
			"error": map[string]any{"code": code, "message": message, "retryable": false},
		})
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *mobileErrorWriter) Write(payload []byte) (int, error) {
	if !w.headerWritten {
		w.WriteHeader(http.StatusOK)
	}
	if w.intercepted {
		return len(payload), nil
	}
	return w.ResponseWriter.Write(payload)
}

func (s *Server) applySecurityHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
}

func (s *Server) validateRequestBoundary(r *http.Request) error {
	if hasQueryToken(r.URL.Query()) {
		return newAPIError(http.StatusBadRequest, "invalid_request", "禁止在 URL 查询参数中携带 Token")
	}
	matchedOrigin := s.matchedOriginForHost(r)
	if matchedOrigin == nil {
		return newAPIError(http.StatusForbidden, "origin_forbidden", "Host 与公网 Origin 不匹配")
	}
	if err := validateForwardedHeaders(r, matchedOrigin); err != nil {
		return err
	}
	origins := r.Header.Values("Origin")
	if len(origins) > 1 {
		return newAPIError(http.StatusForbidden, "origin_forbidden", "Origin 头非法")
	}
	if len(origins) == 1 {
		origin := strings.TrimSpace(origins[0])
		if !strings.EqualFold(normalizeOriginHeaderValue(origin), canonicalOriginString(matchedOrigin)) {
			return newAPIError(http.StatusForbidden, "origin_forbidden", "Origin 与公网 Origin 不匹配")
		}
	}
	return nil
}

func (s *Server) matchedOriginForHost(r *http.Request) *url.URL {
	host := strings.TrimSpace(r.Host)
	for _, origin := range s.allowedOrigins {
		if originMatchesHost(origin, host) {
			return origin
		}
	}
	s.stateMu.Lock()
	dynamicOrigins := make([]*url.URL, 0, len(s.dynamicOrigins))
	for _, origin := range s.dynamicOrigins {
		if origin != nil {
			dynamicOrigins = append(dynamicOrigins, origin)
		}
	}
	s.stateMu.Unlock()
	for _, origin := range dynamicOrigins {
		if originMatchesHost(origin, host) {
			return origin
		}
	}
	return nil
}

func originMatchesHost(origin *url.URL, host string) bool {
	if origin == nil {
		return false
	}
	scheme := strings.ToLower(origin.Scheme)
	return strings.EqualFold(stripDefaultPort(host, scheme), stripDefaultPort(origin.Host, scheme))
}

func stripDefaultPort(host, scheme string) string {
	host = strings.TrimSpace(host)
	defaultPort := ""
	switch strings.ToLower(scheme) {
	case "https":
		defaultPort = "443"
	case "http":
		defaultPort = "80"
	}
	if defaultPort == "" {
		return host
	}
	return strings.TrimSuffix(host, ":"+defaultPort)
}

func canonicalOriginString(origin *url.URL) string {
	if origin == nil {
		return ""
	}
	scheme := strings.ToLower(origin.Scheme)
	return scheme + "://" + stripDefaultPort(origin.Host, scheme)
}

func normalizeOriginHeaderValue(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || parsed.User != nil ||
		parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return value
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return value
	}
	return canonicalOriginString(parsed)
}

func hasQueryToken(values url.Values) bool {
	for key := range values {
		lower := strings.ToLower(strings.TrimSpace(key))
		if strings.Contains(lower, "token") || strings.Contains(lower, "secret") ||
			strings.Contains(lower, "auth") || lower == "key" {
			return true
		}
	}
	return false
}

func validateForwardedHeaders(r *http.Request, origin *url.URL) error {
	if value := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); value != "" &&
		!strings.EqualFold(stripDefaultPort(value, origin.Scheme), stripDefaultPort(origin.Host, origin.Scheme)) {
		return newAPIError(http.StatusForbidden, "origin_forbidden", "转发 Host 头与公网 Origin 不匹配")
	}
	if value := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); value != "" &&
		!strings.EqualFold(value, origin.Scheme) {
		return newAPIError(http.StatusForbidden, "origin_forbidden", "转发协议头与公网 Origin 不匹配")
	}
	if value := strings.TrimSpace(r.Header.Get("X-Forwarded-Port")); value != "" {
		expected := origin.Port()
		if expected == "" {
			if origin.Scheme == "https" {
				expected = "443"
			} else {
				expected = "80"
			}
		}
		if value != expected {
			return newAPIError(http.StatusForbidden, "origin_forbidden", "转发端口头与公网 Origin 不匹配")
		}
	}
	return nil
}

func (s *Server) hasExpectedOrigin(r *http.Request) bool {
	matchedOrigin := s.matchedOriginForHost(r)
	if matchedOrigin == nil {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	return origin != "" && strings.EqualFold(normalizeOriginHeaderValue(origin), canonicalOriginString(matchedOrigin))
}

func (s *Server) nextRESTContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), mobileRESTTimeout)
}

func (s *Server) nextMessageContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), mobileMessageTimeout)
}

func decodeJSONRequest(w http.ResponseWriter, r *http.Request, target any, maxBytes int64) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "请求 JSON 无效")
		return false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "请求只能包含一个 JSON 值")
		return false
	}
	return true
}

func mapControlError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, messaging.ErrControlInvalidRequest):
		return newAPIError(http.StatusBadRequest, "invalid_request", "请求参数无效")
	case errors.Is(err, messaging.ErrControlSessionNotFound):
		return newAPIError(http.StatusNotFound, "session_not_found", "会话不存在")
	case errors.Is(err, messaging.ErrControlRunNotFound):
		return newAPIError(http.StatusNotFound, "run_not_found", "任务记录不存在")
	case errors.Is(err, messaging.ErrTurnChanged):
		return newAPIError(http.StatusConflict, "turn_changed", "活动 turn 已变化")
	case errors.Is(err, messaging.ErrInteractionResolved):
		return newAPIError(http.StatusConflict, "interaction_resolved", "交互已解决或已过期")
	case errors.Is(err, messaging.ErrInteractionSubmitFailed):
		return newAPIError(http.StatusServiceUnavailable, "daemon_unavailable", "Codex 交互提交失败")
	case errors.Is(err, messaging.ErrConversationBusy):
		return newAPIError(http.StatusConflict, "conversation_busy", "会话当前忙碌")
	case errors.Is(err, messaging.ErrDeliveryUnknown):
		return newAPIError(http.StatusConflict, "delivery_unknown", "消息交付结果未知")
	case errors.Is(err, messaging.ErrRuntimeNotControllable):
		return newAPIError(http.StatusConflict, "conversation_busy", "当前运行时不可控")
	case errors.Is(err, messaging.ErrControlWorkspaceForbidden):
		return newAPIError(http.StatusForbidden, "workspace_forbidden", "工作空间未授权")
	case errors.Is(err, messaging.ErrControlSidecarUnavailable):
		return newAPIError(http.StatusServiceUnavailable, "sidecar_unavailable", "Antigravity sidecar 不可用")
	case errors.Is(err, messaging.ErrControlDaemonUnavailable):
		return newAPIError(http.StatusServiceUnavailable, "daemon_unavailable", "Codex daemon 不可用")
	case errors.Is(err, messaging.ErrControlAgyUnavailable):
		return newAPIError(http.StatusServiceUnavailable, "agy_unavailable", "Agy 不可用")
	case errors.Is(err, messaging.ErrControlAIRunsUnavailable):
		return newAPIError(http.StatusServiceUnavailable, "ai_runs_unavailable", "AI Runs 不可用")
	case errors.Is(err, messaging.ErrControlRuntimeDraining):
		return newAPIError(http.StatusServiceUnavailable, "runtime_draining", "服务正在排空")
	case errors.Is(err, airuns.ErrRunNotFound):
		return newAPIError(http.StatusNotFound, "run_not_found", "任务记录不存在")
	case errors.Is(err, airuns.ErrWorkspaceForbidden):
		return newAPIError(http.StatusForbidden, "workspace_forbidden", "工作空间未授权")
	case errors.Is(err, airuns.ErrUnavailable), errors.Is(err, airuns.ErrUnsafeMetadata), errors.Is(err, airuns.ErrUnsafeInstall):
		return newAPIError(http.StatusServiceUnavailable, "ai_runs_unavailable", "AI Runs 不可用")
	default:
		return newAPIError(http.StatusServiceUnavailable, "runtime_draining", "服务暂不可用")
	}
}
