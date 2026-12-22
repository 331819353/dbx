#!/usr/bin/env python3
"""本機端到端測試。需先以 scripts/compose --dev 啟動，且 WORKSPACE_IDLE_TIMEOUT 設為 20s。
階段一驗證登入、審批、隔離與安全邊界；update 階段驗證更新與還原。只使用測試帳號 admin、e2e-alice、e2e-bob。
環境變數：E2E_PORTAL 為入口的 IP:連接埠，E2E_GATEWAY 為閘道容器名，E2E_DB 為閘道使用的資料庫，E2E_PG_HOST 為容器可連到的 PostgreSQL 主機。"""
import http.client, json, os, re, subprocess, sys, time, urllib.parse as U

PORTAL = os.environ.get("E2E_PORTAL", "127.0.0.1:8359")
GATEWAY = os.environ.get("E2E_GATEWAY", "dbxgw-gateway")
PG_HOST = os.environ.get("E2E_PG_HOST", "host.docker.internal")
passed = 0


def check(ok, name, info=""):
    """記錄單項結果，失敗即停止。"""
    global passed
    if not ok:
        sys.exit(f"失敗：{name} {info}")
    passed += 1
    print("通過", name, flush=True)


class Browser:
    """依主機名稱與路徑分隔 Cookie 的最小瀏覽器，行為與真實瀏覽器一致。"""

    def __init__(self):
        self.jar = {}

    def req(self, url, method="GET", body=None, headers=None, html=True, timeout=100):
        u = U.urlsplit(url)
        h = {"Host": u.netloc, "Accept": "text/html" if html else "application/json", **(headers or {})}
        cookies = [f"{k}={v}" for (k, p), v in self.jar.get(u.hostname, {}).items() if (u.path or "/").startswith(p)]
        if cookies:
            h["Cookie"] = "; ".join(cookies)
        c = http.client.HTTPConnection(u.hostname, u.port, timeout=timeout)
        c.request(method, (u.path or "/") + ("?" + u.query if u.query else ""), body, h)
        r = c.getresponse()
        for v in r.headers.get_all("Set-Cookie") or []:
            name, value = v.split(";")[0].split("=", 1)
            path = re.search(r"[Pp]ath=([^;]+)", v)
            jar = self.jar.setdefault(u.hostname, {})
            key = (name, path[1] if path else "/")
            jar.pop(key, None) if "Max-Age=0" in v else jar.update({key: value})
        return r.status, r.headers, r.read().decode(errors="replace")

    def session(self, base):
        """讀取指定工作區的會話 Cookie。"""
        u = U.urlsplit(base)
        return self.jar[u.hostname]["dbxgw_workspace", u.path + "/"]

    def follow(self, url, **kw):
        """跟隨跳轉並處理測試 IAM 與等待頁，回傳最後網址與內容。"""
        account = kw.pop("account", None)
        end = time.time() + 60
        while time.time() < end:
            s, h, t = self.req(url, **kw)
            if s in (302, 303, 307):
                url, kw = U.urljoin(url, h["Location"]), {}
                if account and "/oauth/authorize" in url:
                    state = U.parse_qs(U.urlsplit(url).query)["state"][0]
                    kw = dict(method="POST", body=U.urlencode({"account": account, "state": state}), headers={"Content-Type": "application/x-www-form-urlencoded"})
                continue
            if "data-status=" in t:
                time.sleep(.4)
                continue
            return s, url, t
        sys.exit("失敗：跳轉逾時 " + url)

    def login(self, account):
        return self.follow(f"http://{PORTAL}/login?returnTo=/", account=account)

    def post(self, path, follow=True, **form):
        """以頁面上的 CSRF 權杖送出表單。"""
        t = self.req(f"http://{PORTAL}/")[2]
        form["csrf"] = re.search(r'name="csrf" value="([^"]+)"', t)[1]
        kw = dict(method="POST", body=U.urlencode(form), headers={"Content-Type": "application/x-www-form-urlencoded"})
        return (self.follow if follow else self.req)(f"http://{PORTAL}{path}", **kw)

    def api(self, base, path, body=None, headers=None):
        """呼叫工作區 API。"""
        s, _, t = self.req(base + path, "GET" if body is None else "POST", None if body is None else json.dumps(body),
                           {"Content-Type": "application/json", **(headers or {})}, html=False)
        try:
            return s, json.loads(t)
        except ValueError:
            return s, t


def sql(q):
    """直接查詢既有 PostgreSQL，用於核對結果。"""
    database = [os.environ["E2E_DB"]] if "E2E_DB" in os.environ else []
    return subprocess.run([os.path.expanduser("~/.config/local-mock-db/sql"), "postgres", *database], input=q, text=True, capture_output=True, check=True).stdout


