// HTTP API + WebSocket 信令层
//
// 与 App 兼容的字段子集：
//   /api/status     → operator/signal_dbm/reg_status_text/sim_inserted/imei...
//   /api/sms        → [{sender, content, timestamp}]
//   /api/sms/send   → {sent, segments, error}
//   /ws             → call_state 推送（App SignalingClient 已兼容）
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/iniwex5/vohive/internal/modem"
)

type Server struct {
	mgr    *modem.Manager
	addr   string
	mu     sync.Mutex
	wsHub  *WSHub
}

func NewServer(mgr *modem.Manager, addr string) *Server {
	s := &Server{mgr: mgr, addr: addr}
	s.wsHub = NewWSHub(mgr)
	return s
}

func (s *Server) Run() error {
	mux := http.NewServeMux()

	// --- HTTP API ---
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/sms", s.handleSMS)
	mux.HandleFunc("/api/sms/send", s.handleSMSSend)
	mux.HandleFunc("/api/calls/status", s.handleCallStatus)

	// 通话控制（App 经 WS 的 dial/answer/hangup 由 ws.go 直接处理；
	// 这组 HTTP 端点与 Mac 主服务协议对齐，供兼容路径调用）
	mux.HandleFunc("/api/calls/dial", s.wsHub.HandleDialHTTP)
	mux.HandleFunc("/api/calls/answer", s.wsHub.HandleAnswerHTTP)
	mux.HandleFunc("/api/calls/hangup", s.wsHub.HandleHangupHTTP)
	mux.HandleFunc("/api/calls/dtmf", s.wsHub.HandleDTMFHTTP)
	mux.HandleFunc("/api/calls/history", s.wsHub.HandleHistoryHTTP)
	mux.HandleFunc("/api/calls/history_clear", s.wsHub.HandleHistoryClearHTTP)
	mux.HandleFunc("/api/debug/at", s.handleDebugAT)
	mux.HandleFunc("/", s.handleRoot)

	// --- WebSocket 信令 ---
	mux.HandleFunc("/ws", s.wsHub.HandleWS)

	srv := &http.Server{
		Addr:              s.addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("HTTP+WS listening on http://%s (iPhone App 直连地址)", s.addr)
	return srv.ListenAndServe()
}

// ---------- /api/status ----------

type StatusResponse struct {
	Operator       string `json:"operator"`
	SignalDBM      int    `json:"signal_dbm"`
	RegStatusText  string `json:"reg_status_text"`
	SimInserted    bool   `json:"sim_inserted"`
	IMEI           string `json:"imei,omitempty"`
	IMSI           string `json:"imsi,omitempty"`
	ICCID          string `json:"iccid,omitempty"`
	RadioBand      string `json:"radio_band,omitempty"`
	Firmware       string `json:"firmware,omitempty"`
	PsAttached     bool   `json:"ps_attached"`
	ServerTime     string `json:"server_time"`
	ModuleMode     string `json:"module_mode"` // module=模块内直连（区别于 Mac 代理模式）
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	st := &StatusResponse{
		ServerTime: time.Now().Format(time.RFC3339),
		ModuleMode: "module",
	}

	if rssi, _, err := s.mgr.QueryCSQ(); err == nil {
		st.SignalDBM = -113 + 2*rssi
	}
	if reg, regText, _, lac, err := s.mgr.QueryRegistration(); err == nil {
		_ = lac
		st.RegStatusText = regText
		if reg == 1 || reg == 5 {
			st.RegStatusText = "已注册"
		}
	}
	if op, err := s.mgr.QueryOperator(); err == nil {
		st.Operator = op
	}
	if inserted, err := s.mgr.QuerySIMInserted(); err == nil {
		st.SimInserted = inserted
	}
	if imei, err := s.mgr.QueryIMEI(); err == nil {
		st.IMEI = imei
	}
	if imsi, err := s.mgr.QueryIMSI(); err == nil {
		st.IMSI = imsi
	}
	if iccid, err := s.mgr.QueryICCID(); err == nil {
		st.ICCID = iccid
	}
	if fw, err := s.mgr.QueryFirmware(); err == nil {
		st.Firmware = fw
	}
	if band, _, err := s.mgr.QueryServingCellLTE(); err == nil {
		st.RadioBand = fmt.Sprintf("BAND %d", band)
	}

	writeJSON(w, st)
}

// ---------- /api/sms ----------

type SMSMessage struct {
	Sender    string `json:"sender"`
	Content   string `json:"content"`
	Timestamp string `json:"timestamp"`
}

func (s *Server) handleSMS(w http.ResponseWriter, r *http.Request) {
	// 短信列表：AT+CMGL 读取全部未读+已收
	// modem.Manager 的 ReadAndProcessSMSFromStorage 走逐条模式；
	// 这里直接用 ExecuteAT 拉 CMGL 列表（模块端简单可靠）
	resp, err := s.mgr.ExecuteAT("AT+CMGL=4", 8*time.Second)
	if err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	msgs := parseCMGL(resp)
	if msgs == nil {
		msgs = []SMSMessage{}
	}
	writeJSON(w, msgs)
}

func parseCMGL(resp string) []SMSMessage {
	var msgs []SMSMessage
	lines := strings.Split(resp, "\n")
	var cur *SMSMessage
	for _, ln := range lines {
		ln = strings.TrimRight(ln, "\r")
		if strings.HasPrefix(ln, "+CMGL:") {
			if cur != nil {
				msgs = append(msgs, *cur)
			}
			cur = &SMSMessage{Timestamp: time.Now().Format(time.RFC3339)}
			// +CMGL: <index>,<stat>,<oa>,... — 第 3 字段是发送方
			fields := splitCSV(ln[len("+CMGL:"):])
			if len(fields) >= 3 {
				cur.Sender = trimQuotes(fields[2])
			}
		} else if cur != nil && ln != "" && !strings.HasPrefix(ln, "OK") && !strings.HasPrefix(ln, "+CMGL") {
			if cur.Content == "" {
				cur.Content = ln
			} else {
				cur.Content += "\n" + ln
			}
		}
	}
	if cur != nil {
		msgs = append(msgs, *cur)
	}
	return msgs
}

func splitCSV(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for _, c := range s {
		switch {
		case c == '"':
			inQuote = !inQuote
		case c == ',' && !inQuote:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(c)
		}
	}
	out = append(out, cur.String())
	return out
}

func trimQuotes(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "\"")
	return s
}

