package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	portalCookie    = "dbxgw_session"
	workspaceCookie = "dbxgw_workspace"
	nonceCookie     = "dbxgw_nonce"
	enterPath       = "/__gateway/enter"
)

// passivePaths 是 DBX 頁面在無人操作時仍會自動發送的請求。它們不算活動，也不會喚醒已停止的容器。
var passivePaths = map[string]bool{
	"/api/ssh/prompts/pending": true, "/api/events": true, "/api/connection/liveness-events": true,
	"/api/auth/check": true, "/api/version": true,
}

// isPassive 判斷是否為背景請求。備份端點以同一路徑處理輪詢與操作，只有 snapshot 是頁面自動輪詢；
// 讀出的內容會放回請求，供後續轉發。
func isPassive(r *http.Request) bool {
	if passivePaths[r.URL.Path] {
		return true
	}
	if r.URL.Path != "/api/database-backups" || r.Method != http.MethodPost || r.ContentLength < 1 || r.ContentLength > 256 {
		return false
	}
	body, err := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	var in struct {
		Action string `json:"action"`
	}
	return err == nil && json.Unmarshal(body, &in) == nil && in.Action == "snapshot"
}

// liveRequests 追蹤進行中的請求，讓登出或收回權限時能中斷 SSE、WebSocket 與長查詢。
type liveRequests struct {
	mu   sync.Mutex
	next uint64
	all  map[uint64]liveRequest
}

// liveRequest 是單一進行中的請求。
type liveRequest struct {
	digest, parent, slug string
	user                 int64
	cancel               context.CancelFunc
}

// newLiveRequests 建立空的追蹤表。
func newLiveRequests() *liveRequests { return &liveRequests{all: map[uint64]liveRequest{}} }

// add 登記請求，回傳移除函式。
func (l *liveRequests) add(r liveRequest) func() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.next++
	id := l.next
	l.all[id] = r
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.all, id)
	}
}

// cancel 中斷符合條件的請求。
func (l *liveRequests) cancel(match func(liveRequest) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.all {
		if match(r) {
			r.cancel()
		}
	}
}

// sessions 列出目前有連線的會話。
func (l *liveRequests) sessions() map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]string{}
	for _, r := range l.all {
		out[r.digest] = r.slug
	}
	return out
}

// watchAccess 每五秒重新核對長連線的權限，涵蓋直接修改資料庫的情況。
func (s *Server) watchAccess(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for digest, slug := range s.live.sessions() {
			ws, err := s.store.workspaceSession(ctx, digest, slug)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && !ws.Allowed {
				s.live.cancel(func(r liveRequest) bool { return r.digest == digest })
			}
		}
	}
}

// apiError 以 DBX 前端可辨識的 JSON 格式回應錯誤。
func apiError(w http.ResponseWriter, code int, name, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": name, "message": message, "error": message})
}

// isNavigation 判斷是否為瀏覽器開啟頁面，只有這類請求才跳轉到入口。
func isNavigation(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") &&
		!strings.HasPrefix(r.URL.Path, "/api/") && !strings.HasPrefix(r.URL.Path, "/mcp")
}

// sameOrigin 拒絕其他網站發來的請求。同一 IP 的其他連接埠對瀏覽器而言是同一站點，
// SameSite Cookie 無法區分，因此必須核對含連接埠的 Origin。
// 各工作區與入口來源相同，此檢查無法區分它們；工作區之間由會話歸屬隔離。
func (s *Server) sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		return strings.EqualFold(o, s.cfg.Portal.String())
	}
	site := r.Header.Get("Sec-Fetch-Site")
	return site == "" || site == "same-origin" || site == "none" || isNavigation(r)
}

