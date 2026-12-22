# DBX Gateway

為 [DBX](https://github.com/t8y2/dbx) 提供公司單點登入、權限審批與用戶隔離。每位用戶使用獨立的官方 DBX 容器，DBX 原始碼不做任何修改，因此可以直接跟隨官方版本。

```
瀏覽器 ── gateway（登入、審批、依路徑代理）── 用戶 A 的 DBX 容器 + 資料卷
              │                   └─ 用戶 B 的 DBX 容器 + 資料卷
              ├─ PostgreSQL（主機由 GATEWAY_DB_HOST 指定，Schema：dbx_gateway）
              └─ controller（唯一能操作 Docker 的程式，不對外開放）
```

## 首次啟動

1. 執行 `scripts/setup` 建立 `.env`，並自動產生密鑰。
2. 在 `.env` 填寫與 rule-hub 相同的 `HAIER_IAM_*`，以及 `DBX_ADMIN_ACCOUNT`（首位管理員的 IAM 帳號）。
3. 在 IAM 應用新增回調地址 `http://127.0.0.1:8359/idp/callback`，保留 rule-hub 原有的地址。
4. 執行 `scripts/compose up -d --build`，再開啟 <http://127.0.0.1:8359>。

沒有 IAM 時可用 `scripts/compose --dev up -d --build` 啟動模擬登入。它允許任何人自選帳號，**只能用於本機測試**。

請備份 `.env`。遺失 `GATEWAY_MASTER_KEY` 後，閘道將無法登入既有的 DBX 容器。

## 讓其他電腦以 IP 存取

入口與所有工作區共用同一個 IP 和連接埠，只以路徑區分，不需要 DNS 或 hosts：

| 用途 | 網址 |
| --- | --- |
| 入口、審批與管理 | `http://<IP>:8359/` |
| 用戶的 DBX | `http://<IP>:8359/w/<工作區代號>/` |

1. 在 `.env` 設定 `GATEWAY_PORTAL_URL=http://<IP>:8359` 與 `GATEWAY_BIND=0.0.0.0:8359`。前者必須與瀏覽器輸入的位址完全相同，否則閘道回應 421。
2. 在 IAM 應用新增回調地址 `http://<IP>:8359/idp/callback`。
3. 執行 `scripts/compose up -d --build`，並確認防火牆放行 8359。

HTTP 只接受內網 IPv4（`10.*`、`172.16–31.*`、`192.168.*`）；公網位址必須使用 HTTPS。

## 運作方式

- **權限**：用戶登入後填寫用途提出申請，管理員核准後即可進入，權限長期有效。收回權限或停用帳號時，連線會立即中斷，資料仍保留。
- **喚醒**：進入時啟動容器，閒置 30 分鐘後停止。管理員可把個別用戶設為常駐；啟用了定時備份的工作區也不會停止。
- **更新**：每 6 小時自動查詢官方最新正式版，也可在版本頁按「检查更新」。有新版本時，管理員按「切换到新版本」並確認後，先以空白資料試運行，再逐個更新閒置的工作區。更新時先複製資料，新版本在副本上通過檢查才切換；失敗則繼續使用原資料，並暫停後續更新。
- **還原**：保留最近兩份舊資料。還原後該工作區會停留在舊版本，直到管理員按「恢復跟隨更新」。

## 正式部署

設定 `GATEWAY_PORTAL_URL`（例如 `https://dbx.example.com`），以 HTTPS 反向代理轉發到閘道，只需一個網域與一張憑證。反向代理必須保留原始 Host、支援 WebSocket，並關閉回應緩衝。只能運行一個 gateway。

## 測試

```bash
docker run --rm -v "$PWD":/src -w /src golang:1.26.11-bookworm go test ./...
```

端到端測試需以 `WORKSPACE_IDLE_TIMEOUT=20s DBX_INITIAL_VERSION=0.6.83 scripts/compose --dev up -d --build` 在全新的 `dbx_gateway` Schema 上啟動，再依序執行 `scripts/e2e.py`、`scripts/e2e.py update`、`scripts/e2e.py ops`。`ops` 會重啟閘道，之後須重啟 `mockiam`。

## 已知限制

- 關閉分頁後仍在資料庫端執行的長查詢，可能因閒置停止而中斷。這類用戶請設為常駐。
- 容器停止後，未儲存的密碼與未提交的交易會消失。
- 不支援從外部 AI 工具連入 DBX 的 MCP。
- 使用 HTTP 時，登入會話與查詢內容在網路上未加密，只適合可信任的內網。
- 入口與工作區來源相同，瀏覽器不會隔離兩者的頁面腳本。管理員請勿在自己的 DBX 安裝不明外掛。
- `DBX_PUBLIC_BASE_PATH` 自 0.6.83 起已驗證可用；更舊的還原點若不支援將無法啟動。
- 容器內連線本機資料庫時，主機請填 `host.docker.internal`，不要填 `127.0.0.1`。
- 各用戶的資料卷沒有異機備份，請納入主機備份。
