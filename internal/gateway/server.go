package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"dbxgateway/internal/ctlapi"
)

// Server 依網址路徑把請求分給入口頁或工作區代理。
type Server struct {
	cfg   Config
	store *store
	m     *manager
	live  *liveRequests
}

// Run 啟動閘道並在收到停止訊號後結束。用戶容器不隨閘道停止。
func Run(ctx context.Context, cfg Config) error {
	st, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer st.db.Close()
	s := &Server{cfg: cfg, store: st, m: newManager(cfg, st), live: newLiveRequests()}
	if err := s.m.recover(ctx); err != nil {
		return err
	}
	go s.m.loop(ctx)
	go s.m.watchReleases(ctx)
	go s.watchAccess(ctx)
	server := &http.Server{Addr: cfg.Listen, Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
	}()
	slog.Info("网关已启动", "portal", cfg.Portal.String(), "iam", cfg.IAM != nil)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ServeHTTP 先核對主機，再依路徑分流：/w/<代號>/ 屬於工作區，其餘屬於入口。
// 未知主機一律拒絕，避免偽造 Host 影響跳轉。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" && strings.HasPrefix(r.Host, "localhost") {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !strings.EqualFold(r.Host, s.cfg.Portal.Host) {
		http.Error(w, "unknown host", http.StatusMisdirectedRequest)
		return
	}
	slug, ok := ctlapi.SplitPath(r.URL.Path)
	if !ok {
		s.servePortal(w, r)
		return
	}
	base := ctlapi.BasePath(slug)
	if r.URL.Path == base { // DBX 以相對路徑載入資源，網址必須以斜線結尾。
		http.Redirect(w, r, base+"/", http.StatusSeeOther)
		return
	}
	// 之後的程式只處理去除前綴的路徑，轉發時由 instance.base 補回前綴。
	http.StripPrefix(base, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveWorkspace(w, r, slug)
	})).ServeHTTP(w, r)
}

// workspaceCookiePath 限制工作區 Cookie 只送往該工作區，避免同一瀏覽器先後使用兩個帳號時互相覆寫。
func workspaceCookiePath(slug string) string { return ctlapi.BasePath(slug) + "/" }

// cookieName 在 HTTPS 下加上瀏覽器會強制檢查的前綴。__Host- 只允許路徑為 /，其他路徑改用 __Secure-。
func cookieName(name, path string, https bool) string {
	switch {
	case !https:
		return name
	case path == "/":
		return "__Host-" + name
	}
	return "__Secure-" + name
}

// isGatewayCookie 判斷是否為閘道自己的 Cookie。這些 Cookie 不得轉給 DBX，DBX 也不得設定它們。
func isGatewayCookie(name string) bool {
	return strings.HasPrefix(strings.TrimPrefix(strings.TrimPrefix(name, "__Host-"), "__Secure-"), "dbxgw_")
}

// secureCookie 建立只限本主機與指定路徑的 Cookie，HTTPS 下一律加上 Secure。
func secureCookie(name, value, path string, https bool, maxAge int) *http.Cookie {
	return &http.Cookie{Name: cookieName(name, path, https), Value: value, Path: path, HttpOnly: true, Secure: https, SameSite: http.SameSiteLaxMode, MaxAge: maxAge}
}

// readCookie 讀取 secureCookie 以相同路徑寫入的值。
func readCookie(r *http.Request, name, path string, https bool) string {
	c, err := r.Cookie(cookieName(name, path, https))
	if err != nil {
		return ""
	}
	return c.Value
}