// serveWorkspace 驗證會話與權限後，把請求轉給該用戶的 DBX。r 的路徑已去除工作區前綴。
func (s *Server) serveWorkspace(w http.ResponseWriter, r *http.Request, slug string) {
	https, cookiePath := s.cfg.https(), workspaceCookiePath(slug)
	if r.URL.Path == enterPath {
		s.acceptTicket(w, r, slug)
		return
	}
	if !s.sameOrigin(r) {
		apiError(w, http.StatusForbidden, "CROSS_ORIGIN", "已拒绝跨来源请求")
		return
	}
	var ws workspaceSession
	err := error(pgx.ErrNoRows)
	if secret := readCookie(r, workspaceCookie, cookiePath, https); secret != "" {
		ws, err = s.store.workspaceSession(r.Context(), digest(secret), slug)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		slog.Error("核对会话失败", "error", err)
		apiError(w, http.StatusServiceUnavailable, "SESSION_UNAVAILABLE", "暂时无法核对登录状态，请稍后重试")
		return
	}
	navigation := isNavigation(r)
	if err != nil {
		switch {
		case !navigation:
			apiError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "登录已失效，请刷新页面")
		case r.URL.Path == "/login": // DBX 登出後會前往此處，不能立刻重新登入。
			http.Redirect(w, r, s.cfg.Portal.String()+"/signed-out", http.StatusSeeOther)
		default:
			s.startEntry(w, r, slug)
		}
		return
	}
	if !ws.Allowed {
		if navigation {
			http.Redirect(w, r, s.cfg.Portal.String()+"/", http.StatusSeeOther)
		} else {
			apiError(w, http.StatusForbidden, "ACCESS_REVOKED", "使用权限已失效，请到入口页重新申请")
		}
		return
	}
	switch r.URL.Path {
	case "/api/auth/logout":
		if r.Method != http.MethodPost {
			apiError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "请使用 POST")
			return
		}
		if err := s.endSession(r.Context(), ws.Parent); err != nil {
			apiError(w, http.StatusServiceUnavailable, "LOGOUT_FAILED", "退出登录失败，请重试")
			return
		}
		http.SetCookie(w, secureCookie(workspaceCookie, "", cookiePath, https, -1))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
		return
	case "/api/auth/login", "/api/auth/setup", "/api/auth/change-password", "/api/auth/captcha":
		apiError(w, http.StatusForbidden, "MANAGED_BY_GATEWAY", "登录由统一入口管理，此处无法修改密码")
		return
	}
	if strings.HasPrefix(r.URL.Path, "/mcp") {
		apiError(w, http.StatusForbidden, "MCP_NOT_AVAILABLE", "网关当前未开放外部 MCP")
		return
	}
	passive := isPassive(r)
	target := s.m.current(slug)
	if target == nil {
		if navigation {
			s.startEntry(w, r, slug)
			return
		}
		if passive && !s.m.isRunning(slug) { // 閘道重啟後容器可能仍在運行，此時應重新接上。
			apiError(w, http.StatusServiceUnavailable, "WORKSPACE_ASLEEP", "工作区已休眠，下次操作时会自动唤醒")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), wakeTimeout)
		target, err = s.m.wake(ctx, slug)
		cancel()
		if err != nil {
			slog.Error("唤醒工作区失败", "workspace", slug, "error", err)
			apiError(w, http.StatusServiceUnavailable, "WORKSPACE_UNAVAILABLE", "工作区未能启动，请稍后重试")
			return
		}
	}
	if !passive {
		defer s.m.begin(slug)()
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer s.live.add(liveRequest{digest: ws.Digest, parent: ws.Parent, slug: slug, user: ws.UserID, cancel: cancel})()
	s.proxy(slug, target).ServeHTTP(w, r.WithContext(ctx))
}

// proxy 建立反向代理：以內部會話取代用戶 Cookie，並攔下 DBX 自己的會話 Cookie。
func (s *Server) proxy(slug string, target *instance) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport:     proxyTransport,
		FlushInterval: -1, // SSE 必須即時送達。
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(target.base)  // 同時補回工作區前綴。
			p.Out.Host = p.In.Host // DBX 會比對 WebSocket 的 Origin 與 Host。
			p.Out.Header.Del("Cookie")
			for _, c := range p.In.Cookies() {
				if !isGatewayCookie(c.Name) && c.Name != dbxCookie {
					p.Out.AddCookie(c)
				}
			}
			p.Out.AddCookie(&http.Cookie{Name: dbxCookie, Value: target.cookie})
		},
		ModifyResponse: func(res *http.Response) error {
			if res.StatusCode == http.StatusUnauthorized {
				s.m.forget(slug, target) // 容器曾重啟，下次請求會重新登入。
			}
			cookies := res.Cookies()
			res.Header.Del("Set-Cookie")
			for _, c := range cookies {
				if c.Name != dbxCookie && !isGatewayCookie(c.Name) {
					res.Header.Add("Set-Cookie", c.String())
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return // 用戶離開，或權限被收回而主動中斷。
			}
			slog.Warn("连接工作区失败", "workspace", slug, "error", err)
			s.m.forget(slug, target)
			apiError(w, http.StatusBadGateway, "WORKSPACE_DISCONNECTED", "与工作区的连接中断，请重试")
		},
	}
}

