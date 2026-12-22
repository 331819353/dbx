// Package controller 是唯一能操作 Docker 的程式。它只處理帶有本專案標籤的容器與資料卷，
// 並嚴格檢查名稱、映像與參數；即使閘道遭入侵，也無法藉此建立任意容器。
package controller

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"dbxgateway/internal/ctlapi"
)

const (
	managedLabel = "dbx-gateway.managed"
	slugLabel    = "dbx-gateway.slug"
	specLabel    = "dbx-gateway.spec"
	maxSubnets   = 4096
)

var volumePattern = regexp.MustCompile(`^dbxgw-data-([a-z][a-z0-9]{3,19})-g[1-9][0-9]{0,5}$`)

// Config 是控制程式的部署設定。
type Config struct {
	Socket, Token, Repository, GatewayContainer, SubnetPrefix string
	MemoryBytes, NanoCPUs                                     int64
}

// Server 保存設定、Docker 客戶端與逐工作區鎖。
type Server struct {
	cfg   Config
	d     *docker
	image *regexp.Regexp
	locks sync.Map
}

// New 檢查必要設定並建立服務。
func New(cfg Config) (*Server, error) {
	if len(cfg.Token) < 32 {
		return nil, errors.New("CONTROLLER_TOKEN 至少需要 32 个字符")
	}
	return &Server{cfg: cfg, d: newDocker(cfg.Socket),
		image: regexp.MustCompile(`^` + regexp.QuoteMeta(cfg.Repository) + `@sha256:[0-9a-f]{64}$`)}, nil
}

