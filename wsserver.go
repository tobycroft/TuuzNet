package TuuzNet

import (
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// MaxWebSocketMessageSize 是单条消息上限。gorilla 默认 read limit 为 0（无限制），
	// 一条超大消息就会被完整读进堆内存，足以打爆进程。
	MaxWebSocketMessageSize = 1 << 20 // 1 MiB
	// MaxWebSocketConnections 限制同时在线连接数，避免 fd / goroutine 无限增长。
	MaxWebSocketConnections = 10000

	wsPongWait   = 60 * time.Second
	wsPingPeriod = 30 * time.Second
	wsWriteWait  = 10 * time.Second
)

type WsData struct {
	Conn    *websocket.Conn
	Type    int
	Message []byte
	Status  bool
}

var WsServer_ReadChannel = make(chan WsData, 1024)
var WsServer_WriteChannel = make(chan WsData, 1024)

var WsConns sync.Map
var wsLock sync.Map

var wsConnCount int64
var sendOnce sync.Once

// CheckOrigin 是 WebSocket 握手时的来源校验钩子。
// 默认只允许同源；Origin 缺失的非浏览器客户端放行。
// 需要放行跨站来源时，由下游在启动时覆盖这个变量。
// 旧实现无条件 return true，会让站点暴露在跨站 WebSocket 劫持下。
var CheckOrigin = func(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func acquireWSConnection() bool {
	for {
		cur := atomic.LoadInt64(&wsConnCount)
		if cur >= MaxWebSocketConnections {
			return false
		}
		if atomic.CompareAndSwapInt64(&wsConnCount, cur, cur+1) {
			return true
		}
	}
}

type WsServer struct {
	WsConfig *WsConfig
	url      string
	err      error
	Conn     *websocket.Conn

	closeCh chan struct{}
	once    sync.Once
}

type WsConfig struct {
	PingReplyDelayInMs uint
	PongReplyDelayInMs uint
	Compress           bool
}

func (ws *WsServer) NewServer(w http.ResponseWriter, r *http.Request, responseHeader http.Header) {
	if ws.WsConfig == nil {
		ws.WsConfig = &WsConfig{PingReplyDelayInMs: 10}
	}

	if !acquireWSConnection() {
		http.Error(w, "too many websocket connections", http.StatusServiceUnavailable)
		return
	}
	defer atomic.AddInt64(&wsConnCount, -1)

	upd := websocket.Upgrader{
		EnableCompression: ws.WsConfig.Compress,
		CheckOrigin: func(r *http.Request) bool {
			if CheckOrigin == nil {
				return false
			}
			return CheckOrigin(r)
		},
	}

	ws.Conn, ws.err = upd.Upgrade(w, r, responseHeader)
	if ws.err != nil {
		return
	}

	ws.closeCh = make(chan struct{})
	addr := ws.Conn.RemoteAddr().String()
	WsConns.Store(addr, ws.Conn)
	wsLock.Store(addr, &sync.Mutex{})
	defer func() {
		ws.once.Do(func() { close(ws.closeCh) })
		WsConns.Delete(addr)
		wsLock.Delete(addr)
		_ = ws.Conn.Close()
	}()

	// 限制单帧大小 + 读超时；PongHandler 在收到 pong 后续期。
	ws.Conn.SetReadLimit(MaxWebSocketMessageSize)
	_ = ws.Conn.SetReadDeadline(time.Now().Add(wsPongWait))
	ws.Conn.SetPongHandler(func(string) error {
		return ws.Conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	startSender()
	go ws.keepAlive(addr)

	for {
		typ, message, err := ws.Conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				log.Println("server-read-error:", err)
			}
			return
		}

		switch typ {
		case websocket.TextMessage, websocket.BinaryMessage:
			select {
			case WsServer_ReadChannel <- WsData{Conn: ws.Conn, Message: message, Type: typ, Status: true}:
			default:
				log.Println("ws-read-buffer-full, dropped message from", addr)
			}

		case websocket.PingMessage:
			writeControl(addr, websocket.PongMessage, []byte("pong"))

		case websocket.PongMessage:
			// PongHandler 已续期读超时。旧实现收到 pong 又发 ping，
			// 客户端回 pong 再触发 ping，形成无限控制帧风暴。

		case websocket.CloseMessage:
			return
		}
	}
}

func (ws *WsServer) keepAlive(addr string) {
	ticker := time.NewTicker(wsPingPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			writeControl(addr, websocket.PingMessage, []byte("ping"))
		case <-ws.closeCh:
			return
		}
	}
}

func writeControl(addr string, typ int, message []byte) {
	connI, ok := WsConns.Load(addr)
	if !ok {
		return
	}
	lockI, ok := wsLock.Load(addr)
	if !ok {
		return
	}
	lock := lockI.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	_ = connI.(*websocket.Conn).WriteControl(typ, message, time.Now().Add(wsWriteWait))
}

// startSender 只启动一个全局写协程。
// 旧实现每条连接都 go 一个 send_data，所有协程从同一个 WsServer_WriteChannel 抢消息，
// 结果消息会被写到别的连接上；同时多个协程并发写同一个 Conn 违反 gorilla 的约定。
func startSender() {
	sendOnce.Do(func() { go sendLoop() })
}

func sendLoop() {
	for c := range WsServer_WriteChannel {
		if c.Conn == nil {
			continue
		}
		addr := c.Conn.RemoteAddr().String()
		lockI, ok := wsLock.Load(addr)
		if !ok {
			continue
		}
		lock := lockI.(*sync.Mutex)
		lock.Lock()
		err := c.Conn.WriteMessage(c.Type, c.Message)
		lock.Unlock()
		if err != nil {
			WsConns.Delete(addr)
			wsLock.Delete(addr)
			log.Println("server-send-error:", err)
		}
	}
}