// proxyTransport 直接連線容器，不使用系統代理，也不限制查詢回應時間。
var proxyTransport = &http.Transport{MaxIdleConnsPerHost: 32, IdleConnTimeout: 60 * time.Second, DisableCompression: true}

// startEntry 建立瀏覽器綁定值（返回路徑不含工作區前綴），再前往入口取得一次性票據。綁定值可防止他人把票據貼給另一位用戶。
func (s *Server) startEntry(w http.ResponseWriter, r *http.Request, slug string) {
	nonce := randomToken()
	http.SetCookie(w, secureCookie(nonceCookie, nonce, workspaceCookiePath(slug), s.cfg.https(), 600))
	w.Header().Set("Cache-Control", "no-store")
	query := url.Values{"workspace": {slug}, "nonce": {digest(nonce)}, "path": {localPath(r.URL.RequestURI())}}
	http.Redirect(w, r, s.cfg.Portal.String()+"/enter?"+query.Encode(), http.StatusSeeOther)
}

// localPath 只接受站內路徑，其他內容改為首頁。
func localPath(v string) string {
	u, err := url.ParseRequestURI(v)
	if err != nil || len(v) > 1500 || u.IsAbs() || u.Host != "" || !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || strings.Contains(v, "\\") || u.Path == "/login" {
		return "/"
	}
	return v
}

// acceptTicket 兌換一次性票據並建立工作區會話，到期時間不超過入口會話。
func (s *Server) acceptTicket(w http.ResponseWriter, r *http.Request, slug string) {
	https, cookiePath := s.cfg.https(), workspaceCookiePath(slug)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	secret := randomToken()
	var path string
	err := s.store.db.QueryRow(r.Context(), `WITH ticket AS (
			DELETE FROM tickets t USING workspaces w WHERE t.digest=$1 AND t.nonce_hash=$2 AND t.expires_at>now()
			AND w.id=t.workspace_id AND w.slug=$3 RETURNING t.parent,t.workspace_id,t.return_path
		), created AS (
			INSERT INTO sessions (digest,parent,workspace_id,user_id,csrf,expires_at)
			SELECT $4,p.digest,ticket.workspace_id,p.user_id,'',p.expires_at FROM ticket JOIN sessions p ON p.digest=ticket.parent AND p.expires_at>now()
			RETURNING digest
		) SELECT ticket.return_path FROM ticket, created`,
		digest(r.URL.Query().Get("ticket")), digest(readCookie(r, nonceCookie, cookiePath, https)), slug, digest(secret)).Scan(&path)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.Error("兑换票据失败", "error", err)
		}
		http.Redirect(w, r, s.cfg.Portal.String()+"/?notice=ticket", http.StatusSeeOther)
		return
	}
	http.SetCookie(w, secureCookie(nonceCookie, "", cookiePath, https, -1))
	http.SetCookie(w, secureCookie(workspaceCookie, secret, cookiePath, https, 0))
	http.Redirect(w, r, s.cfg.workspaceURL(slug, localPath(path)), http.StatusSeeOther)
}

// endSession 刪除入口會話及其全部工作區會話，並中斷進行中的連線。
func (s *Server) endSession(ctx context.Context, portalDigest string) error {
	if _, err := s.store.db.Exec(ctx, `DELETE FROM sessions WHERE digest=$1`, portalDigest); err != nil {
		return err
	}
	s.live.cancel(func(r liveRequest) bool { return r.parent == portalDigest })
	return nil
}
