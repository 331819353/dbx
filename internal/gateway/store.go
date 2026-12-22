package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migration.sql
var migration string

const schema = "dbx_gateway"

// store 封裝 PostgreSQL 存取。所有連線的搜尋順序固定為專案 Schema 加 public。
type store struct{ db *pgxpool.Pool }

// openStore 建立連線池與專案 Schema，並以資料庫鎖避免同時遷移。
func openStore(ctx context.Context, cfg Config) (*store, error) {
	dsn := url.URL{Scheme: "postgres", User: url.UserPassword(cfg.DBUser, cfg.DBPassword), Host: net.JoinHostPort(cfg.DBHost, strconv.Itoa(int(cfg.DBPort))),
		Path: "/" + cfg.DBName, RawQuery: url.Values{"sslmode": {cfg.DBSSLMode}}.Encode()}
	pc, err := pgxpool.ParseConfig(dsn.String())
	if err != nil {
		return nil, errors.New("数据库连接配置无效") // 原始錯誤可能包含連線字串，不輸出。
	}
	pc.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pc.ConnConfig.RuntimeParams["application_name"] = "dbx-gateway"
	pc.MaxConns = 10
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, err
	}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('dbx_gateway.migration'))"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+schema); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, migration)
		return err
	})
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("初始化数据库: %w", err)
	}
	return &store{pool}, nil
}

// digest 產生不可逆摘要，資料庫不保存任何可直接使用的權杖。
func digest(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// randomToken 產生 256 位元隨機權杖。
func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// audit 寫入操作紀錄。寫入失敗只記錄日誌，不影響已完成的操作。
func (s *store) audit(ctx context.Context, actor, action, target, detail string) {
	if _, err := s.db.Exec(context.WithoutCancel(ctx), `INSERT INTO audit_log (actor,action,target,detail) VALUES ($1,$2,$3,$4)`,
		actor, action, target, detail); err != nil {
		slog.Error("写入操作记录失败", "action", action, "error", err)
	}
}

// setting 讀取設定，不存在時回傳空字串。
func (s *store) setting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRow(ctx, `SELECT value FROM settings WHERE key=$1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// setSetting 新增或更新設定。
func (s *store) setSetting(ctx context.Context, key, value string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO settings VALUES ($1,$2) ON CONFLICT (key) DO UPDATE SET value=$2`, key, value)
	return err
}

// user 是登入用戶與使用權限。
type user struct {
	ID          int64
	Account     string
	DisplayName string
	Admin       bool
	Disabled    bool
	Granted     bool   // 管理員已核准，長期有效，直到收回
	Digest      string // 目前入口會話的摘要
	CSRF        string
}

// Name 優先顯示姓名，沒有時顯示帳號。
func (u user) Name() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Account
}

// Allowed 判斷使用權限目前是否有效。
func (u user) Allowed() bool {
	return !u.Disabled && u.Granted
}

// login 建立或更新用戶，並建立入口會話。首位管理員由部署設定指定；會話到期後必須重新經過 IAM。
func (s *store) login(ctx context.Context, account, name, admin string, lifetime time.Duration) (string, error) {
	secret := randomToken()
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var id int64
		var disabled bool
		err := tx.QueryRow(ctx, `INSERT INTO users (account,display_name,is_admin,last_login_at) VALUES ($1,$2,$3,now())
			ON CONFLICT (account) DO UPDATE SET display_name=$2, is_admin=users.is_admin OR $3, last_login_at=now()
			RETURNING id,disabled`, account, name, admin != "" && account == admin).Scan(&id, &disabled)
		if err != nil {
			return err
		}
		if disabled {
			return errDisabled
		}
		if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE expires_at<=now()`); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO sessions (digest,user_id,csrf,expires_at) VALUES ($1,$2,$3,$4)`,
			digest(secret), id, randomToken(), time.Now().Add(lifetime))
		return err
	})
	return secret, err
}

var errDisabled = errors.New("账号已停用")

// portalUser 由入口 Cookie 找出用戶；工作區會話不能用於入口。
func (s *store) portalUser(ctx context.Context, secret string) (user, error) {
	var u user
	u.Digest = digest(secret)
	err := s.db.QueryRow(ctx, `SELECT u.id,u.account,u.display_name,u.is_admin,u.disabled,u.granted,s.csrf
		FROM sessions s JOIN users u ON u.id=s.user_id
		WHERE s.digest=$1 AND s.parent IS NULL AND s.expires_at>now() AND NOT u.disabled`, u.Digest).
		Scan(&u.ID, &u.Account, &u.DisplayName, &u.Admin, &u.Disabled, &u.Granted, &u.CSRF)
	return u, err
}

