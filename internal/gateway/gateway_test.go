package gateway

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dbxgateway/internal/ctlapi"
)

// testConfig 建立不需外部服務的設定。
func testConfig() Config {
	return Config{workspaceScheme: "https", workspacePost: ".dbx.example.com", IdleTimeout: time.Minute, MasterKey: []byte("0123456789abcdef0123456789abcdef")}
}

// TestNewer 確認版本依數字比較，而不是依文字比較。
func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"0.6.100", "0.6.84", true}, {"0.10.0", "0.9.9", true}, {"0.6.84", "0.6.84", false}, {"0.6.83", "0.6.84", false}} {
		if newer(c.a, c.b) != c.want {
			t.Errorf("newer(%s,%s)", c.a, c.b)
		}
	}
}

// TestLocalPath 確認登入後不會被導向其他網站。
func TestLocalPath(t *testing.T) {
	for in, want := range map[string]string{"/a?b=1": "/a?b=1", "//evil.com": "/", "https://evil.com": "/", `/\evil.com`: "/", "": "/", "/login": "/"} {
		if got := localPath(in); got != want {
			t.Errorf("localPath(%q)=%q", in, got)
		}
	}
}

// TestHostAndOrigin 確認子網域解析與跨工作區來源檢查。
func TestHostAndOrigin(t *testing.T) {
	c := testConfig()
	if slug, ok := c.slugFromHost("Wabc234.dbx.example.com"); !ok || slug != "wabc234" {
		t.Fatal("合法主机未通过")
	}
	for _, h := range []string{"a.b.dbx.example.com", "dbx.example.com", "wabc234.dbx.example.com.evil.com"} {
		if _, ok := c.slugFromHost(h); ok {
			t.Errorf("不应接受 %s", h)
		}
	}
	s := &Server{cfg: c}
	for _, x := range []struct {
		origin, site string
		want         bool
	}{{"https://wabc234.dbx.example.com", "", true}, {"https://other.dbx.example.com", "", false}, {"null", "", false}, {"", "same-site", false}, {"", "same-origin", true}} {
		r := httptest.NewRequest("POST", "/api/x", nil)
		if x.origin != "" {
			r.Header.Set("Origin", x.origin)
		}
		if x.site != "" {
			r.Header.Set("Sec-Fetch-Site", x.site)
		}
		if s.sameOrigin(r, "wabc234") != x.want {
			t.Errorf("来源 %q %q", x.origin, x.site)
		}
	}
}

// TestPassive 確認備份輪詢不算活動、備份操作算活動，且請求內容仍完整。
func TestPassive(t *testing.T) {
	for body, want := range map[string]bool{`{"action":"snapshot"}`: true, `{"action":"run","id":"x"}`: false, `bad`: false} {
		r := httptest.NewRequest("POST", "/api/database-backups", strings.NewReader(body))
		if isPassive(r) != want {
			t.Errorf("判断错误：%s", body)
		}
		if rest, _ := io.ReadAll(r.Body); string(rest) != body {
			t.Errorf("内容被改动：%q", rest)
		}
	}
}

// TestIdle 確認進行中的請求與背景 CPU 都會阻止閒置停止，且各工作區密碼不同。
func TestIdle(t *testing.T) {
	m := newManager(testConfig(), nil)
	old := time.Now().Add(-time.Hour)
	m.active["w"] = old
	if !m.idle("w") {
		t.Fatal("应为闲置")
	}
	end := m.begin("w")
	m.active["w"] = old
	if m.idle("w") {
		t.Fatal("有请求时不应闲置")
	}
	end()
	m.active["w"] = old
	m.cpu["w"] = cpuSample{time.Now().Add(-10 * time.Second), 0}
	m.observe([]ctlapi.Container{{Slug: "w", Running: true, CPUNanos: 5e9}})
	if m.idle("w") {
		t.Fatal("CPU 持续工作时不应闲置")
	}
	if m.password("a") == m.password("b") {
		t.Fatal("密码重复")
	}
}

// TestLegacyText 確認舊的系統文字會轉為簡體，用戶填寫的內容不變。
func TestLegacyText(t *testing.T) {
	if legacyText("核准申請") != "批准申请" || legacyText("查詢資料庫") != "查詢資料庫" {
		t.Error("舊紀錄轉換錯誤")
	}
}

// TestPages 以完整資料產生每個頁面，確認範本欄位正確，並涵蓋有權限、無權限與已停用等分支。
func TestPages(t *testing.T) {
	now := time.Now()
	admin := user{ID: 1, Account: "admin", Admin: true, Granted: true, CSRF: "c"}
	ws := &workspace{Slug: "wabc", Version: "0.6.83", Mode: "always", Hold: true}
	data := adminData{Pending: []accessRequest{{ID: 7, Account: "bob", Purpose: "<b>查询</b>", CreatedAt: now}}, Awaiting: 1, Paused: "检查失败", Approved: "0.6.84", Latest: "0.6.85", HasNew: true,
		Job:   publishJob{Version: "0.6.85", Message: "通过"},
		Users: []adminUser{{user: admin}, {user: user{ID: 2, Account: "bob", Granted: true}, Workspace: ws, Running: true, Behind: true, LastActive: &now, Points: []restorePoint{{ID: 3, Number: 1, Version: "0.6.82", CreatedAt: now}}}, {user: user{ID: 4, Account: "eve", Disabled: true}}},
		Audit: []auditRow{{At: now, Actor: "admin", Action: "登录"}}}
	render := func(name string, v view) string {
		w := httptest.NewRecorder()
		(&Server{}).render(w, 200, name, v)
		if w.Code != 200 {
			t.Fatalf("%s 无法产生", name)
		}
		return w.Body.String()
	}
	for path, p := range adminPages {
		page := render(p.Template, view{Title: p.Title, Nav: p.Nav, Awaiting: 1, User: &admin, Data: data})
		if !strings.Contains(page, `href="`+path+`" aria-current="page"`) || strings.Contains(page, "<b>") {
			t.Errorf("%s 导航位置或文字转义错误", path)
		}
	}
	for status, want := range map[string]string{"pending": "等待审批", "rejected": "上次申请未通过", "approved": "使用权限已被收回"} {
		guest := user{ID: 5, Account: "g"}
		if page := render("home.html", view{User: &guest, Data: homeData{Request: &accessRequest{Status: status}}}); !strings.Contains(page, want) || strings.Contains(page, "进入 DBX") {
			t.Errorf("首页状态 %s 显示错误", status)
		}
	}
	if page := render("home.html", view{User: &admin, Data: homeData{}}); !strings.Contains(page, "进入 DBX") || strings.Contains(page, `action="/request"`) {
		t.Error("有权限的首页应只有入口，不应出现申请表单")
	}
	for want, d := range map[string]adminData{"切换到 0.6.85": data, "已是最新版本": {Approved: "0.6.85", Latest: "0.6.85"}, "正在切换到 0.6.85": {HasNew: true, Latest: "0.6.85", Job: publishJob{Version: "0.6.85", Running: true}}} {
		page := render("admin_releases.html", view{User: &admin, Data: d})
		if !strings.Contains(page, want) || strings.Contains(page, `placeholder=`) || strings.Contains(page, `action="/admin/publish"`) != (d.HasNew && !d.Job.Running) {
			t.Errorf("版本頁未正確顯示：%s", want)
		}
	}
	render("waiting.html", view{User: &admin, Problem: "逾时"})
	render("signin.html", view{Data: "/login"})
	render("message.html", view{})
}
