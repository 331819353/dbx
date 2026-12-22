-- 所有資料表位於 dbx_gateway Schema，可重複執行。
CREATE TABLE IF NOT EXISTS users (
    id bigserial PRIMARY KEY,
    account text NOT NULL UNIQUE,
    display_name text NOT NULL DEFAULT '',
    is_admin boolean NOT NULL DEFAULT false,
    disabled boolean NOT NULL DEFAULT false,
    granted boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_login_at timestamptz
);
CREATE TABLE IF NOT EXISTS access_requests (
    id bigserial PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users(id),
    purpose text NOT NULL,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','approved','rejected','withdrawn')),
    decided_by bigint REFERENCES users(id),
    decision_note text NOT NULL DEFAULT '',
    decided_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
-- 每位用戶同一時間只能有一筆待審批申請。
CREATE UNIQUE INDEX IF NOT EXISTS access_requests_one_pending ON access_requests (user_id) WHERE status='pending';
-- 舊版以到期日控制權限。改為長期有效後，仍在期限內的權限轉為已核准，再移除期限欄位。
ALTER TABLE users ADD COLUMN IF NOT EXISTS granted boolean NOT NULL DEFAULT false;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='users' AND column_name='access_until') THEN
        UPDATE users SET granted=true WHERE access_until>now();
        ALTER TABLE users DROP COLUMN access_until;
    END IF;
END $$;
ALTER TABLE access_requests DROP COLUMN IF EXISTS days;
CREATE TABLE IF NOT EXISTS login_states (
    state_hash text PRIMARY KEY,
    browser_hash text NOT NULL,
    return_path text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS workspaces (
    id bigserial PRIMARY KEY,
    user_id bigint NOT NULL UNIQUE REFERENCES users(id),
    slug text NOT NULL UNIQUE,
    subnet integer NOT NULL UNIQUE CHECK (subnet BETWEEN 1 AND 4095),
    mode text NOT NULL DEFAULT 'ondemand' CHECK (mode IN ('ondemand','always')),
    hold_updates boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_active_at timestamptz
);
CREATE TABLE IF NOT EXISTS releases (
    version text PRIMARY KEY,
    image text NOT NULL,
    status text NOT NULL CHECK (status IN ('approved','failed')),
    note text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
-- generations 是工作區資料的各代版本。更新永遠寫入新一代，舊一代保留作為還原點。
CREATE TABLE IF NOT EXISTS generations (
    id bigserial PRIMARY KEY,
    workspace_id bigint NOT NULL REFERENCES workspaces(id),
    number integer NOT NULL,
    version text NOT NULL REFERENCES releases(version),
    volume text NOT NULL UNIQUE,
    state text NOT NULL CHECK (state IN ('pending','active','superseded','failed','deleted')),
    note text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, number)
);
CREATE UNIQUE INDEX IF NOT EXISTS generations_one_active ON generations (workspace_id) WHERE state='active';
-- 會話只存摘要。工作區會話以 parent 綁定入口會話，入口登出時一併刪除。
CREATE TABLE IF NOT EXISTS sessions (
    digest text PRIMARY KEY,
    parent text REFERENCES sessions(digest) ON DELETE CASCADE,
    workspace_id bigint REFERENCES workspaces(id),
    user_id bigint NOT NULL REFERENCES users(id),
    csrf text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_parent ON sessions (parent);
CREATE TABLE IF NOT EXISTS tickets (
    digest text PRIMARY KEY,
    nonce_hash text NOT NULL,
    parent text NOT NULL REFERENCES sessions(digest) ON DELETE CASCADE,
    workspace_id bigint NOT NULL REFERENCES workspaces(id),
    return_path text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS settings (key text PRIMARY KEY, value text NOT NULL);
CREATE TABLE IF NOT EXISTS audit_log (
    id bigserial PRIMARY KEY,
    at timestamptz NOT NULL DEFAULT now(),
    actor text NOT NULL,
    action text NOT NULL,
    target text NOT NULL DEFAULT '',
    detail text NOT NULL DEFAULT ''
);