def slug_of(base):
    """由工作區網址取出代號。"""
    return base.rsplit("/", 1)[1]


def state(slug):
    r = subprocess.run(["docker", "inspect", "-f", "{{.State.Status}} {{.Config.Image}}", "dbxgw-ws-" + slug], text=True, capture_output=True)
    return r.stdout.strip()


def member(admin, account):
    """登入並取得權限，回傳瀏覽器與工作區位址。"""
    b = Browser()
    _, _, t = b.login(account)
    if "进入 DBX" not in t:
        if "撤回申请" not in t:
            b.post("/request", purpose="端到端測試 " + account)
        page = admin.req(f"http://{PORTAL}/admin")[2]
        rid = re.search(rf'>{account}<.*?action="/admin/approve".*?name="id" value="(\d+)"', page, re.S)[1]
        admin.post("/admin/approve", id=rid)
    s, url, _ = b.post("/open")
    check(s == 200 and url.startswith(f"http://{PORTAL}/w/"), account + " 進入 DBX", f"{s} {url}")
    return b, url.rstrip("/")


def connection(name):
    return {"id": name, "name": name, "db_type": "postgres", "driver_profile": "postgres", "host": PG_HOST, "port": 5432,
            "username": "nobody", "password": "", "database": "mock_data", "save_password": False}


def names(b, base):
    s, v = b.api(base, "/api/connection/list")
    check(s == 200, "讀取連線清單", f"{s} {v}")
    return sorted(c["name"] for c in v)


def basic():
    anon = Browser()
    check("使用公司账号登录" in anon.req(f"http://{PORTAL}/")[2], "未登入只看到登入頁")
    check(anon.req(f"http://{PORTAL}/", headers={"Host": "evil.example:8359"})[0] == 421, "拒絕未知主機")
    admin = Browser()
    check('href="/admin"' in admin.login("admin")[2], "管理員登入")
    alice = Browser()
    t = alice.login("e2e-alice")[2]
    check("申请使用权限" in t and "进入 DBX" not in t, "新用戶必須先申請")
    check(alice.post("/open")[0] == 400, "未核准不能建立工作區")
    check(all(alice.req(f"http://{PORTAL}/admin{p}")[0] == 403 for p in ("", "/users", "/releases", "/log")), "一般用戶不能進管理頁")
    check(alice.post("/admin/approve", id=1)[0] == 403, "一般用戶不能自行核准")
    s, _, _ = alice.req(f"http://{PORTAL}/request", "POST", "purpose=xx&csrf=bad", {"Content-Type": "application/x-www-form-urlencoded"})
    check(s == 403, "拒絕錯誤的 CSRF 權杖")
    alice, a = member(admin, "e2e-alice")
    bob, b = member(admin, "e2e-bob")
    check(a != b, "每人一個工作區")
    for who, base, n in ((alice, a, "alice-db"), (bob, b, "bob-db")):
        s, v = who.api(base, "/api/connection/save", {"configs": [connection(n)]})
        check(s == 200, n + " 儲存連線", f"{s} {v}")
    check(names(alice, a) == ["alice-db"] and names(bob, b) == ["bob-db"], "兩人的連線互相隔離")
    check(Browser().api(b, "/api/connection/list", headers={"Cookie": "dbxgw_workspace=" + alice.session(a)})[0] == 401, "Alice 的會話不能用於 Bob 的工作區")
    check(alice.follow(b + "/")[0] == 403, "Alice 不能進入 Bob 的工作區")
    check(alice.api(a, "/api/connection/list", headers={"Origin": "http://evil.example"})[0] == 403, "拒絕其他網站發來的請求")
    check(alice.api(a, "/api/auth/change-password", {})[0] == 403, "不能修改 DBX 內部密碼")
    check(dbx_cookie_hidden(alice, a), "內部會話不外洩")
    slug_a, slug_b = (slug_of(x) for x in (a, b))
    ip = subprocess.run(["docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", "dbxgw-ws-" + slug_b], text=True, capture_output=True).stdout.strip()
    direct = subprocess.run(["docker", "run", "--rm", "--network", "dbxgw-net-" + slug_a, "alpine", "wget", "-T", "3", "-qO-", f"http://{ip}:4224/w/{slug_b}/api/connection/list"], text=True, capture_output=True)
    check(direct.returncode != 0 and "bob" not in direct.stdout, "繞過閘道也讀不到其他工作區", direct.stderr.strip()[-60:])
    # 長連線：收回權限後必須立即中斷。
    u = U.urlsplit(b)
    c = http.client.HTTPConnection(u.hostname, u.port, timeout=12)
    c.request("GET", u.path + "/api/events", headers={"Host": u.netloc, "Accept": "text/event-stream", "Cookie": "dbxgw_workspace=" + bob.session(b)})
    r = c.getresponse()
    check(r.status == 200, "事件串流可用")
    uid = sql("select 'id=' || id from dbx_gateway.users where account='e2e-bob';")
    t0 = time.time()
    admin.post("/admin/revoke", id=re.search(r"id=(\d+)", uid)[1])
    try:
        while r.read(256):
            pass
    except (http.client.HTTPException, OSError):
        pass
    check(time.time() - t0 < 10, "收回權限後長連線中斷", f"{time.time()-t0:.1f}s")
    check(bob.api(b, "/api/connection/list")[0] == 403 and state(slug_b).startswith("exited"), "收回權限後無法使用且容器停止", state(slug_b))
    # 閒置停止與喚醒。
    end = time.time() + 60
    while time.time() < end and state(slug_a).startswith("running"):
        time.sleep(1)
    check(state(slug_a).startswith("exited"), "閒置後自動停止")
    check(alice.api(a, "/api/ssh/prompts/pending")[0] == 503 and state(slug_a).startswith("exited"), "背景輪詢不會喚醒")
    check(alice.api(a, "/api/database-backups", {"action": "snapshot"})[0] == 503 and state(slug_a).startswith("exited"), "備份輪詢不會喚醒")
    t0 = time.time()
    check(names(alice, a) == ["alice-db"], "操作時自動喚醒且資料仍在")
    print(f"    喚醒並回應共 {time.time()-t0:.1f} 秒")
    alice.api(a, "/api/auth/logout", {})
    check(alice.api(a, "/api/connection/list")[0] == 401, "登出後會話失效")
    check("已退出登录" in alice.follow(a + "/login")[2], "登出後不會自動登回")