// lock 讓同一工作區的操作依序執行，避免啟動與停止互相競爭。
func (s *Server) lock(slug string) func() {
	v, _ := s.locks.LoadOrStore(slug, &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// Handler 註冊全部端點，並統一驗證共享權杖。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces", s.wrap(s.list))
	mux.HandleFunc("POST /v1/workspaces/{slug}/ensure", s.wrap(s.ensure))
	mux.HandleFunc("POST /v1/workspaces/{slug}/stop", s.wrap(s.stop))
	mux.HandleFunc("POST /v1/workspaces/{slug}/remove", s.wrap(s.remove))
	mux.HandleFunc("POST /v1/volumes/clone", s.wrap(s.clone))
	mux.HandleFunc("DELETE /v1/volumes/{name}", s.wrap(s.removeVolume))
	mux.HandleFunc("POST /v1/images/pull", s.wrap(s.pull))
	want := sha256.Sum256([]byte("Bearer " + s.cfg.Token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			reply(w, http.StatusUnauthorized, ctlapi.Error{Message: "unauthorized"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// reply 輸出 JSON。
func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// inputError 代表請求不符合允許範圍。
type inputError string

// Error 實作 error 介面。
func (e inputError) Error() string { return string(e) }

// wrap 統一處理成功與錯誤回應，並記錄失敗原因。
func (s *Server) wrap(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := fn(r)
		if err != nil {
			code := http.StatusInternalServerError
			var ie inputError
			if errors.As(err, &ie) {
				code = http.StatusBadRequest
			}
			slog.Error("控制操作失败", "path", r.URL.Path, "error", err)
			reply(w, code, ctlapi.Error{Message: err.Error()})
			return
		}
		if v == nil {
			v = struct{}{}
		}
		reply(w, http.StatusOK, v)
	}
}

// decode 解析請求並拒絕未知欄位。
func decode(r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return inputError("请求格式错误")
	}
	return nil
}

// slugOf 讀取並檢查路徑中的工作區代號。
func slugOf(r *http.Request) (string, error) {
	slug := r.PathValue("slug")
	if !ctlapi.SlugPattern.MatchString(slug) {
		return "", inputError("工作区编号无效")
	}
	return slug, nil
}

// containerName 與 networkName 由代號推導，呼叫方不能自行指定。
func containerName(slug string) string { return "dbxgw-ws-" + slug }
func networkName(slug string) string   { return "dbxgw-net-" + slug }

// inspected 是容器檢視結果中需要的欄位。
type inspected struct {
	State           struct{ Running bool }
	Config          struct{ Labels map[string]string }
	NetworkSettings struct {
		Networks map[string]struct{ IPAddress string }
	}
}

// inspect 讀取容器並確認由本專案管理，防止誤動同名的外部容器。
func (s *Server) inspect(ctx context.Context, name string) (*inspected, error) {
	var c inspected
	if err := s.d.call(ctx, "GET", "/containers/"+name+"/json", nil, nil, &c); err != nil {
		if hasStatus(err, 404) {
			return nil, nil
		}
		return nil, err
	}
	if c.Config.Labels[managedLabel] != "true" {
		return nil, fmt.Errorf("容器 %s 不属于本项目，拒绝操作", name)
	}
	return &c, nil
}

// ensureNetwork 建立工作區專屬網路，並把閘道接入。每個網路使用小型子網，避免耗盡 Docker 預設位址池。
func (s *Server) ensureNetwork(ctx context.Context, slug string, index int) error {
	name := networkName(slug)
	err := s.d.call(ctx, "GET", "/networks/"+name, nil, nil, nil)
	if hasStatus(err, 404) {
		subnet := fmt.Sprintf("%s.%d.%d/28", s.cfg.SubnetPrefix, index>>4, (index&15)<<4)
		err = s.d.call(ctx, "POST", "/networks/create", nil, map[string]any{
			"Name": name, "Driver": "bridge", "Labels": map[string]string{managedLabel: "true", slugLabel: slug},
			"IPAM": map[string]any{"Config": []map[string]string{{"Subnet": subnet}}},
		}, nil)
	}
	if err != nil {
		return fmt.Errorf("准备网络: %w", err)
	}
	var gateway inspected
	if err := s.d.call(ctx, "GET", "/containers/"+s.cfg.GatewayContainer+"/json", nil, nil, &gateway); err != nil {
		return fmt.Errorf("读取网关容器: %w", err)
	}
	if _, connected := gateway.NetworkSettings.Networks[name]; connected {
		return nil
	}
	err = s.d.call(ctx, "POST", "/networks/"+name+"/connect", nil, map[string]string{"Container": s.cfg.GatewayContainer}, nil)
	if err != nil {
		return fmt.Errorf("接入网关: %w", err)
	}
	return nil
}

// ensureVolume 建立帶標籤的資料卷；已存在時確認歸屬。
func (s *Server) ensureVolume(ctx context.Context, name, slug string) error {
	var v struct{ Labels map[string]string }
	err := s.d.call(ctx, "GET", "/volumes/"+name, nil, nil, &v)
	if hasStatus(err, 404) {
		return s.d.call(ctx, "POST", "/volumes/create", nil, map[string]any{
			"Name": name, "Labels": map[string]string{managedLabel: "true", slugLabel: slug}}, nil)
	}
	if err == nil && (v.Labels[managedLabel] != "true" || v.Labels[slugLabel] != slug) {
		return fmt.Errorf("数据卷 %s 不属于此工作区", name)
	}
	return err
}

// ensure 讓容器以指定規格運行。規格相同時直接啟動，規格改變時移除容器後重建，資料卷不受影響。
func (s *Server) ensure(r *http.Request) (any, error) {
	slug, err := slugOf(r)
	if err != nil {
		return nil, err
	}
	var in ctlapi.EnsureRequest
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	match := volumePattern.FindStringSubmatch(in.Volume)
	if !s.image.MatchString(in.Image) || match == nil || match[1] != slug || in.Subnet < 0 || in.Subnet >= maxSubnets || len(in.Password) < 32 {
		return nil, inputError("容器规格不在允许范围")
	}
	defer s.lock(slug)()
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := s.ensureNetwork(ctx, slug, in.Subnet); err != nil {
		return nil, err
	}
	if err := s.ensureVolume(ctx, in.Volume, slug); err != nil {
		return nil, err
	}
	name, network := containerName(slug), networkName(slug)
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s|%d|%d|%s", in.Image, in.Volume, in.Password, s.cfg.MemoryBytes, s.cfg.NanoCPUs, ctlapi.BasePath(slug)))
	spec := hex.EncodeToString(sum[:])
	current, err := s.inspect(ctx, name)
	if err != nil {
		return nil, err
	}
	if current != nil && current.Config.Labels[specLabel] != spec {
		if err := s.removeContainer(ctx, name); err != nil {
			return nil, err
		}
		current = nil
	}
	if current == nil {
		if err := s.d.call(ctx, "POST", "/containers/create", url.Values{"name": {name}}, s.spec(slug, spec, in), nil); err != nil {
			return nil, fmt.Errorf("创建容器: %w", err)
		}
	}
	if current == nil || !current.State.Running {
		if err := s.d.call(ctx, "POST", "/containers/"+name+"/start", nil, nil, nil); err != nil {
			return nil, fmt.Errorf("启动容器: %w", err)
		}
	}
	if current, err = s.inspect(ctx, name); err != nil {
		return nil, err
	}
	if current == nil || current.NetworkSettings.Networks[network].IPAddress == "" {
		return nil, errors.New("容器未取得网络地址，可能在启动时退出")
	}
	return ctlapi.EnsureResponse{Address: current.NetworkSettings.Networks[network].IPAddress + ":4224"}, nil
}

// spec 產生容器設定：移除全部 Linux 特權、限制資源，且不對主機開放連接埠。
// DBX_PUBLIC_BASE_PATH 是 DBX 官方設定，讓頁面、API 與 WebSocket 都位於該工作區的網址前綴之下。
func (s *Server) spec(slug, spec string, in ctlapi.EnsureRequest) map[string]any {
	return map[string]any{
		"Image":  in.Image,
		"Env":    []string{"DBX_PASSWORD=" + in.Password, "DBX_WEB_CAPTCHA=off", "DBX_BACKUP_ROOT=/app/data/backups", "DBX_PUBLIC_BASE_PATH=" + ctlapi.BasePath(slug)},
		"Labels": map[string]string{managedLabel: "true", slugLabel: slug, specLabel: spec},
		"HostConfig": map[string]any{
			"Mounts":      []map[string]string{{"Type": "volume", "Source": in.Volume, "Target": "/app/data"}},
			"NetworkMode": networkName(slug), "CapDrop": []string{"ALL"}, "SecurityOpt": []string{"no-new-privileges"},
			"Memory": s.cfg.MemoryBytes, "NanoCpus": s.cfg.NanoCPUs, "PidsLimit": 512,
			"ExtraHosts": []string{"host.docker.internal:host-gateway"},
			"LogConfig":  map[string]any{"Type": "json-file", "Config": map[string]string{"max-size": "10m", "max-file": "3"}},
		},
	}
}

// removeContainer 先正常停止再移除容器，讓 DBX 有時間收尾。
func (s *Server) removeContainer(ctx context.Context, name string) error {
	if err := s.d.call(ctx, "POST", "/containers/"+name+"/stop", url.Values{"t": {"30"}}, nil, nil); err != nil && !hasStatus(err, 404) {
		return err
	}
	if err := s.d.call(ctx, "DELETE", "/containers/"+name, nil, nil, nil); err != nil && !hasStatus(err, 404) {
		return err
	}
	return nil
}

// stop 停止工作區容器；不存在時視為已停止。
func (s *Server) stop(r *http.Request) (any, error) {
	slug, err := slugOf(r)
	if err != nil {
		return nil, err
	}
	defer s.lock(slug)()
	c, err := s.inspect(r.Context(), containerName(slug))
	if err != nil || c == nil || !c.State.Running {
		return nil, err
	}
	return nil, s.d.call(r.Context(), "POST", "/containers/"+containerName(slug)+"/stop", url.Values{"t": {"30"}}, nil, nil)
}

// remove 移除工作區容器，不刪除資料卷。
func (s *Server) remove(r *http.Request) (any, error) {
	slug, err := slugOf(r)
	if err != nil {
		return nil, err
	}
	defer s.lock(slug)()
	c, err := s.inspect(r.Context(), containerName(slug))
	if err != nil || c == nil {
		return nil, err
	}
	return nil, s.removeContainer(r.Context(), containerName(slug))
}

// clone 複製資料卷。目標必須是全新的資料卷，來源以唯讀掛載，複製程式不連任何網路。
func (s *Server) clone(r *http.Request) (any, error) {
	var in ctlapi.CloneRequest
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	from, to := volumePattern.FindStringSubmatch(in.From), volumePattern.FindStringSubmatch(in.To)
	if from == nil || to == nil || from[1] != to[1] || in.From == in.To || !s.image.MatchString(in.Image) {
		return nil, inputError("数据卷不在允许范围")
	}
	slug := from[1]
	defer s.lock(slug)()
	ctx := r.Context()
	if c, err := s.inspect(ctx, containerName(slug)); err != nil {
		return nil, err
	} else if c != nil && c.State.Running {
		return nil, errors.New("容器仍在运行，不能复制数据")
	}
	if err := s.d.call(ctx, "GET", "/volumes/"+in.To, nil, nil, nil); !hasStatus(err, 404) {
		return nil, fmt.Errorf("目标数据卷已存在或无法确认: %v", err)
	}
	if err := s.ensureVolume(ctx, in.From, slug); err != nil {
		return nil, err
	}
	if err := s.ensureVolume(ctx, in.To, slug); err != nil {
		return nil, err
	}
	name := "dbxgw-clone-" + slug
	if old, err := s.inspect(ctx, name); err != nil {
		return nil, err
	} else if old != nil {
		if err := s.removeContainer(ctx, name); err != nil {
			return nil, err
		}
	}
	err := s.d.call(ctx, "POST", "/containers/create", url.Values{"name": {name}}, map[string]any{
		"Image": in.Image, "Entrypoint": []string{"cp", "-a", "/from/.", "/to/"}, "Cmd": []string{},
		"Labels": map[string]string{managedLabel: "true"},
		"HostConfig": map[string]any{"NetworkMode": "none", "SecurityOpt": []string{"no-new-privileges"}, "Mounts": []map[string]any{
			{"Type": "volume", "Source": in.From, "Target": "/from", "ReadOnly": true},
			{"Type": "volume", "Source": in.To, "Target": "/to"}}},
	}, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		defer cancel()
		_ = s.removeContainer(cleanup, name)
	}()
	if err := s.d.call(ctx, "POST", "/containers/"+name+"/start", nil, nil, nil); err != nil {
		return nil, err
	}
	var result struct{ StatusCode int }
	if err := s.d.call(ctx, "POST", "/containers/"+name+"/wait", nil, nil, &result); err != nil {
		return nil, err
	}
	if result.StatusCode != 0 {
		return nil, fmt.Errorf("复制数据失败，退出码 %d", result.StatusCode)
	}
	return nil, nil
}

// removeVolume 刪除本專案的舊資料卷。Docker 會拒絕刪除仍被容器引用的資料卷。
func (s *Server) removeVolume(r *http.Request) (any, error) {
	name := r.PathValue("name")
	match := volumePattern.FindStringSubmatch(name)
	if match == nil {
		return nil, inputError("数据卷名称无效")
	}
	defer s.lock(match[1])()
	var v struct{ Labels map[string]string }
	if err := s.d.call(r.Context(), "GET", "/volumes/"+name, nil, nil, &v); hasStatus(err, 404) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if v.Labels[managedLabel] != "true" {
		return nil, inputError("数据卷不属于本项目")
	}
	return nil, s.d.call(r.Context(), "DELETE", "/volumes/"+name, nil, nil, nil)
}

// pull 下載指定正式版，回傳含摘要的位址。後續一律使用摘要，標籤被改指也不影響已核准版本。
func (s *Server) pull(r *http.Request) (any, error) {
	var in ctlapi.PullRequest
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if !ctlapi.VersionPattern.MatchString(in.Version) {
		return nil, inputError("只接受正式版本号，例如 0.6.84")
	}
	if err := s.d.pull(r.Context(), s.cfg.Repository, in.Version); err != nil {
		return nil, fmt.Errorf("下载镜像: %w", err)
	}
	var image struct{ RepoDigests []string }
	if err := s.d.call(r.Context(), "GET", "/images/"+s.cfg.Repository+":"+in.Version+"/json", nil, nil, &image); err != nil {
		return nil, err
	}
	for _, digest := range image.RepoDigests {
		digest = strings.TrimPrefix(digest, "docker.io/")
		if s.image.MatchString(digest) {
			return ctlapi.PullResponse{Image: digest}, nil
		}
	}
	return nil, errors.New("镜像没有可用的摘要")
}

// list 列出工作區容器。運行中的容器另取累計 CPU 時間，並行讀取以縮短等待。
func (s *Server) list(r *http.Request) (any, error) {
	var rows []struct {
		ID     string `json:"Id"`
		State  string
		Labels map[string]string
	}
	filters, _ := json.Marshal(map[string][]string{"label": {managedLabel + "=true", slugLabel}})
	if err := s.d.call(r.Context(), "GET", "/containers/json", url.Values{"all": {"1"}, "filters": {string(filters)}}, nil, &rows); err != nil {
		return nil, err
	}
	out := make([]ctlapi.Container, len(rows))
	var wg sync.WaitGroup
	for i, row := range rows {
		out[i] = ctlapi.Container{Slug: row.Labels[slugLabel], Running: row.State == "running"}
		if !out[i].Running {
			continue
		}
		wg.Go(func() {
			var stats struct {
				CPU struct {
					Usage struct {
						Total uint64 `json:"total_usage"`
					} `json:"cpu_usage"`
				} `json:"cpu_stats"`
			}
			if s.d.call(r.Context(), "GET", "/containers/"+row.ID+"/stats", url.Values{"stream": {"0"}, "one-shot": {"1"}}, nil, &stats) == nil {
				out[i].CPUNanos = stats.CPU.Usage.Total
			}
		})
	}
	wg.Wait()
	return out, nil
}
