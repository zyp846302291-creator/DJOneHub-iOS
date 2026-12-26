// WebSocket 信令 Hub（App SignalingClient 兼容）
//
// 复刻 Mac 代理 proxy/signaling.go 的核心协议：
//   - 30 秒协议层 ping（readDeadline 60 秒）
//   - call_state 推送（2 秒轮询拨号状态）
//   - call_start/call_end 消息（App 拨号入口）
//   - sms_received 推送（新短信事件）
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/iniwex5/vohive/internal/modem"
)

type SignalMessage struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type CallStatePush struct {
	Active   *CallInfo   `json:"active,omitempty"`
	Hold     *CallInfo   `json:"hold,omitempty"`
	History  []CallInfo  `json:"history"`
	Audio    *AudioState `json:"audio"`
	Module   *ModuleInfo `json:"module"`
	HasCall  bool        `json:"has_call"`
	ServerMs int64       `json:"server_ms"`
}

type AudioState struct {
	Running bool `json:"running"`
}

type ModuleInfo struct {
	Operator    string `json:"operator"`
	SignalDBM   int    `json:"signal_dbm"`
	NetworkMode string `json:"network_mode"`
	SimInserted bool   `json:"sim_inserted"`
}

type CallInfo struct {
	ID        string `json:"id"`
	Number    string `json:"number"`
	State     string `json:"state"`
	Direction string `json:"direction,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
}

type SMSInfo struct {
	Sender    string `json:"sender"`
	Content   string `json:"content"`
	Timestamp string `json:"timestamp"`
}

const (
	writeWait  = 10 * time.Second
	pongWait   = 60 * time.Second
	pingPeriod = 30 * time.Second
)

type WSClient struct {
	conn *websocket.Conn
	send chan SignalMessage
}

type WSHub struct {
	mgr      *modem.Manager
	clients  map[*WSClient]bool
	mu       sync.RWMutex
	upgrader websocket.Upgrader

	pollDone chan struct{}

	// 通话状态缓存（CLCC 解析）
	lastCallState *CallStatePush
	lastSmsCount  int
}

func NewWSHub(mgr *modem.Manager) *WSHub {
	return &WSHub{
		mgr:     mgr,
		clients: make(map[*WSClient]bool),
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return true }, // App 无浏览器 CORS 约束
		},
		pollDone: make(chan struct{}),
	}
}

// Start 启动状态轮询（拨号状态 2 秒 / 短信事件 5 秒）
func (h *WSHub) Start() {
	go h.pollLoop()
}

func (h *WSHub) pollLoop() {
	ticker := time.NewTicker(2 * time.Second)
	smsTicker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	defer smsTicker.Stop()
	for {
		select {
		case <-h.pollDone:
			return
		case <-ticker.C:
			h.broadcastState()
		case <-smsTicker.C:
			h.checkNewSMS()
		}
	}
}

// broadcastState 拉取通话状态并推送给所有连接的客户端
func (h *WSHub) broadcastState() {
	h.mu.RLock()
	hasClients := len(h.clients) > 0
	h.mu.RUnlock()
	if !hasClients {
		return
	}

	state := h.queryCallState()
	if state == nil {
		return
	}

	// 只在有变化时推送
	if h.lastCallState != nil && callStateEqual(h.lastCallState, state) {
		return
	}
	h.lastCallState = state

	payload, _ := json.Marshal(state)
	h.broadcast(SignalMessage{Type: "call_state", Payload: payload})
}

func (h *WSHub) queryCallState() *CallStatePush {
	// AT+CLCC 查当前通话列表
	resp, err := h.mgr.ExecuteATSilent("AT+CLCC", 3*time.Second)
	if err != nil {
		return nil
	}
	push := &CallStatePush{ServerMs: time.Now().UnixMilli()}
	for _, ln := range strings.Split(resp, "\n") {
		ln = strings.TrimRight(ln, "\r")
		if !strings.HasPrefix(ln, "+CLCC:") {
			continue
		}
		// +CLCC: <idx>,<dir>,<state>,<mode>,<mpty>,<number>,<type>
		fields := splitCSV(ln[len("+CLCC:"):])
		if len(fields) < 6 {
			continue
		}
		dirField := strings.TrimSpace(fields[1])
		call := &CallInfo{
			ID:        strings.TrimSpace(fields[0]),
			Number:    trimQuotes(fields[5]),
			Direction: map[string]string{"0": "outgoing", "1": "incoming"}[dirField],
			StartedAt: time.Now().Format(time.RFC3339),
		}
		// state: 0=active 2=拨出中 3=来电中 4=等待 6=挂断中
		switch strings.TrimSpace(fields[2]) {
		case "0":
			call.State = "active"
			push.Active = call
			push.HasCall = true
		case "2":
			call.State = "dialing"
			push.Active = call
			push.HasCall = true
		case "3":
			call.State = "incoming"
			push.Active = call
			push.HasCall = true
		case "4":
			call.State = "waiting"
			push.Active = call
			push.HasCall = true
		case "5":
			call.State = "alerting" // HLR 振铃阶段（对端响铃中）
			push.Active = call
			push.HasCall = true
		case "6":
			call.State = "ending"
		}
	}
	// 挂上模块信息（App 状态页从 call_state 直接读运营商）
	if op, err := h.mgr.QueryOperator(); err == nil {
		if push.Module == nil {
			push.Module = &ModuleInfo{}
		}
		push.Module.Operator = op
	}
	if rssi, _, err := h.mgr.QueryCSQ(); err == nil {
		if push.Module == nil {
			push.Module = &ModuleInfo{}
		}
		push.Module.SignalDBM = -113 + 2*rssi
	}
	if inserted, err := h.mgr.QuerySIMInserted(); err == nil {
		if push.Module == nil {
			push.Module = &ModuleInfo{}
		}
		push.Module.SimInserted = inserted
	}
	return push
}

// checkNewSMS 检查新短信（CMGL 未读数对比）
func (h *WSHub) checkNewSMS() {
	h.mu.RLock()
	hasClients := len(h.clients) > 0
	h.mu.RUnlock()
	if !hasClients {
		return
	}

	resp, err := h.mgr.ExecuteATSilent("AT+CMGL=4", 5*time.Second)
	if err != nil {
		return
	}
	msgs := parseCMGL(resp)
	if len(msgs) > h.lastSmsCount {
		newMsgs := msgs[h.lastSmsCount:]
		payload, _ := json.Marshal(newMsgs)
		h.broadcast(SignalMessage{Type: "sms_received", Payload: payload})
	}
	h.lastSmsCount = len(msgs)
}

// CallState 返回当前通话状态（HTTP 端点用）
func (h *WSHub) CallState() *CallStatePush {
	if st := h.queryCallState(); st != nil {
		return st
	}
	return &CallStatePush{ServerMs: time.Now().UnixMilli()}
}

// Broadcast 公开广播（HTTP 层触发事件时用）
func (h *WSHub) Broadcast(msg SignalMessage) {
	h.broadcast(msg)
}

func (h *WSHub) broadcast(msg SignalMessage) {
	h.mu.RLock()
	clients := make([]*WSClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()
	for _, c := range clients {
		select {
		case c.send <- msg:
		default:
			// 发送缓冲满，丢弃慢客户端
		}
	}
}

// ---------- WebSocket 处理 ----------

func (h *WSHub) HandleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WS upgrade: %v", err)
		return
	}
	client := &WSClient{conn: conn, send: make(chan SignalMessage, 32)}

	h.mu.Lock()
	firstClient := len(h.clients) == 0
	h.clients[client] = true
	h.mu.Unlock()

	// 首个客户端连上时启动轮询
	if firstClient {
		h.Start()
	}

	go h.writePump(client)
	h.readPump(client)

	h.mu.Lock()
	delete(h.clients, client)
	h.mu.Unlock()
	close(client.send)
}

func (h *WSHub) readPump(c *WSClient) {
	defer c.conn.Close()
	c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})
	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			break
		}
		var msg SignalMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		h.handleClientMessage(c, msg)
	}
}

func (h *WSHub) writePump(c *WSClient) {
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	for {
		select {
		case msg, ok := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, nil)
				return
			}
			if err := c.conn.WriteJSON(msg); err != nil {
				return
			}
		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// handleClientMessage 处理 App 上行消息（与 proxy 协议对齐：dial/answer/hangup/reject/dtmf/ping）
func (h *WSHub) handleClientMessage(c *WSClient, msg SignalMessage) {
	switch msg.Type {
	case "ping":
		// App 心跳（Build 41 的 20 秒应用层 ping）——经 send 通道回 pong
		// （gorilla/websocket 禁止并发写：所有写必须经 writePump 的 send 通道）
		select {
		case c.send <- SignalMessage{Type: "pong"}:
		default:
		}

	case "dial":
		var req struct {
			Number string `json:"number"`
		}
		if err := json.Unmarshal(msg.Payload, &req); err != nil || req.Number == "" {
			h.replyError(c, "dial", "missing number")
			return
		}
		if err := h.mgr.DialCall(req.Number); err != nil {
			h.replyError(c, "dial", err.Error())
			return
		}
		log.Printf("拨号: %s", req.Number)

	case "answer":
		if _, err := h.mgr.ExecuteAT("ATA", 5*time.Second); err != nil {
			h.replyError(c, "answer", err.Error())
			return
		}
		log.Printf("接听")

	case "hangup", "reject":
		// 拒接也是挂断（模块无独立 reject 语义）
		if _, err := h.mgr.ExecuteAT("AT+CHUP", 5*time.Second); err != nil {
			h.replyError(c, msg.Type, err.Error())
			return
		}
		log.Printf("挂断(%s)", msg.Type)

	case "dtmf":
		var req struct {
			Digit string `json:"digit"`
		}
		if err := json.Unmarshal(msg.Payload, &req); err != nil || req.Digit == "" {
			h.replyError(c, "dtmf", "missing digit")
			return
		}
		// DTMF：AT+VTS
		if _, err := h.mgr.ExecuteAT("AT+VTS="+req.Digit, 3*time.Second); err != nil {
			h.replyError(c, "dtmf", err.Error())
			return
		}
	}
}

// ---------- HTTP 通话端点（与 Mac 主服务 /api/calls/* 协议对齐） ----------

type dialRequest struct {
	Number string `json:"number"`
}

func (h *WSHub) HandleDialHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, map[string]interface{}{"ok": false, "error": "POST required"})
		return
	}
	var req dialRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Number == "" {
		writeJSON(w, map[string]interface{}{"ok": false, "error": "number required"})
		return
	}
	if err := h.mgr.DialCall(req.Number); err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	log.Printf("拨号(HTTP): %s", req.Number)
	writeJSON(w, map[string]interface{}{"ok": true})
}

func (h *WSHub) HandleAnswerHTTP(w http.ResponseWriter, r *http.Request) {
	if _, err := h.mgr.ExecuteAT("ATA", 5*time.Second); err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func (h *WSHub) HandleHangupHTTP(w http.ResponseWriter, r *http.Request) {
	if _, err := h.mgr.ExecuteAT("AT+CHUP", 5*time.Second); err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func (h *WSHub) HandleDTMFHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Digit string `json:"digit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Digit == "" {
		writeJSON(w, map[string]interface{}{"ok": false, "error": "digit required"})
		return
	}
	if _, err := h.mgr.ExecuteAT("AT+VTS="+req.Digit, 3*time.Second); err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true})
}

func (h *WSHub) HandleHistoryHTTP(w http.ResponseWriter, r *http.Request) {
	// 通话记录（模块无持久历史，返回空列表保持 App 兼容）
	writeJSON(w, map[string]interface{}{"calls": []interface{}{}})
}

func (h *WSHub) HandleHistoryClearHTTP(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"ok": true})
}

// replyError 按 proxy 协议回错误（type=error, payload={action, error}）
func (h *WSHub) replyError(c *WSClient, action, text string) {
	payload, _ := json.Marshal(map[string]string{"action": action, "error": text})
	select {
	case c.send <- SignalMessage{Type: "error", Payload: payload}:
	default:
	}
}

func callStateEqual(a, b *CallStatePush) bool {
	if a.HasCall != b.HasCall {
		return false
	}
	if (a.Active == nil) != (b.Active == nil) {
		return false
	}
	if a.Active != nil && b.Active != nil {
		if a.Active.ID != b.Active.ID || a.Active.State != b.Active.State {
			return false
		}
	}
	return true
}