def websocket(b, base):
    """確認 WebSocket 可升級，且拒絕其他來源。"""
    import socket
    u = U.urlsplit(base)
    for origin, want in ((f"{u.scheme}://{u.netloc}", " 101 "), ("http://evil.example", " 403 ")):
        with socket.create_connection((u.hostname, u.port), 10) as c:
            c.sendall((f"GET {u.path}/api/redis/pubsub/ws?connectionId=none&monitor=false HTTP/1.1\r\nHost: {u.netloc}\r\nOrigin: {origin}\r\n"
                       "Connection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: MDEyMzQ1Njc4OWFiY2RlZg==\r\n"
                       f"Cookie: dbxgw_workspace={b.session(base)}\r\n\r\n").encode())
            line = c.recv(200).split(b"\r\n")[0].decode()
        check(want in line, "WebSocket" + (" 可用" if "101" in want else " 拒絕其他來源"), line)


def dbx_cookie_hidden(b, base):
    """確認瀏覽器從未收到 DBX 的內部 Cookie。"""
    return all(name != "dbx_session" for jar in b.jar.values() for name, _ in jar)


def update():
    admin = Browser()
    admin.login("admin")
    alice, a = member(admin, "e2e-alice")
    slug = slug_of(a)
    before = names(alice, a)
    old = state(slug)
    s, _, t = admin.post("/admin/publish", version="0.6.84")
    check(s == 200, "開始準備 0.6.84", t[-200:])
    end = time.time() + 60
    while time.time() < end and "approved_version|0.6.84" not in sql("\\pset format unaligned\nselect * from dbx_gateway.settings;"):
        time.sleep(1)
    check("approved_version|0.6.84" in sql("\\pset format unaligned\nselect * from dbx_gateway.settings;"), "0.6.84 通過試運行")
    admin.post("/admin/upgrade", workspace=slug)
    check(state(slug) != old and state(slug).startswith("running"), "工作區已換成新映像", state(slug))
    v = alice.api(a, "/api/version")[1]["version"]
    check(v.startswith("0.6.84") and names(alice, a) == before, "更新後資料仍在，且不必重新登入", v)
    s, _ = alice.api(a, "/api/connection/save", {"configs": [connection("after-update")]})
    check(s == 200 and "after-update" in names(alice, a), "更新後可寫入新資料")
    page = admin.req(f"http://{PORTAL}/admin/users")[2]
    gid = re.search(rf'action="/admin/restore"[^>]*>.*?value="{slug}">.*?name="id" value="(\d+)"', page, re.S)[1]
    admin.post("/admin/restore", workspace=slug, id=gid, number=1)
    check(names(alice, a) == before, "還原後回到更新前的資料")
    check(alice.api(a, "/api/version")[1]["version"].startswith("0.6.83"), "還原後使用舊版本")
    check("停留此版" in admin.req(f"http://{PORTAL}/admin/users")[2], "還原後不會自動再次更新")
    bob = sql("select 'slug=' || slug from dbx_gateway.workspaces w join dbx_gateway.users u on u.id=w.user_id where account='e2e-bob';")
    bob = re.search(r"slug=(\w+)", bob)[1]
    active = f"select 'v=' || version || '/' || number from dbx_gateway.generations g join dbx_gateway.workspaces w on w.id=workspace_id where slug='{bob}' and state='active';"
    end = time.time() + 60
    while time.time() < end and "v=0.6.84" not in sql(active):
        time.sleep(1)
    good = sql(active)
    check("v=0.6.84" in good, "閒置的工作區自動更新")
    # 製造失敗：登記一個內容與版本號不符的假版本，更新必須被檢查擋下。
    sql("insert into dbx_gateway.releases select '0.6.999',image,'approved','e2e' from dbx_gateway.releases where version='0.6.83';"
        "update dbx_gateway.settings set value='0.6.999' where key='approved_version';")
    try:
        end = time.time() + 60
        while time.time() < end and "rollout_paused" not in sql("select key from dbx_gateway.settings;"):
            time.sleep(1)
        check("更新已暂停" in admin.req(f"http://{PORTAL}/admin")[2], "更新失敗後暫停後續更新")
        check(sql(active) == good, "更新失敗後保留原版本與原資料")
        end = time.time() + 45
        volumes = [None] * 3
        while time.time() < end and len(volumes) > 2:  # 清理在暫停更新之後進行，需等待容器移除。
            time.sleep(1)
            volumes = subprocess.run(["docker", "volume", "ls", "-q", "--filter", "name=dbxgw-data-" + bob], text=True, capture_output=True).stdout.split()
        check(len(volumes) == 2, "失敗的資料副本已清除", str(volumes))
    finally:
        sql("update dbx_gateway.settings set value='0.6.84' where key='approved_version'; delete from dbx_gateway.settings where key='rollout_paused';"
            "delete from dbx_gateway.generations where version='0.6.999'; delete from dbx_gateway.releases where version='0.6.999';")


