package gateway

import (
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

//go:embed web
var webFiles embed.FS

// templates 在啟動時解析，格式錯誤會立即停止程式。
var templates = template.Must(template.New("").Funcs(template.FuncMap{
	"time": func(v any) string {
		switch t := v.(type) {
		case time.Time:
			return t.In(displayZone).Format("2006-01-02 15:04")
		case *time.Time:
			if t != nil {
				return t.In(displayZone).Format("2006-01-02 15:04")
			}
		}
		return "—"
	},
	"initial": initial, "tint": tint, "tone": tone,
}).ParseFS(webFiles, "web/*.html"))

var displayZone = time.FixedZone("UTC+8", 8*3600)

// initial 取名稱第一個字作為頭像文字，英文轉為大寫。
func initial(name string) string {
	r, _ := utf8.DecodeRuneInString(name)
	if r == utf8.RuneError {
		return "?"
	}
	return strings.ToUpper(string(r))
}

// tint 依帳號算出 0 至 4 的固定色號，讓同一人在各頁的頭像顏色一致。
func tint(account string) int {
	sum := 0
	for _, b := range []byte(account) {
		sum = sum*31%997 + int(b)
	}
	return sum % 5
}

// legacyLabels 對應改為簡體介面之前寫入的系統文字。只在顯示時轉換，資料庫保留原始紀錄。
var legacyLabels = map[string]string{
	"系統": "系统", "登入": "登录", "登入被拒": "登录被拒", "申請權限": "申请权限", "核准申請": "批准申请", "拒絕申請": "拒绝申请",
	"收回權限": "收回权限", "停用帳號": "停用账号", "啟用帳號": "启用账号", "設為管理員": "设为管理员", "變更運行方式": "变更运行方式",
	"停止工作區": "停止工作区", "還原工作區": "还原工作区", "恢復跟隨更新": "恢复跟随更新", "恢復更新": "恢复更新", "準備版本": "准备版本",
	"更新失敗": "更新失败", "已通過試運行並核准": "已通过试运行并批准", "依部署設定": "按部署配置",
}

// legacyText 轉換完全相符的舊系統文字；用戶自己填寫的內容一律原樣顯示。
func legacyText(s string) string {
	if v, ok := legacyLabels[s]; ok {
		return v
	}
	return s
}

// tone 依操作名稱決定紀錄的標籤色：放行為 ok，限制為 bad，其他為一般。
func tone(action string) string {
	switch action {
	case "批准申请", "启用账号", "恢复更新", "更新完成", "设为管理员":
		return "ok"
	case "拒绝申请", "收回权限", "停用账号", "登录被拒", "停止工作区", "更新失败":
		return "bad"
	}
	return ""
}

// notices 是操作後顯示的固定訊息；網址只帶代碼，避免他人以連結注入文字。
var notices = map[string]string{
	"ticket": "进入工作区的链接已过期，请再按一次“进入 DBX”。", "requested": "申请已提交。", "withdrawn": "申请已撤回。",
	"done": "操作已完成。", "publishing": "正在准备新版本，完成后会显示结果。",
	"approve": "已批准申请。", "reject": "已拒绝申请。", "revoke": "已收回权限。", "disable": "已停用账号。", "enable": "已启用账号。",
	"mode": "已保存运行方式。", "stop": "已停止工作区。", "upgrade": "已更新工作区。", "restore": "已还原工作区。",
	"follow": "已恢复跟随更新。", "resume": "已恢复更新，稍后会自动重试。", "check": "已获取官方最新版本。",
}

// adminPages 對應管理網址與頁面。每頁只處理一件事，Nav 用來標示導覽列的目前位置。
var adminPages = map[string]struct{ Nav, Title, Template string }{
	"/admin":          {"approvals", "审批", "admin_approvals.html"},
	"/admin/users":    {"users", "用户", "admin_users.html"},
	"/admin/releases": {"releases", "版本", "admin_releases.html"},
	"/admin/log":      {"log", "记录", "admin_log.html"},
}

// adminHome 回傳管理操作完成後應返回的頁面，讓管理員留在原本的工作情境。
func adminHome(action string) string {
	switch action {
	case "approve", "reject":
		return "/admin"
	case "publish", "resume", "check":
		return "/admin/releases"
	}
	return "/admin/users"
}

// view 是所有頁面共用的資料。
type view struct {
	Title, Heading, Text, Notice, Problem, Refresh string
	Nav                                            string // 導覽列目前所在的頁面
	Awaiting                                       int    // 導覽列「審批」旁的待處理數，只有管理員看得到
	User                                           *user
	Data                                           any
}

// render 先完整產生頁面再輸出，避免半途出錯時送出殘缺內容。
func (s *Server) render(w http.ResponseWriter, code int, name string, v view) {
	var b bytes.Buffer
	if err := templates.ExecuteTemplate(&b, name, v); err != nil {
		slog.Error("生成页面失败", "page", name, "error", err)
		http.Error(w, "页面暂时无法显示", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(b.Bytes())
}

// message 顯示單一訊息頁。
func (s *Server) message(w http.ResponseWriter, _ *http.Request, code int, heading, text string) {
	s.render(w, code, "message.html", view{Title: heading, Heading: heading, Text: text})
}

// fail 記錄內部錯誤，頁面不顯示細節。
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("请求处理失败", "path", r.URL.Path, "error", err)
	s.message(w, r, http.StatusInternalServerError, "暂时无法完成", "系统发生错误，请稍后重试。")
}

// servePortal 處理入口頁、登入、申請與管理功能。
func (s *Server) servePortal(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self' data:; script-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'")
	if r.Method == http.MethodGet {
		switch {
		case strings.HasPrefix(r.URL.Path, "/assets/"):
			sub, _ := fs.Sub(webFiles, "web/assets")
			h.Set("Cache-Control", "no-cache")
			http.StripPrefix("/assets/", http.FileServerFS(sub)).ServeHTTP(w, r)
			return
		case r.URL.Path == "/login":
			s.beginLogin(w, r)
			return
		case r.URL.Path == callbackPath:
			s.completeLogin(w, r)
			return
		case r.URL.Path == "/signed-out":
			s.render(w, 200, "signin.html", view{Title: "已退出登录", Heading: "已退出登录", Text: "你的 DBX 工作区会话已结束。公司 IAM 可能仍保持登录状态。", Data: loginURL("/")})
			return
		}
	}
	u, err := s.store.portalUser(r.Context(), readCookie(r, portalCookie, s.cfg.Portal.Scheme == "https"))
	if errors.Is(err, pgx.ErrNoRows) {
		if r.URL.Path == "/enter/status" {
			apiError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "请重新登录")
		} else if r.URL.Path == "/enter" && r.Method == http.MethodGet {
			http.Redirect(w, r, loginURL(r.URL.RequestURI()), http.StatusSeeOther)
		} else {
			back := "/"
			if r.Method == http.MethodGet {
				back = r.URL.RequestURI()
			}
			s.render(w, 200, "signin.html", view{Title: "登录", Heading: "DBX 工作区", Text: "使用公司账号登录。首次使用需要申请权限。", Data: loginURL(back)})
		}
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if r.Method == http.MethodPost {
		s.postPortal(w, r, u)
		return
	}
	if r.Method != http.MethodGet {
		s.message(w, r, http.StatusMethodNotAllowed, "不支持此操作", "")
		return
	}
	switch r.URL.Path {
	case "/":
		s.home(w, r, u)
	case "/enter":
		s.enter(w, r, u)
	case "/enter/status":
		s.enterStatus(w, r, u)
	default:
		if _, ok := adminPages[r.URL.Path]; ok {
			if !u.Admin {
				s.message(w, r, http.StatusForbidden, "没有管理权限", "请使用管理员账号登录。")
				return
			}
			s.admin(w, r, u)
			return
		}
		s.message(w, r, http.StatusNotFound, "找不到页面", "请返回首页。")
	}
}

// homeData 是用戶首頁需要的資料。
type homeData struct {
	Request     *accessRequest
	Version     string
	HasInstance bool
	Running     bool
	LastActive  *time.Time
}

// accessRequest 是一筆使用權限申請。
type accessRequest struct {
	ID        int64
	Purpose   string
	Status    string
	Note      string
	CreatedAt time.Time
	Account   string
	Name      string
}

const requestSelect = `SELECT r.id,r.purpose,r.status,r.decision_note,r.created_at,u.account,u.display_name
	FROM access_requests r JOIN users u ON u.id=r.user_id `

// home 顯示最近一次申請與工作區狀態。
func (s *Server) home(w http.ResponseWriter, r *http.Request, u user) {
	var data homeData
	rows, err := s.store.db.Query(r.Context(), requestSelect+`WHERE r.user_id=$1 ORDER BY r.id DESC LIMIT 1`, u.ID)
	if err == nil {
		var list []accessRequest
		if list, err = pgx.CollectRows(rows, pgx.RowToStructByPos[accessRequest]); err == nil && len(list) > 0 {
			data.Request = &list[0]
		}
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if ws, err := s.store.workspaceByUser(r.Context(), u.ID); err == nil {
		data.HasInstance, data.Version = true, ws.Version
		data.Running, data.LastActive = s.m.activity(ws)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		s.fail(w, r, err)
		return
	}
	awaiting := 0
	if u.Admin { // 管理員在首頁也能看到待審批數，不必特地進管理頁查看。
		if err := s.store.db.QueryRow(r.Context(), `SELECT count(*) FROM access_requests WHERE status='pending'`).Scan(&awaiting); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	s.render(w, 200, "home.html", view{Title: "我的工作区", Nav: "home", Awaiting: awaiting, User: &u, Notice: notices[r.URL.Query().Get("notice")], Data: data})
}

// entry 核對工作區歸屬與權限，供等待頁及狀態查詢共用。
func (s *Server) entry(ctx context.Context, u user, slug string) (workspace, error) {
	ws, err := s.store.workspaceBySlug(ctx, slug)
	if err != nil {
		return ws, err
	}
	if ws.UserID != u.ID {
		return ws, pgx.ErrNoRows
	}
	return ws, nil
}

// enter 等待容器就緒，再簽發一分鐘有效的一次性票據。
func (s *Server) enter(w http.ResponseWriter, r *http.Request, u user) {
	q := r.URL.Query()
	ws, err := s.entry(r.Context(), u, q.Get("workspace"))
	if errors.Is(err, pgx.ErrNoRows) {
		s.message(w, r, http.StatusForbidden, "这不是你的工作区", "请返回首页，从自己的入口进入。")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !u.Allowed() {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if len(q.Get("nonce")) != 64 {
		http.Redirect(w, r, s.cfg.workspaceURL(ws.Slug, "/"), http.StatusSeeOther)
		return
	}
	ready, problem := s.m.wakeInBackground(ws.Slug)
	if !ready {
		s.render(w, 200, "waiting.html", view{Title: "正在准备工作区", User: &u, Problem: problem, Data: "/enter/status?workspace=" + url.QueryEscape(ws.Slug)})
		return
	}
	ticket := randomToken()
	_, err = s.store.db.Exec(r.Context(), `WITH expired AS (DELETE FROM tickets WHERE expires_at<=now())
		INSERT INTO tickets VALUES ($1,$2,$3,$4,$5,now()+interval '1 minute')`, digest(ticket), q.Get("nonce"), u.Digest, ws.ID, localPath(q.Get("path")))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, s.cfg.workspaceURL(ws.Slug, enterPath+"?ticket="+ticket), http.StatusSeeOther)
}

// enterStatus 供等待頁輪詢。
func (s *Server) enterStatus(w http.ResponseWriter, r *http.Request, u user) {
	ws, err := s.entry(r.Context(), u, r.URL.Query().Get("workspace"))
	if err != nil || !u.Allowed() {
		apiError(w, http.StatusForbidden, "FORBIDDEN", "无法进入此工作区")
		return
	}
	s.m.mu.Lock()
	done := s.m.live[ws.Slug] != nil || s.m.problems[ws.Slug] != ""
	s.m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"done": done})
}

// adminData 是管理頁資料。
type adminData struct {
	Pending                            []accessRequest
	Decided                            []accessRequest // 最近處理的申請，CreatedAt 為處理時間
	Releases                           []releaseRow
	Users                              []adminUser
	Audit                              []auditRow
	Approved, Latest, Paused           string
	Job                                publishJob
	CheckedAt                          *time.Time // 最近一次查詢官方版本的時間
	HasNew                             bool
	Members, Running, Behind, Awaiting int
}

// adminUser 是管理頁的一位用戶及其工作區。
type adminUser struct {
	user
	Workspace  *workspace
	Running    bool
	Behind     bool
	LastActive *time.Time
	Points     []restorePoint
}

// restorePoint 是可切回的資料代。
type restorePoint struct {
	ID        int64
	Number    int
	Version   string
	CreatedAt time.Time
}

// releaseRow 是一個曾經準備過的 DBX 版本。
type releaseRow struct {
	Version, Status string
	CreatedAt       time.Time
}

// auditRow 是一筆操作紀錄。
type auditRow struct {
	At                                       time.Time
	Actor, ActorName, Action, Target, Detail string // Target 為工作區時換成所屬帳號，方便辨認
}

// admin 依網址顯示審批、用戶、版本或紀錄頁。呼叫前須確認網址存在於 adminPages 且用戶為管理員。
func (s *Server) admin(w http.ResponseWriter, r *http.Request, u user) {
	data, err := s.adminData(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	page := adminPages[r.URL.Path]
	v := view{Title: page.Title, Nav: page.Nav, Awaiting: data.Awaiting, User: &u, Notice: notices[r.URL.Query().Get("notice")], Data: data}
	if data.Job.Running && page.Nav == "releases" { // 只刷新版本頁，避免打斷其他頁正在填寫的內容。
		v.Refresh = "3"
	}
	s.render(w, 200, page.Template, v)
}

// adminData 讀取管理頁資料，並合併記憶體中的容器狀態。
func (s *Server) adminData(ctx context.Context) (d adminData, err error) {
	rows, err := s.store.db.Query(ctx, requestSelect+`WHERE r.status='pending' ORDER BY r.id`)
	if err != nil {
		return d, err
	}
	if d.Pending, err = pgx.CollectRows(rows, pgx.RowToStructByPos[accessRequest]); err != nil {
		return d, err
	}
	d.Awaiting = len(d.Pending)
	if rows, err = s.store.db.Query(ctx, `SELECT r.id,r.purpose,r.status,r.decision_note,r.decided_at,u.account,u.display_name
		FROM access_requests r JOIN users u ON u.id=r.user_id WHERE r.status IN ('approved','rejected') AND r.decided_at IS NOT NULL ORDER BY r.decided_at DESC LIMIT 6`); err != nil {
		return d, err
	}
	if d.Decided, err = pgx.CollectRows(rows, pgx.RowToStructByPos[accessRequest]); err != nil {
		return d, err
	}
	if rows, err = s.store.db.Query(ctx, `SELECT version,status,created_at FROM releases ORDER BY created_at DESC LIMIT 8`); err != nil {
		return d, err
	}
	if d.Releases, err = pgx.CollectRows(rows, pgx.RowToStructByPos[releaseRow]); err != nil {
		return d, err
	}
	for key, target := range map[string]*string{"approved_version": &d.Approved, "latest_version": &d.Latest, "rollout_paused": &d.Paused} {
		if *target, err = s.store.setting(ctx, key); err != nil {
			return d, err
		}
	}
	checked, err := s.store.setting(ctx, "latest_checked_at")
	if err != nil {
		return d, err
	}
	if t, err := time.Parse(time.RFC3339, checked); err == nil {
		d.CheckedAt = &t
	}
	d.HasNew = d.Latest != "" && d.Approved != "" && newer(d.Latest, d.Approved)
	d.Job = s.m.jobState()
	all, err := s.store.workspaces(ctx)
	if err != nil {
		return d, err
	}
	byUser := map[int64]*workspace{}
	for i := range all {
		byUser[all[i].UserID] = &all[i]
	}
	points := map[int64][]restorePoint{}
	if rows, err = s.store.db.Query(ctx, `SELECT workspace_id,id,number,version,created_at FROM generations WHERE state='superseded' ORDER BY number DESC`); err != nil {
		return d, err
	}
	var wsID int64
	var p restorePoint
	if _, err = pgx.ForEachRow(rows, []any{&wsID, &p.ID, &p.Number, &p.Version, &p.CreatedAt}, func() error {
		points[wsID] = append(points[wsID], p)
		return nil
	}); err != nil {
		return d, err
	}
	if rows, err = s.store.db.Query(ctx, `SELECT id,account,display_name,is_admin,disabled,granted FROM users ORDER BY id`); err != nil {
		return d, err
	}
	var one user
	_, err = pgx.ForEachRow(rows, []any{&one.ID, &one.Account, &one.DisplayName, &one.Admin, &one.Disabled, &one.Granted}, func() error {
		row := adminUser{user: one, Workspace: byUser[one.ID]}
		if row.Workspace != nil {
			row.Points = points[row.Workspace.ID]
			row.Behind = newer(d.Approved, row.Workspace.Version)
			row.Running, row.LastActive = s.m.activity(*row.Workspace)
		}
		if row.Allowed() {
			d.Members++
		}
		if row.Running {
			d.Running++
		}
		if row.Behind && !row.Workspace.Hold { // 停留在還原版本的工作區不會自動更新，不計入等待。
			d.Behind++
		}
		d.Users = append(d.Users, row)
		return nil
	})
	if err != nil {
		return d, err
	}
	if rows, err = s.store.db.Query(ctx, `SELECT a.at,a.actor,coalesce(nullif(u.display_name,''),a.actor),a.action,coalesce(o.account,a.target),a.detail
		FROM audit_log a LEFT JOIN users u ON u.account=a.actor LEFT JOIN workspaces w ON w.slug=a.target LEFT JOIN users o ON o.id=w.user_id
		ORDER BY a.id DESC LIMIT 100`); err != nil {
		return d, err
	}
	d.Audit, err = pgx.CollectRows(rows, pgx.RowToStructByPos[auditRow])
	for i := range d.Audit {
		a := &d.Audit[i]
		a.ActorName, a.Action, a.Detail = legacyText(a.ActorName), legacyText(a.Action), legacyText(a.Detail)
	}
	return d, err
}

// userError 是可以直接顯示給操作者的錯誤。
type userError string

// Error 實作 error 介面。
func (e userError) Error() string { return string(e) }

// postPortal 驗證 CSRF 後執行操作。管理操作另需管理員身分。
func (s *Server) postPortal(w http.ResponseWriter, r *http.Request, u user) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if r.ParseForm() != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(u.CSRF)) != 1 {
		s.message(w, r, http.StatusForbidden, "页面已过期", "请返回上一页刷新后再试。")
		return
	}
	target, notice := "/", "done"
	var err error
	switch {
	case r.URL.Path == "/logout":
		if err = s.endSession(r.Context(), u.Digest); err == nil {
			http.SetCookie(w, secureCookie(portalCookie, "", s.cfg.Portal.Scheme == "https", -1))
			http.Redirect(w, r, "/signed-out", http.StatusSeeOther)
			return
		}
	case r.URL.Path == "/request":
		notice, err = "requested", s.requestAccess(r.Context(), u, r.PostForm)
	case r.URL.Path == "/request/withdraw":
		notice = "withdrawn"
		_, err = s.store.db.Exec(r.Context(), `UPDATE access_requests SET status='withdrawn',decided_at=now() WHERE user_id=$1 AND status='pending'`, u.ID)
	case r.URL.Path == "/open":
		if !u.Allowed() {
			err = userError("使用权限尚未批准或已被收回")
			break
		}
		var ws workspace
		if ws, err = s.store.createWorkspace(r.Context(), u.ID); err == nil {
			http.Redirect(w, r, s.cfg.workspaceURL(ws.Slug, "/"), http.StatusSeeOther)
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			err = userError("DBX 版本仍在准备中，请稍后再试")
		}
	case strings.HasPrefix(r.URL.Path, "/admin/"):
		if !u.Admin {
			s.message(w, r, http.StatusForbidden, "没有管理权限", "")
			return
		}
		action := strings.TrimPrefix(r.URL.Path, "/admin/")
		target = adminHome(action)
		notice, err = s.adminAction(r.Context(), u, action, r.PostForm)
		if _, ok := notices[action]; ok && notice == "done" { // 有專屬訊息時，明確說明完成了什麼。
			notice = action
		}
	default:
		s.message(w, r, http.StatusNotFound, "找不到操作", "")
		return
	}
	var ue userError
	if errors.As(err, &ue) {
		s.message(w, r, http.StatusBadRequest, "无法完成操作", ue.Error())
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, target+"?notice="+notice, http.StatusSeeOther)
}

// requestAccess 建立申請，申請人只需填寫用途。資料庫唯一索引保證同時只有一筆待審批。
func (s *Server) requestAccess(ctx context.Context, u user, form url.Values) error {
	if u.Allowed() { // 權限長期有效，不需要重複申請。
		return userError("你已有使用权限，不需要再次申请")
	}
	purpose := strings.TrimSpace(form.Get("purpose"))
	if n := utf8.RuneCountInString(purpose); n < 2 || n > 500 {
		return userError("请填写 2 至 500 个字的用途")
	}
	tag, err := s.store.db.Exec(ctx, `INSERT INTO access_requests (user_id,purpose) VALUES ($1,$2) ON CONFLICT DO NOTHING`, u.ID, purpose)
	if err == nil && tag.RowsAffected() == 0 {
		return userError("已有一条申请正在审批")
	}
	if err == nil {
		s.store.audit(ctx, u.Account, "申请权限", "", purpose)
	}
	return err
}

// adminAction 執行單一管理操作並留下紀錄。長時間操作不隨瀏覽器離開而中斷。
func (s *Server) adminAction(ctx context.Context, u user, action string, form url.Values) (string, error) {
	ctx = context.WithoutCancel(ctx)
	id, _ := strconv.ParseInt(form.Get("id"), 10, 64)
	slug := form.Get("workspace")
	log := func(name, target, detail string) { s.store.audit(ctx, u.Account, name, target, detail) }
	switch action {
	case "approve", "reject":
		return "done", s.decide(ctx, u, id, action == "approve", form)
	case "revoke", "disable", "enable":
		query := map[string]string{
			"revoke":  `UPDATE users SET granted=false WHERE id=$1 RETURNING account`,
			"disable": `UPDATE users SET disabled=true,granted=false WHERE id=$1 RETURNING account`,
			"enable":  `UPDATE users SET disabled=false WHERE id=$1 RETURNING account`}[action]
		if action == "disable" && id == u.ID {
			return "", userError("不能停用自己的账号")
		}
		var account string
		if err := s.store.db.QueryRow(ctx, query, id).Scan(&account); err != nil {
			return "", err
		}
		log(map[string]string{"revoke": "收回权限", "disable": "停用账号", "enable": "启用账号"}[action], account, "")
		if action == "enable" {
			return "done", nil
		}
		if action == "disable" {
			if _, err := s.store.db.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1`, id); err != nil {
				return "", err
			}
		}
		s.live.cancel(func(r liveRequest) bool { return r.user == id })
		if ws, err := s.store.workspaceByUser(ctx, id); err == nil {
			return "done", s.m.stop(ctx, ws.Slug)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		return "done", nil
	case "mode":
		mode := form.Get("mode")
		if mode != "ondemand" && mode != "always" {
			return "", userError("运行方式无效")
		}
		_, err := s.store.db.Exec(ctx, `UPDATE workspaces SET mode=$2 WHERE slug=$1`, slug, mode)
		log("变更运行方式", slug, map[string]string{"ondemand": "按需", "always": "常驻"}[mode])
		return "done", err
	case "stop":
		log("停止工作区", slug, "")
		return "done", s.m.stop(ctx, slug)
	case "upgrade":
		if err := s.m.upgradeNow(ctx, slug, u.Account); err != nil {
			return "", userError("更新未完成，已保留原版本：" + err.Error())
		}
		return "done", nil
	case "restore":
		if err := s.m.restore(ctx, slug, id); err != nil {
			return "", userError("还原未完成：" + err.Error())
		}
		log("还原工作区", slug, "第 "+form.Get("number")+" 代")
		return "done", nil
	case "follow":
		_, err := s.store.db.Exec(ctx, `UPDATE workspaces SET hold_updates=false WHERE slug=$1`, slug)
		log("恢复跟随更新", slug, "")
		return "done", err
	case "check": // 只查詢官方版本，不改變任何工作區，因此不寫入操作紀錄。
		if err := s.m.checkLatest(ctx); err != nil {
			slog.Error("检查 DBX 新版本失败", "error", err)
			return "", userError("暂时无法获取官方版本，请稍后重试")
		}
		return "done", nil
	case "publish":
		if err := s.m.publish(ctx, strings.TrimSpace(form.Get("version")), u.Account); err != nil {
			return "", userError(err.Error())
		}
		return "publishing", nil
	case "resume":
		_, err := s.store.db.Exec(ctx, `DELETE FROM settings WHERE key='rollout_paused'`)
		log("恢复更新", "", "")
		return "done", err
	}
	return "", userError("不支持此操作")
}

// decide 審批申請。只有仍在待審批的申請可以變更，避免兩位管理員重複處理。
func (s *Server) decide(ctx context.Context, u user, id int64, approve bool, form url.Values) error {
	note := strings.TrimSpace(form.Get("note"))
	if utf8.RuneCountInString(note) > 500 {
		return userError("说明不能超过 500 个字")
	}
	if !approve && note == "" {
		return userError("拒绝时请填写原因")
	}
	status, action := "rejected", "拒绝申请"
	if approve {
		status, action = "approved", "批准申请"
	}
	var account string
	err := pgx.BeginFunc(ctx, s.store.db, func(tx pgx.Tx) error {
		var userID int64
		err := tx.QueryRow(ctx, `UPDATE access_requests r SET status=$2,decided_by=$3,decision_note=$4,decided_at=now()
			FROM users u WHERE r.id=$1 AND r.status='pending' AND u.id=r.user_id AND NOT u.disabled RETURNING u.id,u.account`, id, status, u.ID, note).Scan(&userID, &account)
		if errors.Is(err, pgx.ErrNoRows) {
			return userError("这条申请已处理，或该账号已停用")
		}
		if err == nil && approve { // 核准後長期有效，直到管理員收回或停用帳號。
			_, err = tx.Exec(ctx, `UPDATE users SET granted=true WHERE id=$1`, userID)
		}
		return err
	})
	if err == nil {
		s.store.audit(ctx, u.Account, action, account, note)
	}
	return err
}
