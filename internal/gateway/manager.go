package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"dbxgateway/internal/ctlapi"
)

const (
	dbxCookie   = "dbx_session"
	wakeTimeout = 90 * time.Second
	busyCPU     = 0.05 // 超過單核心 5% 視為仍有背景工作
)

// instance 是已通過健康檢查的容器位址（含工作區網址前綴），以及閘道代為登入取得的 DBX 會話。
type instance struct {
	base   *url.URL
	cookie string
}

// cpuSample 保存上次讀到的累計 CPU 時間。
type cpuSample struct {
	at    time.Time
	nanos uint64
}

// manager 管理容器喚醒、閒置停止、版本更新與還原。
// 逐工作區鎖保存在記憶體，因此閘道只能執行一個實例。
type manager struct {
	cfg   Config
	store *store
	ctl   *control
	http  *http.Client
	locks sync.Map

	mu       sync.Mutex
	live     map[string]*instance
	active   map[string]time.Time
	inflight map[string]int
	waking   map[string]bool
	problems map[string]string
	running  map[string]bool
	cpu      map[string]cpuSample
	job      publishJob
}

// newManager 建立管理器。
func newManager(cfg Config, st *store) *manager {
	return &manager{cfg: cfg, store: st, ctl: &control{base: cfg.ControllerURL, token: cfg.ControllerToken},
		http: &http.Client{Timeout: 15 * time.Second}, live: map[string]*instance{}, active: map[string]time.Time{},
		inflight: map[string]int{}, waking: map[string]bool{}, problems: map[string]string{}, running: map[string]bool{}, cpu: map[string]cpuSample{}}
}

// workspaceLock 取得逐工作區鎖。
func (m *manager) workspaceLock(slug string) *sync.Mutex {
	v, _ := m.locks.LoadOrStore(slug, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// password 由主密鑰推導 DBX 內部密碼。每個工作區不同，資料庫與頁面都不保存或顯示。
// 即使 Docker 網路沒有互相隔離，其他用戶的容器也無法直接登入這個 DBX。
func (m *manager) password(slug string) string {
	h := hmac.New(sha256.New, m.cfg.MasterKey)
	h.Write([]byte("dbx-password/v1/" + slug))
	return hex.EncodeToString(h.Sum(nil))
}

// begin 記錄一個有效操作，回傳的函式在請求結束時呼叫。
func (m *manager) begin(slug string) func() {
	m.mu.Lock()
	m.active[slug] = time.Now()
	m.inflight[slug]++
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		m.active[slug] = time.Now()
		m.inflight[slug]--
		m.mu.Unlock()
	}
}

// current 回傳可立即使用的容器；尚未喚醒時為 nil。
func (m *manager) current(slug string) *instance {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.live[slug]
}

// forget 在連線失敗或 DBX 會話失效時清除快取，只清除呼叫方看到的那個實例。
func (m *manager) forget(slug string, seen *instance) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.live[slug] == seen {
		delete(m.live, slug)
	}
}

// wake 確保工作區可用。同時到達的請求共用一次啟動。
func (m *manager) wake(ctx context.Context, slug string) (*instance, error) {
	if in := m.current(slug); in != nil {
		return in, nil
	}
	lock := m.workspaceLock(slug)
	lock.Lock()
	defer lock.Unlock()
	if in := m.current(slug); in != nil {
		return in, nil
	}
	w, err := m.store.workspaceBySlug(ctx, slug)
	if err != nil {
		return nil, err
	}
	if !w.Allowed {
		return nil, errors.New("使用权限已失效")
	}
	return m.startLocked(ctx, w)
}

// startLocked 啟動並登記容器，呼叫方必須持有工作區鎖。
func (m *manager) startLocked(ctx context.Context, w workspace) (*instance, error) {
	in, err := m.launch(ctx, w)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.problems[w.Slug] = err.Error()
		return nil, err
	}
	delete(m.problems, w.Slug)
	m.live[w.Slug], m.active[w.Slug], m.running[w.Slug] = in, time.Now(), true
	return in, nil
}

// wakeInBackground 供等待頁使用：觸發喚醒並立即返回目前狀態。
func (m *manager) wakeInBackground(slug string) (ready bool, problem string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.live[slug] != nil {
		return true, ""
	}
	if m.waking[slug] {
		return false, ""
	}
	if problem = m.problems[slug]; problem != "" {
		delete(m.problems, slug) // 顯示一次錯誤，重新整理即可重試。
		return false, problem
	}
	m.waking[slug] = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), wakeTimeout)
		defer cancel()
		_, err := m.wake(ctx, slug)
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.waking, slug)
		if err != nil {
			slog.Error("唤醒工作区失败", "workspace", slug, "error", err)
			m.problems[slug] = "工作区未能启动"
		}
	}()
	return false, ""
}

