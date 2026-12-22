package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dbxgateway/internal/ctlapi"
)

const (
	keepGenerations = 2 // 每個工作區保留的還原點數量
	trialSlug       = "trial"
)

// publishJob 是目前或最近一次版本準備工作的狀態，顯示在管理頁。
type publishJob struct {
	Version string
	Running bool
	Message string
}

// versionParts 把版本號拆成數字，供大小比較。
func versionParts(v string) (out [3]int) {
	for i, p := range strings.SplitN(v, ".", 3) {
		out[i], _ = strconv.Atoi(p)
	}
	return
}

// newer 判斷 a 是否比 b 新。
func newer(a, b string) bool {
	x, y := versionParts(a), versionParts(b)
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

// rollout 回傳可以推送的目標版本；更新暫停時回傳空字串。
func (m *manager) rollout(ctx context.Context) (string, error) {
	paused, err := m.store.setting(ctx, "rollout_paused")
	if err != nil || paused != "" {
		return "", err
	}
	return m.store.setting(ctx, "approved_version")
}

// jobState 讀取版本準備狀態。
func (m *manager) jobState() publishJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.job
}

// publish 在背景下載並試運行新版本，通過後才核准給用戶使用。不允許核准較舊的版本，因為舊版可能無法讀取新版資料。
func (m *manager) publish(ctx context.Context, version, actor string) error {
	if !ctlapi.VersionPattern.MatchString(version) {
		return errors.New("版本号无效，请重新检查更新")
	}
	approved, err := m.store.setting(ctx, "approved_version")
	if err != nil {
		return err
	}
	if approved != "" && !newer(version, approved) {
		return fmt.Errorf("当前已批准 %s，只能选择更新的版本。需要旧版时请使用工作区还原", approved)
	}
	m.mu.Lock()
	if m.job.Running {
		m.mu.Unlock()
		return errors.New("已有版本正在准备，请稍后再试")
	}
	m.job = publishJob{version, true, "正在下载镜像"}
	m.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		image, err := m.prepare(ctx, version)
		message := "已通过试运行并批准"
		if err == nil {
			err = pgx.BeginFunc(ctx, m.store.db, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `INSERT INTO releases (version,image,status,note) VALUES ($1,$2,'approved','')
					ON CONFLICT (version) DO UPDATE SET image=$2,status='approved',note='',created_at=now()`, version, image); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `DELETE FROM settings WHERE key='rollout_paused'`); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO settings VALUES ('approved_version',$1) ON CONFLICT (key) DO UPDATE SET value=$1`, version)
				return err
			})
		}
		if err != nil {
			message = "未通过：" + err.Error()
			slog.Error("版本准备失败", "version", version, "error", err)
		}
		m.store.audit(ctx, actor, "准备版本", version, message)
		m.mu.Lock()
		m.job = publishJob{version, false, message}
		m.mu.Unlock()
	}()
	return nil
}

// prepare 下載映像，並以全新的空白資料試運行。試運行容器與資料卷在結束後移除。
func (m *manager) prepare(ctx context.Context, version string) (string, error) {
	var pulled ctlapi.PullResponse
	if err := m.ctl.call(ctx, "POST", "/v1/images/pull", ctlapi.PullRequest{Version: version}, &pulled); err != nil {
		return "", err
	}
	m.mu.Lock()
	m.job.Message = "正在试运行"
	m.mu.Unlock()
	w := workspace{Slug: trialSlug, Image: pulled.Image, Version: version, Volume: volumeName(trialSlug, 1)}
	clean := func(ctx context.Context) error {
		if err := m.ctl.call(ctx, "POST", "/v1/workspaces/"+trialSlug+"/remove", nil, nil); err != nil {
			return err
		}
		return m.ctl.call(ctx, "DELETE", "/v1/volumes/"+w.Volume, nil, nil)
	}
	if err := clean(ctx); err != nil {
		return "", err
	}
	defer func() {
		if err := clean(context.WithoutCancel(ctx)); err != nil {
			slog.Error("清理试运行环境失败", "error", err)
		}
	}()
	in, err := m.launch(ctx, w)
	if err != nil {
		return "", err
	}
	return pulled.Image, m.verify(ctx, in, version)
}

// verify 檢查版本、連線清單與資料遷移狀態。
// 官方正式版映像可能由 beta 直接晉升，內部版本會帶 -beta 後綴，因此只比對主要版本號。
func (m *manager) verify(ctx context.Context, in *instance, version string) error {
	code, data, err := m.dbx(ctx, in, "GET", "/api/version", nil)
	var v struct{ Version string }
	if err != nil || code != 200 || json.Unmarshal(data, &v) != nil {
		return fmt.Errorf("无法读取 DBX 版本（状态码 %d）: %v", code, err)
	}
	if v.Version != version && !strings.HasPrefix(v.Version, version+"-") {
		return fmt.Errorf("镜像版本不符：预期 %s，实际 %s", version, v.Version)
	}
	code, data, err = m.dbx(ctx, in, "GET", "/api/migration/status", nil)
	var status struct {
		NeedsMigration *bool `json:"needsMigration"`
	}
	if err != nil || code != 200 || json.Unmarshal(data, &status) != nil || status.NeedsMigration == nil || *status.NeedsMigration {
		return fmt.Errorf("数据迁移状态不正常（状态码 %d）: %v", code, err)
	}
	if code, _, err = m.dbx(ctx, in, "GET", "/api/connection/list", nil); err != nil || code != 200 {
		return fmt.Errorf("无法读取连接列表（状态码 %d）: %v", code, err)
	}
	return nil
}

// upgradeLocked 把工作區更新到已核准版本，呼叫方必須持有工作區鎖。
// 流程為停止、複製資料、以新版啟動副本並檢查，通過後才切換；原資料全程不變，失敗時直接沿用。
func (m *manager) upgradeLocked(ctx context.Context, w workspace, version, actor string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	m.mu.Lock()
	wasRunning := m.running[w.Slug]
	m.mu.Unlock()
	next := w
	next.Version = version
	if err := m.store.db.QueryRow(ctx, `SELECT image FROM releases WHERE version=$1 AND status='approved'`, version).Scan(&next.Image); err != nil {
		return fmt.Errorf("版本尚未批准: %w", err)
	}
	if err := m.stopLocked(ctx, w.Slug); err != nil {
		return err
	}
	err := m.store.db.QueryRow(ctx, `SELECT max(number)+1 FROM generations WHERE workspace_id=$1`, w.ID).Scan(&next.Number)
	if err != nil {
		return err
	}
	next.Volume = volumeName(w.Slug, next.Number)
	if err := m.store.db.QueryRow(ctx, `INSERT INTO generations (workspace_id,number,version,volume,state,note) VALUES ($1,$2,$3,$4,'pending',$5) RETURNING id`,
		w.ID, next.Number, version, next.Volume, "由 "+w.Version+" 更新").Scan(&next.GenerationID); err != nil {
		return err
	}
	in, err := m.tryGeneration(ctx, w, next)
	if err == nil {
		err = m.activate(ctx, w.ID, next.GenerationID, false)
	}
	if err != nil {
		m.abandon(context.WithoutCancel(ctx), w, next, err, wasRunning)
		m.store.audit(ctx, actor, "更新失败", w.Slug, version+"："+err.Error())
		return err
	}
	m.store.audit(ctx, actor, "更新完成", w.Slug, w.Version+" → "+version)
	if wasRunning {
		m.mu.Lock()
		m.live[w.Slug], m.active[w.Slug], m.running[w.Slug] = in, time.Now(), true
		m.mu.Unlock()
	} else if err := m.stopLocked(ctx, w.Slug); err != nil {
		slog.Error("更新后停止容器失败", "workspace", w.Slug, "error", err)
	}
	m.prune(ctx, w)
	return nil
}

// tryGeneration 複製資料並啟動新一代。
func (m *manager) tryGeneration(ctx context.Context, w, next workspace) (*instance, error) {
	if err := m.ctl.call(ctx, "POST", "/v1/volumes/clone", ctlapi.CloneRequest{Image: w.Image, From: w.Volume, To: next.Volume}, nil); err != nil {
		return nil, err
	}
	in, err := m.launch(ctx, next)
	if err != nil {
		return nil, err
	}
	return in, m.verify(ctx, in, next.Version)
}

// abandon 清除失敗的新一代，暫停後續更新，並在需要時恢復原版本。
func (m *manager) abandon(ctx context.Context, w, failed workspace, cause error, restart bool) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := m.store.setSetting(ctx, "rollout_paused", fmt.Sprintf("%s 更新到 %s 失败：%v", w.Slug, failed.Version, cause)); err != nil {
		slog.Error("暂停更新失败", "error", err)
	}
	if _, err := m.store.db.Exec(ctx, `UPDATE generations SET state='failed',note=$2 WHERE id=$1 AND state='pending'`, failed.GenerationID, cause.Error()); err != nil {
		slog.Error("标记失败版本时出错", "error", err)
	}
	if err := m.ctl.call(ctx, "POST", "/v1/workspaces/"+w.Slug+"/remove", nil, nil); err != nil {
		slog.Error("移除失败容器时出错", "workspace", w.Slug, "error", err)
	} else if err := m.ctl.call(ctx, "DELETE", "/v1/volumes/"+failed.Volume, nil, nil); err != nil {
		slog.Error("移除失败数据副本时出错", "workspace", w.Slug, "error", err)
	}
	if restart {
		if _, err := m.startLocked(ctx, w); err != nil {
			slog.Error("恢复原版本失败", "workspace", w.Slug, "error", err)
		}
	}
}

// activate 在單一交易中切換使用中的資料代。hold 為真時，工作區暫不跟隨後續更新。
func (m *manager) activate(ctx context.Context, workspaceID, generationID int64, hold bool) error {
	return pgx.BeginFunc(ctx, m.store.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE generations SET state='superseded' WHERE workspace_id=$1 AND state='active'`, workspaceID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE generations SET state='active' WHERE id=$1 AND workspace_id=$2 AND state IN ('pending','superseded')`, generationID, workspaceID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("还原点不存在或已失效")
		}
		_, err = tx.Exec(ctx, `UPDATE workspaces SET hold_updates=$2 WHERE id=$1`, workspaceID, hold)
		return err
	})
}

// prune 只保留最近的還原點，刪除更舊的資料卷。
func (m *manager) prune(ctx context.Context, w workspace) {
	rows, err := m.store.db.Query(ctx, `SELECT id,volume FROM generations WHERE workspace_id=$1 AND state='superseded' ORDER BY number DESC OFFSET $2`, w.ID, keepGenerations)
	if err != nil {
		slog.Error("读取旧还原点失败", "error", err)
		return
	}
	type old struct {
		ID     int64
		Volume string
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[old])
	if err != nil {
		slog.Error("读取旧还原点失败", "error", err)
		return
	}
	for _, g := range list {
		if err := m.ctl.call(ctx, "DELETE", "/v1/volumes/"+g.Volume, nil, nil); err != nil {
			slog.Error("删除旧还原点失败", "volume", g.Volume, "error", err)
			continue
		}
		_, _ = m.store.db.Exec(ctx, `UPDATE generations SET state='deleted' WHERE id=$1`, g.ID)
	}
}

// upgradeNow 由管理員立即更新一個工作區，會中斷該用戶目前的操作。
func (m *manager) upgradeNow(ctx context.Context, slug, actor string) error {
	lock := m.workspaceLock(slug)
	lock.Lock()
	defer lock.Unlock()
	w, err := m.store.workspaceBySlug(ctx, slug)
	if err != nil {
		return err
	}
	version, err := m.store.setting(ctx, "approved_version")
	if err != nil {
		return err
	}
	if !newer(version, w.Version) {
		return errors.New("此工作区已是批准版本")
	}
	return m.upgradeLocked(ctx, w, version, actor)
}

// restore 切回舊的資料代與對應版本。目前這一代不刪除，仍可再切回來。
func (m *manager) restore(ctx context.Context, slug string, generationID int64) error {
	lock := m.workspaceLock(slug)
	lock.Lock()
	defer lock.Unlock()
	w, err := m.store.workspaceBySlug(ctx, slug)
	if err != nil {
		return err
	}
	if err := m.stopLocked(ctx, slug); err != nil {
		return err
	}
	return m.activate(ctx, w.ID, generationID, true)
}

// recover 在啟動時清理上次中斷的更新。使用中的資料代只在檢查通過後切換，因此中斷不影響原資料。
func (m *manager) recover(ctx context.Context) error {
	rows, err := m.store.db.Query(ctx, `SELECT w.slug,g.volume,g.id FROM generations g JOIN workspaces w ON w.id=g.workspace_id WHERE g.state='pending'`)
	if err != nil {
		return err
	}
	type pending struct {
		Slug, Volume string
		ID           int64
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[pending])
	if err != nil {
		return err
	}
	for _, p := range list {
		if err := m.ctl.call(ctx, "POST", "/v1/workspaces/"+p.Slug+"/remove", nil, nil); err != nil {
			return err
		}
		if err := m.ctl.call(ctx, "DELETE", "/v1/volumes/"+p.Volume, nil, nil); err != nil {
			return err
		}
		if _, err := m.store.db.Exec(ctx, `UPDATE generations SET state='failed',note='更新过程中断' WHERE id=$1`, p.ID); err != nil {
			return err
		}
	}
	return nil
}

// watchReleases 首次啟動時準備初始版本，之後每六小時查詢 Docker Hub 是否有新的正式版。只提示，不自動核准。
func (m *manager) watchReleases(ctx context.Context) {
	for ctx.Err() == nil {
		approved, err := m.store.setting(ctx, "approved_version")
		if err == nil && approved == "" {
			err = m.publish(ctx, m.cfg.InitialVersion, "系统")
		}
		if err != nil {
			slog.Error("准备初始版本失败", "error", err)
		}
		if err := m.checkLatest(ctx); err != nil {
			slog.Error("检查 DBX 新版本失败", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(6 * time.Hour):
		}
	}
}

// checkLatest 查詢最近發佈的標籤，並記錄其中最新的正式版與檢查時間。定時檢查與管理員手動檢查共用，最多等待 15 秒。
func (m *manager) checkLatest(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	target := "https://hub.docker.com/v2/repositories/" + (&url.URL{Path: m.cfg.Repository}).EscapedPath() + "/tags?page_size=100&ordering=last_updated"
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return err
	}
	res, err := m.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var page struct{ Results []struct{ Name string } }
	if res.StatusCode != 200 {
		return fmt.Errorf("Docker Hub 响应 %d", res.StatusCode)
	}
	if err := json.NewDecoder(res.Body).Decode(&page); err != nil {
		return err
	}
	latest := ""
	for _, t := range page.Results {
		if ctlapi.VersionPattern.MatchString(t.Name) && (latest == "" || newer(t.Name, latest)) {
			latest = t.Name
		}
	}
	if latest == "" {
		return errors.New("找不到正式版标签")
	}
	if err := m.store.setSetting(ctx, "latest_version", latest); err != nil {
		return err
	}
	return m.store.setSetting(ctx, "latest_checked_at", time.Now().UTC().Format(time.RFC3339))
}
