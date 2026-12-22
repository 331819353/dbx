package gateway

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"dbxgateway/internal/ctlapi"
	"dbxgateway/internal/haieriam"
)

// Config 是閘道的部署設定，全部來自環境變數。
type Config struct {
	Listen                                        string
	Portal                                        *url.URL
	workspaceScheme, workspacePost                string
	MasterKey                                     []byte
	ControllerURL, ControllerToken                string
	IAM                                           *haieriam.Client
	IAMAdmin                                      string
	InitialVersion, Repository                    string
	IdleTimeout, SessionLifetime                  time.Duration
	DBHost, DBName, DBUser, DBPassword, DBSSLMode string
	DBPort                                        uint16
}

// env 讀取環境變數，未設定時使用預設值。
func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// origin 解析不含路徑的網址。
func origin(value string) (*url.URL, error) {
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return nil, fmt.Errorf("网址 %q 无效，必须是不含路径的 http(s) 网址", value)
	}
	u.Path, u.Host = "", strings.ToLower(u.Host)
	return u, nil
}

// LoadConfig 讀取並檢查設定。IAM 未填時仍可啟動，但登入頁會說明尚未設定。
func LoadConfig() (Config, error) {
	c := Config{Listen: env("GATEWAY_LISTEN", ":8080"), ControllerURL: strings.TrimSuffix(env("CONTROLLER_URL", "http://controller:9000"), "/"),
		ControllerToken: os.Getenv("CONTROLLER_TOKEN"), IAMAdmin: env("DBX_ADMIN_ACCOUNT", ""),
		InitialVersion: env("DBX_INITIAL_VERSION", ""), Repository: env("DBX_IMAGE_REPOSITORY", "t8y2/dbx"),
		DBHost: env("DB_HOST", ""), DBName: env("DB_NAME", ""), DBUser: env("DB_USER", ""), DBPassword: os.Getenv("DB_PASSWORD"), DBSSLMode: env("DB_SSLMODE", "prefer")}
	var err error
	if c.Portal, err = origin(env("GATEWAY_PORTAL_URL", "")); err != nil {
		return c, err
	}
	pattern, err := origin(strings.Replace(env("GATEWAY_WORKSPACE_URL", "http://{slug}.dbx.localhost:8359"), "{slug}", "slug-placeholder", 1))
	if err != nil {
		return c, err
	}
	pre, post, ok := strings.Cut(pattern.Host, "slug-placeholder")
	if !ok || pre != "" || !strings.HasPrefix(post, ".") {
		return c, errors.New("GATEWAY_WORKSPACE_URL 必须以 {slug} 作为第一段子网域")
	}
	c.workspaceScheme, c.workspacePost = pattern.Scheme, post
	if c.MasterKey = []byte(os.Getenv("GATEWAY_MASTER_KEY")); len(c.MasterKey) < 32 {
		return c, errors.New("GATEWAY_MASTER_KEY 至少需要 32 个字符")
	}
	if len(c.ControllerToken) < 32 {
		return c, errors.New("CONTROLLER_TOKEN 至少需要 32 个字符")
	}
	if !ctlapi.VersionPattern.MatchString(c.InitialVersion) {
		return c, errors.New("DBX_INITIAL_VERSION 必须是正式版本号")
	}
	if c.IdleTimeout, err = time.ParseDuration(env("WORKSPACE_IDLE_TIMEOUT", "30m")); err != nil || c.IdleTimeout < 10*time.Second {
		return c, errors.New("WORKSPACE_IDLE_TIMEOUT 无效")
	}
	if c.SessionLifetime, err = time.ParseDuration(env("SESSION_LIFETIME", "12h")); err != nil || c.SessionLifetime < time.Minute || c.SessionLifetime > 24*time.Hour {
		return c, errors.New("SESSION_LIFETIME 必须介于 1 分钟与 24 小时")
	}
	port, err := strconv.ParseUint(env("DB_PORT", "5432"), 10, 16)
	if err != nil || c.DBHost == "" || c.DBName == "" || c.DBUser == "" {
		return c, errors.New("数据库连接配置不完整")
	}
	c.DBPort = uint16(port)
	if host := env("HAIER_IAM_HOST", ""); host != "" {
		c.IAM, err = haieriam.New(haieriam.Config{Host: host, ClientID: os.Getenv("HAIER_IAM_CLIENT_ID"), ClientSecret: os.Getenv("HAIER_IAM_CLIENT_SECRET"),
			RedirectURI: c.Portal.String() + callbackPath, AccountPath: env("HAIER_IAM_ACCOUNT_PATH", "userName")})
		if err != nil {
			return c, err
		}
	}
	return c, nil
}

// workspaceURL 組合工作區網址。
func (c Config) workspaceURL(slug, path string) string {
	return c.workspaceScheme + "://" + slug + c.workspacePost + path
}

// slugFromHost 由請求主機名取出工作區代號。
func (c Config) slugFromHost(host string) (string, bool) {
	slug, ok := strings.CutSuffix(strings.ToLower(host), c.workspacePost)
	return slug, ok && ctlapi.SlugPattern.MatchString(slug)
}
