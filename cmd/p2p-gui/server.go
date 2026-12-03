package main

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

//go:embed ui/index.html
var uiFS embed.FS

const sessionCookieName = "p2p_gui_session"

type LocalServer struct {
	ctrl       *Controller
	token      string
	listener   net.Listener
	httpServer *http.Server
	baseURL    string
}

func NewLocalServer(ctrl *Controller, listenAddr, token string) (*LocalServer, error) {
	if listenAddr == "" {
		listenAddr = "127.0.0.1:0"
	}
	if token == "" {
		token = randomHex(24)
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, err
	}
	s := &LocalServer{
		ctrl:     ctrl,
		token:    token,
		listener: ln,
		baseURL:  fmt.Sprintf("http://%s", ln.Addr().String()),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/state", s.withAuth(s.handleState))
	mux.HandleFunc("/api/events", s.withAuth(s.handleEvents))
	mux.HandleFunc("/api/connect", s.withAuthPost(s.handleConnect))
	mux.HandleFunc("/api/disconnect", s.withAuthPost(s.handleDisconnect))
	mux.HandleFunc("/api/refresh", s.withAuthPost(s.handleRefresh))
	mux.HandleFunc("/api/tunnel", s.withAuthPost(s.handleTunnel))
	mux.HandleFunc("/api/config", s.withAuthPost(s.handleSaveConfig))
	mux.HandleFunc("/api/url/parse", s.withAuthPost(s.handleParseURL))
	mux.HandleFunc("/api/url/format", s.withAuthPost(s.handleFormatURL))
	mux.HandleFunc("/api/profiles", s.withAuthPost(s.handleSaveProfile))
	mux.HandleFunc("/api/profiles/", s.withAuth(s.handleProfileByID))
	mux.HandleFunc("/api/target", s.withAuthPost(s.handleTarget))
	mux.HandleFunc("/api/chat", s.withAuthPost(s.handleChat))
	mux.HandleFunc("/api/tools/ping", s.withAuthPost(s.handlePing))
	mux.HandleFunc("/api/tools/echo", s.withAuthPost(s.handleEcho))
	mux.HandleFunc("/api/tools/nat-check", s.withAuthPost(s.handleNATCheck))
	mux.HandleFunc("/api/platform/elevate", s.withAuthPost(s.handleElevate))
	mux.HandleFunc("/api/platform/download-wintun", s.withAuthPost(s.handleDownloadWintun))
	mux.HandleFunc("/api/platform/autostart", s.withAuthPost(s.handleAutoStart))
	mux.HandleFunc("/api/platform/service/status", s.withAuth(s.handleServiceStatus))
	mux.HandleFunc("/api/platform/service/install", s.withAuthPost(s.handleServiceInstall))
	mux.HandleFunc("/api/platform/service/uninstall", s.withAuthPost(s.handleServiceUninstall))
	mux.HandleFunc("/api/logs/clear", s.withAuthPost(s.handleClearLogs))
	mux.HandleFunc("/api/quit", s.withAuthPost(s.handleQuit))

	s.httpServer = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s, nil
}

func (s *LocalServer) LaunchURL() string {
	return s.baseURL + "/?token=" + s.token
}

func (s *LocalServer) BaseURL() string {
	return s.baseURL
}

func (s *LocalServer) Serve() error {
	return s.httpServer.Serve(s.listener)
}

func (s *LocalServer) Close() {
	if s.httpServer != nil {
		_ = s.httpServer.Close()
	}
}

func (s *LocalServer) validToken(cand string) bool {
	if cand == "" || s.token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cand), []byte(s.token)) == 1
}

func (s *LocalServer) isAuthorized(r *http.Request) bool {
	if h := r.Header.Get("X-Session-Token"); s.validToken(h) {
		return true
	}
	if q := r.URL.Query().Get("token"); s.validToken(q) {
		return true
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && s.validToken(c.Value) {
		return true
	}
	return false
}

func (s *LocalServer) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAuthorized(r) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	}
}

func (s *LocalServer) withAuthPost(next http.HandlerFunc) http.HandlerFunc {
	return s.withAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		next(w, r)
	})
}

