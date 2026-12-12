package goja

import (
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/gorilla/websocket"
	"gopkg.d7z.net/gitea-pages/internal/httpserver"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

const maxWebSocketMessageBytes = 1 << 20

type webSocketState struct {
	service   *instance
	scope     *executionScope
	conn      atomic.Pointer[websocket.Conn]
	writeMu   sync.Mutex
	done      chan struct{}
	doneOnce  sync.Once
	listeners map[string][]goja.Callable
	handlers  map[string]goja.Callable
}

func (s *instance) installWebSocket(vm *goja.Runtime) error {
	return vm.Set("upgradeWebSocket", func(args ...goja.Value) (*goja.Object, error) {
		scope := s.scopes.current
		if scope == nil || scope.req == nil || scope.Err() != nil || scope.upgraded || scope.writer.IsWritten() {
			panic(argumentError(vm, "upgrade requires a live incoming request"))
		}
		if len(args) > 0 && !isNilish(args[0]) {
			state, ok := hostState[webRequestState](vm, args[0], internalRequestKey)
			if !ok || state.incoming != scope.req {
				panic(argumentError(vm, "request does not belong to this upgrade"))
			}
		}
		scope.upgraded = true
		socket := &webSocketState{
			service: s, scope: scope, done: make(chan struct{}),
			listeners: make(map[string][]goja.Callable), handlers: make(map[string]goja.Callable),
		}
		scope.closers.AddCloser(func() error {
			socket.closeConn(websocket.CloseServiceRestart)
			socket.finish()
			return nil
		})
		response := s.newResponseObject(vm, &webResponseState{
			owner: scope, status: http.StatusSwitchingProtocols, headers: make(http.Header),
			send: socket.serve,
		})
		out := vm.NewObject()
		_ = out.Set("socket", newWebSocketObject(vm, socket))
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
		select {
		case <-state.done:
			return 3
		default:
		}
		if state.conn.Load() == nil {
			return 0
		}
		return 1
	}), goja.Undefined(), goja.FLAG_FALSE, goja.FLAG_TRUE)
	_ = obj.Set("addEventListener", func(name string, listener goja.Value) {
		fn := requireCallback(vm, "websocket listener", listener)
		state.listeners[name] = append(state.listeners[name], fn)
	})
	_ = obj.Set("send", func(data goja.Value) *goja.Promise {
		conn, ok := state.currentConn()
		if !ok {
			return rejectedPromise(vm, invalidArgument("websocket is not open"))
		}
		messageType := websocket.TextMessage
		b := state.service.host.Resources.Buffer()
		payload, err := bodyBytesFromValue(vm, data, b, maxWebSocketMessageBytes)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		if _, ok := data.(goja.String); !ok {
			messageType = websocket.BinaryMessage
		}
		return asyncVoidPromise(vm, state.service, b, func() error {
			state.writeMu.Lock()
			_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
			err := conn.WriteMessage(messageType, payload)
			state.writeMu.Unlock()
			if err != nil && state.scope.Err() == nil {
				state.closeConn(websocket.CloseInternalServerErr)
				state.finish()
			}
			return err
		})
	})
	_ = obj.Set("close", func(code ...int) {
		closeCode := websocket.CloseNormalClosure
		if len(code) > 0 {
			closeCode = code[0]
		}
		switch closeCode {
		case websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseProtocolError,
			websocket.CloseUnsupportedData, websocket.CloseInvalidFramePayloadData, websocket.ClosePolicyViolation,
			websocket.CloseMessageTooBig, websocket.CloseInternalServerErr, websocket.CloseServiceRestart,
			websocket.CloseTryAgainLater, 1014:
		default:
			if closeCode < 3000 || closeCode > 4999 {
				panic(argumentError(vm, "invalid websocket close code"))
			}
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

func (s *webSocketState) serve(_ http.Header) error {
	writer, request := s.scope.writer, s.scope.req
	select {
	case <-s.done:
		return errors.New("websocket closed before upgrade")
	default:
	}
	// Both loops must be admitted before the HTTP connection is hijacked.
	if err := s.service.host.Resources.StartTasks(2, true); err != nil {
		return err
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
	conn, err := upgrader.Upgrade(writer, request, writer.Header().Clone())
	if err != nil {
		s.service.host.Resources.FinishTasks(2, true)
		if rejected {
			return nil
		}
		return err
	}
	defer conn.Close()
	conn.SetReadLimit(maxWebSocketMessageBytes)
	s.conn.Store(conn)
	go s.pingLoop()
	go s.readLoop()
	<-s.done
	s.dispatch("close", nil)
	return nil
}

func (s *webSocketState) pingLoop() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	defer s.service.host.Resources.FinishTasks(1, true)
	for {
		select {
		case <-s.scope.Done():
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
				s.dispatch("error", err.Error())
				s.closeConn(websocket.CloseInternalServerErr)
				s.finish()
				return
			}
		}
	}
}

func (s *webSocketState) readLoop() {
	defer s.service.host.Resources.FinishTasks(1, true)
	defer s.finish()
	s.dispatch("open", nil)
	for {
		conn, ok := s.currentConn()
		if !ok {
			return
		}
		messageType, reader, err := conn.NextReader()
		if err != nil {
			return
		}
		budget := s.service.host.Resources.Buffer()
		payload, err := budget.ReadAll(reader, -1, maxWebSocketMessageBytes)
		if err != nil {
			budget.Release()
			switch {
			case errors.Is(err, script.ErrLimit), errors.Is(err, websocket.ErrReadLimit):
				s.closeConn(websocket.CloseMessageTooBig)
			case errors.Is(err, script.ErrBusy):
				s.closeConn(websocket.CloseTryAgainLater)
			default:
				s.closeConn(websocket.CloseInternalServerErr)
			}
			return
		}
		switch messageType {
		case websocket.TextMessage:
			s.dispatch("message", string(payload))
		case websocket.BinaryMessage:
			s.dispatch("message", payload)
		}
		budget.Release()
	}
}

func (s *webSocketState) currentConn() (*websocket.Conn, bool) {
	select {
	case <-s.done:
		return nil, false
	default:
		conn := s.conn.Load()
		return conn, conn != nil
	}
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

func (s *webSocketState) dispatch(name string, payload any) {
	// A busy VM must apply backpressure to the reader. A callback can still
	// await I/O or a subsequent message without blocking the next read.
	delivered := make(chan struct{})
	if !s.service.loop.RunOnLoop(func(vm *goja.Runtime) {
		defer close(delivered)
		if s.service.host.Resources.Closing() || s.scope.Err() != nil {
			return
		}
		s.service.run(s.scope, func() {
			event := vm.NewObject()
			switch name {
			case "message":
				if data, ok := payload.([]byte); ok {
					payload = uint8ArrayValue(vm, data)
				}
				_ = event.Set("data", payload)
			case "error":
				_ = event.Set("error", payload)
			}
			for _, fn := range s.listeners[name] {
				s.scope.invokeCallback(vm, "websocket "+name, fn, goja.Undefined(), event)
			}
			if handler := s.handlers[name]; handler != nil {
				s.scope.invokeCallback(vm, "websocket "+name, handler, goja.Undefined(), event)
			}
		})
	}) {
		return
	}
	select {
	case <-delivered:
	case <-s.scope.Done():
	}
}
