package goja

import (
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
	"github.com/gorilla/websocket"
	"gopkg.d7z.net/gitea-pages/internal/httpserver"
)

var errSocketUnavailable = errors.New("websocket is unavailable: response already committed")

type webSocketState struct {
	loop      *eventloop.EventLoop
	runtime   *runtimeState
	ctx       *requestScope
	conn      *websocket.Conn
	connMu    sync.RWMutex
	writeMu   sync.Mutex
	done      chan struct{}
	doneOnce  sync.Once
	activated atomic.Bool
	listeners map[string][]goja.Callable
	handlers  map[string]goja.Callable
}

func installWebSocket(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState) error {
	return vm.Set("upgradeWebSocket", func(args ...goja.Value) (*goja.Object, error) {
		scope := runtime.current
		if scope == nil || scope.req == nil || scope.Err() != nil || scope.upgraded {
			return nil, errors.New("upgrade requires a live incoming request")
		}
		if len(args) > 0 && !isNilish(args[0]) {
			state, ok := hostState[webRequestState](vm, args[0], internalRequestKey)
			if !ok || state.incoming != scope.req {
				return nil, errors.New("request does not belong to this upgrade")
			}
		}
		scope.upgraded = true
		s := &webSocketState{
			loop: loop, runtime: runtime, ctx: scope, done: make(chan struct{}),
			listeners: make(map[string][]goja.Callable), handlers: make(map[string]goja.Callable),
		}
		scope.closers.AddCloser(func() error {
			s.closeConn(websocket.CloseServiceRestart)
			s.finish()
			return nil
		})
		response := newResponseObject(vm, loop, runtime, &webResponseState{
			owner: scope, status: http.StatusSwitchingProtocols, headers: make(http.Header),
			upgrade: s.serve,
		})
		out := vm.NewObject()
		_ = out.Set("socket", newWebSocketObject(vm, s))
		_ = out.Set("response", response)
		return out, nil
	})
}

func newWebSocketObject(vm *goja.Runtime, state *webSocketState) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("CONNECTING", 0)
	_ = obj.Set("OPEN", 1)
	_ = obj.Set("CLOSING", 2)
	_ = obj.Set("CLOSED", 3)
	_ = obj.DefineAccessorProperty("readyState", vm.ToValue(func() int {
		state.connMu.RLock()
		defer state.connMu.RUnlock()
		select {
		case <-state.done:
			return 3
		default:
		}
		if state.conn == nil {
			return 0
		}
		return 1
	}), goja.Undefined(), goja.FLAG_FALSE, goja.FLAG_TRUE)
	_ = obj.Set("addEventListener", func(name string, fn goja.Callable) {
		state.listeners[name] = append(state.listeners[name], fn)
	})
	_ = obj.Set("send", func(data goja.Value) *goja.Promise {
		if state.unavailable() {
			return rejectedPromise(vm, errSocketUnavailable)
		}
		messageType := websocket.TextMessage
		payload, err := bodyBytesFromValue(vm, data)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		if isNilish(data) {
			messageType = websocket.BinaryMessage
		} else if _, ok := data.Export().(string); !ok {
			messageType = websocket.BinaryMessage
		}
		return asyncVoidPromise(vm, state.loop, state.runtime, func() error {
			conn, ok := state.currentConn()
			if !ok {
				return errors.New("websocket is not open")
			}
			if len(payload) > 1<<20 {
				return errors.New("websocket message exceeds limit")
			}
			state.writeMu.Lock()
			_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
			err := conn.WriteMessage(messageType, payload)
			state.writeMu.Unlock()
			return err
		})
	})
	_ = obj.Set("close", func(code ...int) {
		closeCode := websocket.CloseNormalClosure
		if len(code) > 0 {
			closeCode = code[0]
		}
		state.closeConn(closeCode)
		state.finish()
	})
	for _, name := range []string{"open", "message", "error", "close"} {
		_ = obj.DefineAccessorProperty("on"+name, vm.ToValue(func() goja.Value {
			if handler := state.handlers[name]; handler != nil {
				return vm.ToValue(handler)
			}
			return goja.Null()
		}), vm.ToValue(func(value goja.Value) {
			state.handlers[name], _ = goja.AssertFunction(value)
		}), goja.FLAG_FALSE, goja.FLAG_TRUE)
	}
	return obj
}