func (s *LocalServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if q := r.URL.Query().Get("token"); s.validToken(q) {
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookieName,
			Value:    s.token,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
	} else if !s.isAuthorized(r) {
		http.Error(w, "Missing or invalid session token. Please open from P2P tray or console.", http.StatusUnauthorized)
		return
	}
	raw, err := uiFS.ReadFile("ui/index.html")
	if err != nil {
		http.Error(w, "embedded UI missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}

func (s *LocalServer) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.ctrl.Snapshot())
}

func (s *LocalServer) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch, unsub := s.ctrl.Subscribe()
	defer unsub()

	sendSnap := func() bool {
		b, err := json.Marshal(s.ctrl.Snapshot())
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: state\ndata: %s\n\n", b); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !sendSnap() {
		return
	}
	ka := time.NewTicker(20 * time.Second)
	defer ka.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			// Coalesce burst notifications
		drain:
			for {
				select {
				case <-ch:
				default:
					break drain
				}
			}
			if !sendSnap() {
				return
			}
		case <-ka.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *LocalServer) handleConnect(w http.ResponseWriter, r *http.Request) {
	if err := s.ctrl.Connect(); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *LocalServer) handleDisconnect(w http.ResponseWriter, r *http.Request) {
	s.ctrl.Disconnect()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *LocalServer) handleRefresh(w http.ResponseWriter, r *http.Request) {
	s.ctrl.RefreshNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *LocalServer) handleTunnel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enable bool `json:"enable"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.ctrl.SetTunnel(body.Enable); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *LocalServer) handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	var cfg ConnConfig
	if err := decodeJSON(r, &cfg); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.ctrl.SaveConfig(cfg); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": s.ctrl.Snapshot().Config})
}

func (s *LocalServer) handleParseURL(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL  string     `json:"url"`
		Base ConnConfig `json:"base"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	parsed, err := ParseP2PURL(body.URL, body.Base)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": parsed})
}

func (s *LocalServer) handleFormatURL(w http.ResponseWriter, r *http.Request) {
	var cfg ConnConfig
	if err := decodeJSON(r, &cfg); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	formatted := FormatP2PURL(cfg)
	if formatted == "" {
		writeJSONError(w, http.StatusBadRequest, "请先填写服务器和房间")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": formatted})
}

func (s *LocalServer) handleSaveProfile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name   string     `json:"name"`
		Config ConnConfig `json:"config"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	prof, err := s.ctrl.SaveProfile(body.Name, body.Config)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": prof})
}

func (s *LocalServer) handleProfileByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/profiles/")
	id = strings.TrimSpace(id)
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "missing profile id")
		return
	}
	s.ctrl.DeleteProfile(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *LocalServer) handleTarget(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IP string `json:"ip"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.ctrl.SelectTarget(body.IP)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *LocalServer) handleChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target string `json:"target"`
		Text   string `json:"text"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.ctrl.SendChat(body.Target, body.Text); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *LocalServer) handlePing(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target string `json:"target"`
	}
	_ = decodeJSON(r, &body)
	s.ctrl.RunPingAsync(body.Target)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *LocalServer) handleEcho(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target  string `json:"target"`
		Payload string `json:"payload"`
	}
	_ = decodeJSON(r, &body)
	s.ctrl.RunTCPEchoAsync(body.Target, body.Payload)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *LocalServer) handleNATCheck(w http.ResponseWriter, r *http.Request) {
	s.ctrl.RunNATCheckAsync()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *LocalServer) handleElevate(w http.ResponseWriter, r *http.Request) {
	if err := RelaunchAsAdmin(); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	go func() {
		time.Sleep(250 * time.Millisecond)
		s.ctrl.Shutdown()
	}()
}

func (s *LocalServer) handleServiceStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "installed": serviceInstalled()})
}

// handleServiceInstall elevates a one-shot instance with -install-service; the
// elevated process copies the current user config next to the executable and
// registers the SCM entry.
func (s *LocalServer) handleServiceInstall(w http.ResponseWriter, r *http.Request) {
	if err := relaunchElevatedWith("-install-service"); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已请求安装系统服务，请在 UAC 提示中确认"})
}

func (s *LocalServer) handleServiceUninstall(w http.ResponseWriter, r *http.Request) {
	if err := relaunchElevatedWith("-uninstall-service"); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已请求卸载系统服务，请在 UAC 提示中确认"})
}

func (s *LocalServer) handleAutoStart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enable bool `json:"enable"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.ctrl.SetAutoStart(req.Enable); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "autoStart": req.Enable})
}

func (s *LocalServer) handleDownloadWintun(w http.ResponseWriter, r *http.Request) {
	path, err := EnsureWintunDLL()
	if err != nil {
		s.ctrl.addLog("err", "获取 wintun.dll 失败："+err.Error())
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.ctrl.addLog("info", "已就绪 wintun.dll："+path)
	s.ctrl.notify()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path})
}

func (s *LocalServer) handleClearLogs(w http.ResponseWriter, r *http.Request) {
	s.ctrl.ClearLogs()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *LocalServer) handleQuit(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	go func() {
		time.Sleep(150 * time.Millisecond)
		s.ctrl.Shutdown()
	}()
}

func decodeJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	return dec.Decode(v)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}