// ---------- /api/sms/send ----------

type SendRequest struct {
	Phone   string `json:"phone"`
	Message string `json:"message"`
}

type SendResponse struct {
	Sent     bool   `json:"sent"`
	Segments int    `json:"segments"`
	Error    string `json:"error,omitempty"`
}

func (s *Server) handleSMSSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, map[string]interface{}{"sent": false, "error": "POST required"})
		return
	}
	var req SendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, SendResponse{Sent: false, Error: "bad request: " + err.Error()})
		return
	}
	if req.Phone == "" || req.Message == "" {
		writeJSON(w, SendResponse{Sent: false, Error: "phone/message required"})
		return
	}

	err := s.mgr.SendSMS(req.Phone, req.Message)
	segs := (len([]rune(req.Message)) + 66) / 67
	if err != nil {
		writeJSON(w, SendResponse{Sent: false, Error: err.Error()})
		return
	}
	writeJSON(w, SendResponse{Sent: true, Segments: segs})
}

// ---------- /api/calls/status ----------

func (s *Server) handleCallStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.wsHub.CallState())
}

// ---------- / ----------

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, map[string]interface{}{
		"service": "DJOneHub module-service",
		"mode":    "module",
		"endpoints": []string{
			"/api/status", "/api/sms", "/api/sms/send", "/api/calls/status", "/ws",
		},
	})
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		log.Printf("writeJSON: %v", err)
	}
}

var _ = fmt.Sprintf

// ---------- /api/debug/at ----------

// ATDebugResponse AT 调试端点响应
type ATDebugResponse struct {
	OK      bool   `json:"ok"`
	Command string `json:"command"`
	Response string `json:"response"`
	Error   string `json:"error,omitempty"`
}

func (s *Server) handleDebugAT(w http.ResponseWriter, r *http.Request) {
	// 只接受 POST（GET 会透传给拨号 handler 的 404——安全考虑不开放 URL 参数）
	if r.Method != http.MethodPost {
		writeJSON(w, map[string]interface{}{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Command string        `json:"command"`
		TimeoutMs int         `json:"timeout_ms,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Command == "" {
		writeJSON(w, map[string]interface{}{"ok": false, "error": "command required"})
		return
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 || timeout > 30*time.Second {
		timeout = 8 * time.Second
	}
	resp, err := s.mgr.ExecuteAT(req.Command, timeout)
	if err != nil {
		writeJSON(w, ATDebugResponse{OK: false, Command: req.Command, Response: resp, Error: err.Error()})
		return
	}
	writeJSON(w, ATDebugResponse{OK: true, Command: req.Command, Response: resp})
}