func (s *webSocketState) start() {
	if s.runtime.startTask() {
		go s.pingLoop()
	}
	if s.runtime.startTask() {
		go s.readLoop()
	} else {
		s.finish()
		return
	}
	s.dispatch("open", nil)
}

func (s *webSocketState) unavailable() bool {
	return s.ctx.writer.IsWritten() && !s.activated.Load()
}

func (s *webSocketState) serve() error {
	writer, request := s.ctx.writer, s.ctx.req
	if s.unavailable() {
		return errSocketUnavailable
	}
	rejected := false
	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true },
		Error: func(w http.ResponseWriter, r *http.Request, status int, _ error) {
			rejected = true
			w.Header().Set("Sec-WebSocket-Version", "13")
			if status == http.StatusMethodNotAllowed {
				w.Header().Set("Allow", http.MethodGet)
			}
			httpserver.Error(w, r, http.StatusText(status), status)
		},
	}
	s.activated.Store(true)
	conn, err := upgrader.Upgrade(writer, request, writer.Header().Clone())
	if err != nil {
		s.activated.Store(false)
		if rejected {
			return nil
		}
		return err
	}
	s.connMu.Lock()
	conn.SetReadLimit(1 << 20)
	s.conn = conn
	s.connMu.Unlock()
	s.ctx.closers.AddCloser(conn.Close)
	s.start()
	<-s.done
	return nil
}

func (s *webSocketState) pingLoop() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	defer s.runtime.finishTask()
	for {
		select {
		case <-s.ctx.Done():
			s.closeConn(websocket.CloseServiceRestart)
			s.finish()
			return
		case <-s.done:
			return
		case <-ticker.C:
			conn, ok := s.currentConn()
			if !ok {
				return
			}
			if err := conn.WriteControl(websocket.PingMessage, []byte{}, time.Now().Add(5*time.Second)); err != nil {
				slog.Debug("websocket ping failed", "error", err)
				s.dispatch("error", map[string]any{"error": err.Error()})
				s.closeConn(websocket.CloseAbnormalClosure)
				s.finish()
				return
			}
		}
	}
}

func (s *webSocketState) readLoop() {
	defer s.runtime.finishTask()
	defer s.finish()
	for {
		conn, ok := s.currentConn()
		if !ok {
			return
		}
		messageType, payload, err := conn.ReadMessage()
		if err != nil {
			s.dispatch("close", nil)
			return
		}
		switch messageType {
		case websocket.TextMessage:
			s.dispatch("message", map[string]any{"data": string(payload)})
		case websocket.BinaryMessage:
			s.dispatch("message", map[string]any{"data": append([]byte(nil), payload...)})
		}
	}
}

func (s *webSocketState) currentConn() (*websocket.Conn, bool) {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	return s.conn, s.conn != nil
}

func (s *webSocketState) finish() {
	s.doneOnce.Do(func() {
		close(s.done)
	})
}

func (s *webSocketState) closeConn(code int) {
	conn, ok := s.currentConn()
	if !ok {
		return
	}
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(5*time.Second))
	_ = conn.Close()
}

func (s *webSocketState) dispatch(name string, payload map[string]any) {
	s.runtime.runOnLoop(s.loop, func(vm *goja.Runtime) {
		previous := s.runtime.current
		s.runtime.current = s.ctx
		defer func() { s.runtime.current = previous }()
		event := vm.NewObject()
		for key, value := range payload {
			_ = event.Set(key, value)
		}
		for _, fn := range s.listeners[name] {
			_, _ = fn(goja.Undefined(), event)
		}
		if handler := s.handlers[name]; handler != nil {
			_, _ = handler(goja.Undefined(), event)
		}
	})
}
