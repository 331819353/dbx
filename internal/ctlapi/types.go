// Package ctlapi 定義閘道與容器控制程式之間的請求格式。
// 控制程式握有 Docker 權限，因此只開放這裡列出的窄化操作，不轉發任意 Docker 請求。
package ctlapi

import (
	"regexp"
	"strings"
)

// SlugPattern 限制工作區代號，代號會進入容器名、網路名與網址路徑。
var SlugPattern = regexp.MustCompile(`^[a-z][a-z0-9]{3,19}$`)

// workspaceRoot 是所有工作區網址的共同前綴，入口頁不得使用此路徑。
const workspaceRoot = "/w/"

// BasePath 回傳工作區的網址前綴，結尾不含斜線。
// 閘道以它分流，控制程式以它設定 DBX_PUBLIC_BASE_PATH，兩邊必須一致，因此集中在此定義。
func BasePath(slug string) string { return workspaceRoot + slug }

// SplitPath 由請求路徑取出工作區代號。只看第一段，其餘內容由呼叫方以 BasePath 去除前綴後處理；
// 代號格式不符時回傳 false，交由入口頁顯示找不到頁面。
func SplitPath(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, workspaceRoot)
	slug, _, _ := strings.Cut(rest, "/")
	return slug, ok && SlugPattern.MatchString(slug)
}

// VersionPattern 只接受正式版標籤，不接受 latest 或 beta。
var VersionPattern = regexp.MustCompile(`^\d{1,4}\.\d{1,4}\.\d{1,4}$`)

// EnsureRequest 要求工作區容器以指定映像與資料卷運行。
type EnsureRequest struct {
	Image    string `json:"image"`    // 含摘要的映像位址，例如 t8y2/dbx@sha256:...
	Volume   string `json:"volume"`   // 本代資料卷
	Subnet   int    `json:"subnet"`   // 專屬子網序號
	Password string `json:"password"` // 僅閘道知道的 DBX 內部密碼
}

// EnsureResponse 回傳閘道可連線的容器位址。
type EnsureResponse struct {
	Address string `json:"address"`
}

// CloneRequest 要求把一個資料卷完整複製到新的資料卷。
type CloneRequest struct {
	Image string `json:"image"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// PullRequest 與 PullResponse 用於下載版本並取得不可變的映像摘要。
type PullRequest struct {
	Version string `json:"version"`
}
type PullResponse struct {
	Image string `json:"image"`
}

// Container 是單一工作區容器的執行狀態。CPUNanos 是累計 CPU 時間，用於判斷背景工作。
type Container struct {
	Slug     string `json:"slug"`
	Running  bool   `json:"running"`
	CPUNanos uint64 `json:"cpuNanos"`
}

// Error 是控制程式的錯誤回應。
type Error struct {
	Message string `json:"message"`
}