// launch 啟動容器、等待 DBX 回應，再以內部密碼登入。
func (m *manager) launch(ctx context.Context, w workspace) (*instance, error) {
	var out ctlapi.EnsureResponse
	err := m.ctl.call(ctx, "POST", "/v1/workspaces/"+w.Slug+"/ensure", ctlapi.EnsureRequest{
		Image: w.Image, Volume: w.Volume, Subnet: w.Subnet, Password: m.password(w.Slug)}, &out)
	if err != nil {
		return nil, err
	}
	in := &instance{base: &url.URL{Scheme: "http", Host: out.Address, Path: ctlapi.BasePath(w.Slug)}}
	deadline := time.Now().Add(60 * time.Second)
	for {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		code, _, err := m.dbx(probe, in, "GET", "/api/auth/check", nil)
		cancel()
		if err == nil && code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, fmt.Errorf("DBX 未在期限内就绪: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	body, _ := json.Marshal(map[string]string{"password": m.password(w.Slug)})
	req, err := http.NewRequestWithContext(ctx, "POST", in.base.String()+"/api/auth/login", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := m.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	for _, c := range res.Cookies() {
		if c.Name == dbxCookie && c.Value != "" && res.StatusCode == http.StatusOK {
			in.cookie = c.Value
			return in, nil
		}
	}
	return nil, fmt.Errorf("DBX 内部登录失败，状态码 %d", res.StatusCode)
}

// dbx 以內部會話呼叫 DBX API，回傳狀態碼與有限長度的內容。
func (m *manager) dbx(ctx context.Context, in *instance, method, path string, payload any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		data, _ := json.Marshal(payload)
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, in.base.String()+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if in.cookie != "" {
		req.AddCookie(&http.Cookie{Name: dbxCookie, Value: in.cookie})
	}
	res, err := m.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	return res.StatusCode, data, err
}

// busy 檢查執行中的任務與定時備份。回應無法辨識時回傳錯誤，呼叫方不得停止容器。
func (m *manager) busy(ctx context.Context, in *instance) (string, error) {
	code, data, err := m.dbx(ctx, in, "GET", "/api/task-runs?status=running&limit=1", nil)
	var tasks struct {
		Items *[]json.RawMessage `json:"items"`
	}
	if err != nil || code != 200 || json.Unmarshal(data, &tasks) != nil || tasks.Items == nil {
		return "", fmt.Errorf("无法确认执行中的任务（状态码 %d）: %v", code, err)
	}
	if len(*tasks.Items) > 0 {
		return "有执行中的任务", nil
	}
	code, data, err = m.dbx(ctx, in, "POST", "/api/database-backups", map[string]string{"action": "snapshot"})
	var backups struct {
		Schedules *[]struct{ Enabled bool } `json:"schedules"`
		Runs      []struct{ Status string } `json:"runs"`
	}
	if err != nil || code != 200 || json.Unmarshal(data, &backups) != nil || backups.Schedules == nil {
		return "", fmt.Errorf("无法确认备份排程（状态码 %d）: %v", code, err)
	}
	for _, s := range *backups.Schedules {
		if s.Enabled {
			return "已启用定时备份", nil
		}
	}
	for _, r := range backups.Runs {
		if s := strings.ToLower(r.Status); s == "running" || s == "queued" || s == "pending" {
			return "有执行中的备份", nil
		}
	}
	return "", nil
}

// stopLocked 停止容器並保存最後活動時間，呼叫方必須持有工作區鎖。
func (m *manager) stopLocked(ctx context.Context, slug string) error {
	m.mu.Lock()
	delete(m.live, slug)    // 先移除位址，新請求會等待鎖後重新喚醒。
	m.running[slug] = false // 停止期間的背景請求不得把容器重新喚醒。
	last := m.active[slug]
	m.mu.Unlock()
	if err := m.ctl.call(ctx, "POST", "/v1/workspaces/"+slug+"/stop", nil, nil); err != nil {
		m.mu.Lock()
		m.running[slug] = true
		m.mu.Unlock()
		return err
	}
	m.mu.Lock()
	delete(m.cpu, slug)
	m.mu.Unlock()
	if !last.IsZero() {
		_, err := m.store.db.Exec(ctx, `UPDATE workspaces SET last_active_at=$2 WHERE slug=$1`, slug, last)
		return err
	}
	return nil
}

// isRunning 回報最近一次得知的容器運行狀態。
func (m *manager) isRunning(slug string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running[slug]
}

// stop 由管理操作呼叫，立即停止容器。
func (m *manager) stop(ctx context.Context, slug string) error {
	lock := m.workspaceLock(slug)
	lock.Lock()
	defer lock.Unlock()
	return m.stopLocked(ctx, slug)
}

// idle 判斷是否已超過閒置時間且沒有進行中的請求。
func (m *manager) idle(slug string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inflight[slug] == 0 && time.Since(m.active[slug]) >= m.cfg.IdleTimeout
}

// observe 合併容器清單。閘道重啟後首次看到的運行中容器從現在開始計算閒置；CPU 持續工作也算活動。
func (m *manager) observe(list []ctlapi.Container) map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now, running := time.Now(), map[string]bool{}
	for _, c := range list {
		if !c.Running {
			continue
		}
		running[c.Slug] = true
		if _, ok := m.active[c.Slug]; !ok {
			m.active[c.Slug] = now
		}
		if prev, ok := m.cpu[c.Slug]; ok && c.CPUNanos > prev.nanos &&
			float64(c.CPUNanos-prev.nanos)/float64(now.Sub(prev.at)) > busyCPU {
			m.active[c.Slug] = now
		}
		m.cpu[c.Slug] = cpuSample{now, c.CPUNanos}
	}
	for slug := range m.live {
		if !running[slug] {
			delete(m.live, slug)
		}
	}
	m.running = running
	return running
}

// loop 定期收斂狀態：停止閒置或失去權限的容器、維持常駐容器，並在不影響使用者時更新版本。
func (m *manager) loop(ctx context.Context) {
	ticker := time.NewTicker(min(15*time.Second, m.cfg.IdleTimeout/2))
	defer ticker.Stop()
	for {
		if err := m.reconcile(ctx); err != nil && ctx.Err() == nil {
			slog.Error("工作区巡检失败", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// reconcile 執行一次巡檢。單一工作區失敗不影響其他工作區；每輪最多更新一個，降低同時失敗的範圍。
func (m *manager) reconcile(ctx context.Context) error {
	var list []ctlapi.Container
	if err := m.ctl.call(ctx, "GET", "/v1/workspaces", nil, &list); err != nil {
		return err
	}
	running := m.observe(list)
	all, err := m.store.workspaces(ctx)
	if err != nil {
		return err
	}
	target, err := m.rollout(ctx)
	if err != nil {
		return err
	}
	upgraded := false
	for _, w := range all {
		lock := m.workspaceLock(w.Slug)
		if !lock.TryLock() {
			continue
		}
		func() {
			defer lock.Unlock()
			if running[w.Slug] && (!w.Allowed || m.idle(w.Slug)) {
				if w.Allowed {
					if quiet := m.quietLocked(ctx, w); !quiet {
						return
					}
				}
				if !w.Allowed || w.Mode == "ondemand" {
					if err := m.stopLocked(ctx, w.Slug); err != nil {
						slog.Error("停止工作区失败", "workspace", w.Slug, "error", err)
						return
					}
					slog.Info("已停止工作区", "workspace", w.Slug, "allowed", w.Allowed)
					running[w.Slug] = false
				}
			} else if running[w.Slug] {
				return
			}
			if target != "" && !upgraded && !w.Hold && newer(target, w.Version) {
				upgraded = true
				if err := m.upgradeLocked(ctx, w, target, "系统"); err != nil {
					slog.Error("更新工作区失败", "workspace", w.Slug, "error", err)
				}
				return
			}
			if w.Mode == "always" && w.Allowed && !running[w.Slug] {
				if _, err := m.startLocked(ctx, w); err != nil {
					slog.Error("启动常驻工作区失败", "workspace", w.Slug, "error", err)
				}
			}
		}()
	}
	return nil
}

// quietLocked 停止前的最後確認。無法確認時保守地視為忙碌，並延後一個閒置週期再查。
func (m *manager) quietLocked(ctx context.Context, w workspace) bool {
	in := m.current(w.Slug)
	var err error
	if in == nil {
		if in, err = m.launch(ctx, w); err != nil {
			slog.Error("停止前检查失败", "workspace", w.Slug, "error", err)
			return false
		}
	}
	reason, err := m.busy(ctx, in)
	if err == nil && reason == "" {
		return true
	}
	slog.Info("工作区暂不停止", "workspace", w.Slug, "reason", reason, "error", err)
	m.mu.Lock()
	m.active[w.Slug] = time.Now()
	m.mu.Unlock()
	return false
}

// activity 回傳工作區是否運行中與最後活動時間。記憶體中的時間較新，沒有時才用資料庫的紀錄。
func (m *manager) activity(ws workspace) (bool, *time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.active[ws.Slug]; ok {
		return m.running[ws.Slug], &t
	}
	return m.running[ws.Slug], ws.LastActive
}
