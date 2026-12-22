package gateway

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/jackc/pgx/v5"

	"dbxgateway/internal/haieriam"
)

const (
	callbackPath = "/idp/callback"
	loginCookie  = "dbxgw_login"
)

// loginCookieName 讓多個分頁同時登入時互不覆寫。名稱與 rule-hub 不同，避免本機共用 Cookie 時互相影響。
func loginCookieName(state string) string { return loginCookie + "_" + digest(state)[:16] }

// beginLogin 建立十分鐘有效的一次性登入狀態，並跳轉到 IAM。
func (s *Server) beginLogin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.IAM == nil {
		s.message(w, r, http.StatusServiceUnavailable, "单点登录尚未配置", "请管理员填写 IAM 地址、Client ID 与 Client Secret。")
		return
	}
	state, browser := "login."+randomToken(), randomToken()
	_, err := s.store.db.Exec(r.Context(), `WITH expired AS (DELETE FROM login_states WHERE expires_at<=now())
		INSERT INTO login_states VALUES ($1,$2,$3,now()+interval '10 minutes')`, digest(state), digest(browser), localPath(r.URL.Query().Get("returnTo")))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: loginCookieName(state), Value: browser, Path: callbackPath, MaxAge: 600, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: s.cfg.Portal.Scheme == "https"})
	http.Redirect(w, r, s.cfg.IAM.AuthorizationURL(state), http.StatusSeeOther)
}

// completeLogin 核對登入狀態與瀏覽器，向 IAM 換取並核實帳號，再建立入口會話。IAM token 用完即丟，不寫入資料庫。
func (s *Server) completeLogin(w http.ResponseWriter, r *http.Request) {
	invalid := func() {
		s.message(w, r, http.StatusBadRequest, "登录请求已失效", "请返回首页重新登录。")
	}
	if s.cfg.IAM == nil {
		invalid()
		return
	}
	query := r.URL.Query()
	state := query.Get("state")
	cookie, err := r.Cookie(loginCookieName(state))
	if err != nil {
		invalid()
		return
	}
	var returnTo string
	err = s.store.db.QueryRow(r.Context(), `DELETE FROM login_states WHERE state_hash=$1 AND browser_hash=$2 AND expires_at>now() RETURNING return_path`,
		digest(state), digest(cookie.Value)).Scan(&returnTo)
	if errors.Is(err, pgx.ErrNoRows) {
		invalid()
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	https := s.cfg.Portal.Scheme == "https"
	http.SetCookie(w, &http.Cookie{Name: cookie.Name, Path: callbackPath, MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: https})
	if query.Get("error") != "" || query.Get("code") == "" {
		s.message(w, r, http.StatusUnauthorized, "登录未完成", "IAM 没有批准这次登录，请重新登录。")
		return
	}
	grant, err := s.cfg.IAM.Exchange(r.Context(), query.Get("code"))
	if errors.Is(err, haieriam.ErrRejected) {
		s.message(w, r, http.StatusUnauthorized, "IAM 拒绝了这次登录", "请重新登录；若持续发生，请联系管理员。")
		return
	}
	if err != nil {
		slog.Error("IAM 登录失败", "error", err)
		s.message(w, r, http.StatusServiceUnavailable, "暂时无法登录", "当前连不上 IAM，请稍后重试。")
		return
	}
	secret, err := s.store.login(r.Context(), grant.Account, grant.DisplayName, s.cfg.IAMAdmin, s.cfg.SessionLifetime)
	if errors.Is(err, errDisabled) {
		s.store.audit(r.Context(), grant.Account, "登录被拒", "", "账号已停用")
		s.message(w, r, http.StatusForbidden, "账号已停用", "如需恢复，请联系管理员。")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if old := readCookie(r, portalCookie, "/", https); old != "" {
		if err := s.endSession(r.Context(), digest(old)); err != nil {
			slog.Error("清除旧会话失败", "error", err)
		}
	}
	s.store.audit(r.Context(), grant.Account, "登录", "", "")
	http.SetCookie(w, secureCookie(portalCookie, secret, "/", https, 0))
	http.Redirect(w, r, localPath(returnTo), http.StatusSeeOther)
}

// loginURL 產生帶返回位址的登入網址。
func loginURL(returnTo string) string {
	return "/login?" + url.Values{"returnTo": {returnTo}}.Encode()
}