// workspaceSession 是單一請求需要的授權結果。
type workspaceSession struct {
	UserID  int64
	Digest  string
	Parent  string
	Allowed bool
}

// workspaceSession 在每個請求即時核對會話、工作區歸屬與使用權限，因此收回權限會立即生效。
func (s *store) workspaceSession(ctx context.Context, sessionDigest, slug string) (workspaceSession, error) {
	ws := workspaceSession{Digest: sessionDigest}
	err := s.db.QueryRow(ctx, `SELECT u.id,s.parent,NOT u.disabled AND u.granted
		FROM sessions s JOIN sessions p ON p.digest=s.parent AND p.expires_at>now()
		JOIN workspaces w ON w.id=s.workspace_id AND w.user_id=s.user_id
		JOIN users u ON u.id=s.user_id
		WHERE s.digest=$1 AND w.slug=$2 AND s.expires_at>now()`, sessionDigest, slug).Scan(&ws.UserID, &ws.Parent, &ws.Allowed)
	return ws, err
}

// workspace 是工作區與目前使用中的資料代。
type workspace struct {
	ID           int64
	UserID       int64
	Slug         string
	Subnet       int
	Mode         string
	Hold         bool
	GenerationID int64
	Number       int
	Version      string
	Image        string
	Volume       string
	Allowed      bool
	LastActive   *time.Time
}

const workspaceSelect = `SELECT w.id,w.user_id,w.slug,w.subnet,w.mode,w.hold_updates,g.id,g.number,g.version,r.image,g.volume,
	NOT u.disabled AND u.granted,w.last_active_at
	FROM workspaces w JOIN users u ON u.id=w.user_id
	JOIN generations g ON g.workspace_id=w.id AND g.state='active' JOIN releases r ON r.version=g.version `

// scanWorkspace 讀取一列工作區資料。
func scanWorkspace(row pgx.Row) (workspace, error) {
	var w workspace
	err := row.Scan(&w.ID, &w.UserID, &w.Slug, &w.Subnet, &w.Mode, &w.Hold, &w.GenerationID, &w.Number, &w.Version, &w.Image, &w.Volume, &w.Allowed, &w.LastActive)
	return w, err
}

// workspaceBySlug 與 workspaceByUser 讀取單一工作區。
func (s *store) workspaceBySlug(ctx context.Context, slug string) (workspace, error) {
	return scanWorkspace(s.db.QueryRow(ctx, workspaceSelect+`WHERE w.slug=$1`, slug))
}
func (s *store) workspaceByUser(ctx context.Context, id int64) (workspace, error) {
	return scanWorkspace(s.db.QueryRow(ctx, workspaceSelect+`WHERE w.user_id=$1`, id))
}

// workspaces 讀取全部工作區。
func (s *store) workspaces(ctx context.Context) ([]workspace, error) {
	rows, err := s.db.Query(ctx, workspaceSelect+`ORDER BY w.id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (workspace, error) { return scanWorkspace(row) })
}

// newSlug 產生不含用戶資訊且難以猜測的工作區代號。
func newSlug() string {
	const letters = "abcdefghijklmnopqrstuvwxyz234567"
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	out := []byte("w")
	for _, v := range b {
		out = append(out, letters[v&31])
	}
	return string(out)
}

// volumeName 產生指定代數的資料卷名稱。
func volumeName(slug string, number int) string {
	return fmt.Sprintf("dbxgw-data-%s-g%d", slug, number)
}

// createWorkspace 為已獲准的用戶建立工作區紀錄，容器與資料卷在首次喚醒時才建立。
func (s *store) createWorkspace(ctx context.Context, userID int64) (workspace, error) {
	if w, err := s.workspaceByUser(ctx, userID); err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return w, err
	}
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('dbx_gateway.workspace'))"); err != nil {
			return err
		}
		var version string
		if err := tx.QueryRow(ctx, `SELECT value FROM settings WHERE key='approved_version'`).Scan(&version); err != nil {
			return fmt.Errorf("尚未准备 DBX 版本: %w", err)
		}
		slug := newSlug()
		var id int64
		err := tx.QueryRow(ctx, `INSERT INTO workspaces (user_id,slug,subnet)
			SELECT $1,$2,min(n) FROM generate_series(1,4095) n WHERE n NOT IN (SELECT subnet FROM workspaces)
			ON CONFLICT (user_id) DO NOTHING RETURNING id`, userID, slug).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO generations (workspace_id,number,version,volume,state,note) VALUES ($1,1,$2,$3,'active','首次创建')`,
			id, version, volumeName(slug, 1))
		return err
	})
	if err != nil {
		return workspace{}, err
	}
	return s.workspaceByUser(ctx, userID)
}