def clear_schedules(b, base):
    """刪除測試用戶的備份排程，並核對已清空。"""
    for item in b.api(base, "/api/database-backups", {"action": "snapshot"})[1]["schedules"]:
        b.api(base, "/api/database-backups", {"action": "deleteSchedule", "id": item["id"]})
    left = b.api(base, "/api/database-backups", {"action": "snapshot"})[1]["schedules"]
    check(left == [], "沒有殘留的定時備份", str(left))


def ops():
    """常駐、定時備份、閘道重啟與資料庫連線。"""
    admin = Browser()
    admin.login("admin")
    alice, a = member(admin, "e2e-alice")
    bob, b = member(admin, "e2e-bob")
    slug_a, slug_b = (slug_of(x) for x in (a, b))
    s, v = alice.api(a, "/api/connection/test", {"config": {**connection("probe"), "password": "wrong"}})
    check("password authentication failed" in json.dumps(v), "容器可連到主機上的 PostgreSQL（以錯誤密碼驗證）", f"{s} {v}")
    admin.post("/admin/mode", workspace=slug_a, mode="always")
    clear_schedules(bob, b)
    now = "2026-01-01T00:00:00Z"
    schedule = {"id": "e2e", "name": "e2e", "enabled": True, "connectionId": "bob-db", "databases": ["mock_data"], "destinationDirectory": "/app/data/backups",
                "includeStructure": True, "includeData": False, "includeObjects": False, "frequency": "daily", "intervalHours": 24, "timeOfDay": "03:00",
                "weekday": 1, "retentionCount": 1, "timeZone": "UTC", "createdAt": now, "updatedAt": now}
    s, v = bob.api(b, "/api/database-backups", {"action": "save", "schedule": schedule})
    check(s == 200, "建立定時備份", f"{s} {v}")
    websocket(alice, a)
    subprocess.run(["docker", "restart", "-t", "5", GATEWAY], check=True, capture_output=True)
    end = time.time() + 20
    while time.time() < end:
        try:
            if admin.req(f"http://{PORTAL}/")[0] == 200:
                break
        except OSError:
            time.sleep(.3)
    end = time.time() + 15
    while time.time() < end and bob.api(b, "/api/database-backups", {"action": "snapshot"})[0] != 200:
        time.sleep(.5)
    check(bob.api(b, "/api/database-backups", {"action": "snapshot"})[0] == 200, "閘道重啟後背景請求自動接回運行中的容器")
    check(alice.api(a, "/api/connection/list")[0] == 200, "閘道重啟後會話與工作區仍可用")
    time.sleep(42)  # 超過兩個閒置週期。
    check(state(slug_a).startswith("running"), "常駐工作區不因閒置停止")
    check(state(slug_b).startswith("running"), "已啟用定時備份的工作區不停止")
    admin.post("/admin/mode", workspace=slug_a, mode="ondemand")
    clear_schedules(bob, b)


{"update": update, "ops": ops}.get(sys.argv[-1], basic)()
print(f"全部通過，共 {passed} 項")
