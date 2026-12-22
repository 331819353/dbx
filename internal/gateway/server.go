package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Server 依主機名稱把請求分給入口頁或工作區代理。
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

// ServeHTTP 實作主機分流；未知主機一律拒絕，避免偽造 Host 影響跳轉。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" && strings.HasPrefix(r.Host, "localhost") {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if strings.EqualFold(r.Host, s.cfg.Portal.Host) {
		s.servePortal(w, r)
		return
	}
	if slug, ok := s.cfg.slugFromHost(r.Host); ok {
		s.serveWorkspace(w, r, slug)
		return
	}
	http.Error(w, "unknown host", http.StatusMisdirectedRequest)
}

// secureCookie 建立只限本主機的 Cookie。HTTPS 下加上 __Host- 前綴與 Secure，避免其他子網域覆寫。
func secureCookie(name, value string, https bool, maxAge int) *http.Cookie {
	if https {
		name = "__Host-" + name
	}
	return &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true, Secure: https, SameSite: http.SameSiteLaxMode, MaxAge: maxAge}
}

// readCookie 讀取 secureCookie 寫入的值。
func readCookie(r *http.Request, name string, https bool) string {
	if https {
		name = "__Host-" + name
	}
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}
