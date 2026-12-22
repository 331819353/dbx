// mockiam 是本機測試用的 IAM，任何人都能自選帳號，嚴禁用於正式環境。
// 它只由 compose.dev.yaml 啟動，並與閘道共用網路命名空間，讓瀏覽器和閘道使用同一個 127.0.0.1 位址。
package main

import (
	"crypto/rand"
	"encoding/json"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"sync"
)

var page = template.Must(template.New("").Parse(`<!doctype html><meta charset="utf-8"><title>测试 IAM</title><h1>测试 IAM（仅供本机）</h1><form method="post"><input type="hidden" name="state" value="{{.}}"><input name="account" placeholder="账号" required autofocus><button>登录</button></form>`))

// store 保存一次性授權碼與 token 對應的帳號。
type store struct {
	mu   sync.Mutex
	data map[string]string
}

// put 產生隨機鍵並保存帳號。
func (s *store) put(account string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := rand.Text()
	s.data[key] = account
	return key
}

// get 讀取帳號，once 為真時同時刪除。
func (s *store) get(key string, once bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.data[key]
	if once {
		delete(s.data, key)
	}
	return v
}

// main 提供登入頁、換取 token 與帳號查詢三個端點。
func main() {
	callback := os.Getenv("MOCKIAM_CALLBACK") // 由 compose.dev.yaml 依入口網址產生。
	if callback == "" {
		log.Fatal("缺少 MOCKIAM_CALLBACK")
	}
	s := &store{data: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("redirect_uri") != callback {
			http.Error(w, "回调地址未登记", 400)
			return
		}
		_ = page.Execute(w, r.URL.Query().Get("state"))
	})
	mux.HandleFunc("POST /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		query := url.Values{"code": {s.put(r.FormValue("account"))}, "state": {r.FormValue("state")}}
		http.Redirect(w, r, callback+"?"+query.Encode(), http.StatusSeeOther)
	})
	mux.HandleFunc("POST /api/oauth/token/code", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Code string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		account := s.get(in.Code, true)
		if account == "" {
			http.Error(w, "{}", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": s.put(account), "expires_in": 600})
	})
	mux.HandleFunc("GET /api/oauth/account/info", func(w http.ResponseWriter, r *http.Request) {
		account := s.get(r.Header.Get("Access-Token"), false)
		if account == "" {
			http.Error(w, "{}", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"resultCode": 0, "data": map[string]string{"userName": account, "nickName": "测试用户 " + account}})
	})
	log.Fatal(http.ListenAndServe(":18091", mux))
}
