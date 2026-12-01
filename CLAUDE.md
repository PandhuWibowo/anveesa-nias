# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What This Is

Anveesa Nias is an open-source internal developer platform (IDP). A Go HTTP API (`server/`) serves a Vue 3 + Vite frontend (`web/`). The app connects to user databases (PostgreSQL, MySQL, SQLite, SQL Server) and also uses its own internal database (`DB_DRIVER` = `sqlite`, `postgres` or `mysql`; `.env.example` defaults to SQLite) to store users, connections, audit logs, etc.

## Commands

### Development

```bash
make dev          # Start both backend (port 8080) and frontend (port 5173) concurrently
make dev-server   # Backend only
make dev-web      # Frontend only
make install      # Install all dependencies (npm + go mod tidy)
```

### Build

```bash
make build        # Build frontend (web/dist/) and backend binary (bin/nias)
make build-prod   # Same but with version/buildTime linker flags
```

### Tests & Linting

```bash
make test                                    # Backend go test + frontend type-check
make lint                                    # go vet + eslint

# Backend only
cd server && go test ./...
cd server && go test -run TestFunctionName ./path/to/package

# Frontend only
cd web && npm run type-check                 # vue-tsc
cd web && npm run lint                       # eslint
cd web && npm run format                     # prettier
```

### Environment Setup

Copy `.env.example` to `.env` and set at minimum:
- `DATABASE_URL` — internal app DB connection string
- `DB_DRIVER` — `sqlite`, `postgres` or `mysql`
- `JWT_SECRET` — at least 32 chars in production
- `NIAS_ENCRYPTION_KEY` — exactly 32 chars (encrypts stored DB credentials)

Generate secrets: `make secrets`

## Architecture

### Backend (`server/`)

- **`main.go`** — single file containing `main()`, `registerRoutes()`, and local helpers. All route registration lives here. Uses stdlib `net/http` with `http.ServeMux`; no external router framework.
- **`config/config.go`** — loads all config from env vars; validates required fields; accepts `DB_DRIVER` = `sqlite`, `postgres` or `mysql` (defaults to `postgres` when unset).
- **`db/db.go`** — initializes the internal app DB, runs inline migrations (no migration tool), seeds the default admin user. The global `db.DB *sql.DB` is used directly throughout.
- **`handlers/`** — one file per feature area (e.g. `connections.go`, `auth.go`, `analytics_dashboards.go`, `connection_templates.go`). Each handler is a function returning `http.HandlerFunc`. `models.go` defines shared types, all permission constants, and `DbPerm`/`AppPerm` helpers.
- **`middleware/`** — `InjectUserContext` extracts JWT claims and injects them into `context.Context`; `RequireAppPermission` / `RequireAnyAppPermission` gate handlers by app-level permission strings; `RequireDbPermission` gates by per-connection DB operation permissions; `CORS`, `SecurityHeaders`, `Recovery`, and rate limiters wrap the global handler.
- **`cache/`** — `Store` interface with two backends: `MemoryStore` (default) and `RedisStore`. Initialized once at startup; falls back to memory if Redis is unreachable.

### Permission Model

Two independent permission layers:

1. **App permissions** — string constants defined in `handlers/models.go` (e.g. `"connections.view"`, `"query.execute"`, `"dashboards.manage"`). Stored per-user/role in the internal DB. Enforced by `mw.RequireAnyAppPermission` middleware.
2. **DB permissions** — `DbPerm` type (`select`, `insert`, `update`, `delete`, `create`, `alter`, `drop`). Per-connection, per-user grants. Enforced by `mw.RequireDbPermission` / `mw.RequireDbPermissionForSQL` which parses the SQL statement to detect required permission.

Connection credentials are AES-encrypted at rest using `NIAS_ENCRYPTION_KEY`.

### Frontend (`web/src/`)

- **`router/index.ts`** — Vue Router with `requiresAuth` and `requiredPermissionsAny` meta. Route guard redirects unauthenticated users to `/login` and unauthorized users to `/welcome`. Navigation events are sent to `/api/audit/access` via `router.afterEach`.
- **`layouts/AppLayout.vue`** — wraps all authenticated views: the sidebar (`components/layout/AppSidebar.vue`) lists a few *places* (Home, a connection place named after the active connection's driver, Analytics, Changes, Automation, Monitoring, Infrastructure, Settings); each place's pages render as tabs across the top of the content panel (`components/layout/SectionTabs.vue`); ⌘K opens the command palette (`components/layout/CommandPalette.vue`). All of it reads `NAV_SECTIONS` in `src/navigation.ts` — add a new page there, in exactly one section, with its `permissionsAny` (and `drivers` for connection tools).
- **`DESIGN.md`** (repo root) — the design direction: Anveesa family palette (sky accent, navy canvas, Nias pink signature on the mark only), Figtree / Fraunces / IBM Plex Mono, layout and component rules. Read it before UI work.
- **`i18n/`**: dependency-free i18n (English + 简体中文). `t('key')` for UI strings (keys typed from `locales/en.ts`), `tr('nav.<key>', label)` / `itemLabel` / `sectionLabel` for navigation. Language is detected from the browser, saved in `localStorage` (`nias-locale`), and switched with `LanguageMenu.vue`. Untranslated strings fall back to English. See DESIGN.md › Languages.
- **`styles/main.css`** — design tokens (light/dark) and shared classes (`page-hero`, `page-panel`, `page-card`, `page-tabs`, `base-btn`, `base-input`, `modal`, `badge`). Sky `--accent` is the only accent; new code uses the family token names (`--canvas`, `--bg`, `--surface`, `--text`, `--accent`); old names are aliases.
- **Shared UI** — `components/ui/EmptyState.vue` for every empty / not-configured state (what's missing + one action); `components/ui/ConnectionGate.vue` for pages that need a connection of a given driver (lists matching connections or deep-links to `/connections?new=1&driver=…`). `/ssh-hosts?new=1` and `/kube-clusters?new=1` open their add forms directly.
- **`views/`** — one large `.vue` file per page/feature. Many are 30–100 KB; they contain all component logic, template, and styles for that feature.
- **`composables/`** — shared reactive state and API calls (`useAuth`, `useConnections`, `usePermissions`, `useSchema`, etc.). Components call these rather than making axios calls directly.

### Connection Pool (`handlers/pool.go`)

Maintains a pool of live `*sql.DB` connections to user databases. Connections are opened on first use and reused across requests. SSH tunnel support is included for tunneled connections.

### Connection Templates (`handlers/connection_templates.go`)

Reusable presets that store `driver + host + port + database + ssl + ssh_host/port/user + tags` — everything except credentials. Exposed as `GET/POST /api/connection-templates` and `PUT/DELETE /api/connection-templates/{id}`. The frontend `ConnectionsView.vue` has a "Load template" picker and "Save as template" button in the new-connection form. Table: `connection_templates` (no username/password stored).

### Key Integrations

Before adding a feature next to an existing one, read `docs/10-feature-boundaries.md` (which page owns what: Table access vs DB Users & Grants, Nias connection permissions vs database grants, monitoring pages, notifications, approvals, schedules, saved queries vs snippets) and keep it current.


- **Alibaba Cloud SLS**: `handlers/sls.go` is the `alibaba_sls` connection type: host is the region endpoint, database is the SLS project, username/password are the AccessKey pair (secret AES-encrypted like other credentials). Requests go to `{project}.{endpoint}` signed with the SLS v1 HMAC-SHA1 scheme (no SDK; endpoints, signing and lz4 handling mirror `aliyun-log-go-sdk`). Read-only: `GET /api/connections/{id}/sls/logstores`, `POST .../sls/logs` (GetLogs v3, 100 lines per page), `POST .../sls/histogram`. `SLSView.vue` (connection tool "Logs") lists logstores and runs a query over a quick time range with a histogram and expandable rows. Permissions: `connections.view` or `schema.browse`, same as search.
- **DB Users & Grants** — `handlers/db_users.go` + `handlers/db_users_access.go`, `DbUsersView.vue` (connection tool for postgres/mysql/mariadb, permission `dbusers.manage`). Every grant change is first *planned* into exact SQL batches grouped by target database (PostgreSQL schema/table GRANTs must run inside that database; other databases are opened via `openTempConn`, not possible through SSH tunnels). Endpoints accept `mode`: `preview` (return SQL), `apply` (execute; 409 when a non-admin has an applicable approval workflow), `request` (create approval request(s)). `PUT .../db-users/{u}/grants` diffs the privilege matrix across all reachable databases; `POST .../db-users/{u}/access` is the "Grant access" wizard (schema USAGE + ALL TABLES/SEQUENCES IN SCHEMA + ALTER DEFAULT PRIVILEGES [FOR ROLE], or MySQL `db.*`); `GET .../default-privileges` reads `pg_default_acl`. Approval statements start with `-- nias:db-access database=<db>` and `ExecuteApprovalRequest` runs them line by line in that database. Deep link: `/db-users?conn=ID&user=U&db=D&schema=S&grant=1`.
- **Table Access** — least-privilege table grants (R C U D = SELECT/INSERT/UPDATE/DELETE) for postgres/mysql/mariadb; full guide in `docs/09-table-access.md`. `handlers/table_access_model.go` reads the catalog (PG: `pg_roles`/`pg_auth_members`/`relacl`/`nspacl`/serial sequences; MySQL: `mysql.user`/`db`/`tables_priv`/role tables), computes effective privileges with their source (direct, role, PUBLIC, owner, superuser, db-wide, global) and plans GRANT/REVOKE (adds schema `USAGE` and serial-sequence `USAGE, SELECT` on PG; only revokes direct table grants). `handlers/table_access.go`: `GET .../table-access/me` (identity from `user_connection_credentials`, or the connection's own user when the caller owns a private connection; requests only allowed with such a personal login, never on the connection's shared user), `POST .../requests` (always for the caller's own login), `POST .../requests/{rid}/decide` (partial approve, grant to a role instead, re-planned against the live DB; non-admins go through approval workflows via the same `-- nias:db-access` scripts), `GET .../matrix`, `POST .../plan` (`preview|apply|request`), `GET .../inbox`, `POST .../scan`, `POST .../new-tables/dismiss`. `handlers/table_access_scanner.go` keeps `table_access_snapshot` (first scan = baseline, later tables = `new` until granted/dismissed) and rescans tracked pairs every 10 minutes. Tables: `table_access_request`, `table_access_request_item`, `table_access_snapshot`. Permissions: viewers (`connections.view`/`sqlstudio.access`/`query.execute`) use My access; `tableaccess.review` reviews; `dbusers.manage` changes grants. UI: `MyAccessView.vue` (`/my-access`), `TableAccessView.vue` (`/table-access`, inbox + matrix + change tray), `composables/useTableAccess.ts`, `components/ui/PermissionDeniedHint.vue` (adds "Request access to X" to `permission denied` query errors).
- **Kafka** — `handlers/kafka.go` for topic browsing, message production/consumption.
- **Redis** — `handlers/redis.go` for key browsing and ops (separate from the app's own cache).
- **Laravel Queue** — `handlers/laravel_queue.go` for queue monitoring and job management. Failed-job alerts (`laravel_failed_job_alert.go`) are emitted as notifications (event `laravel_queue.failed_job`).
- **Notifications** — the one place for outgoing alerts: `handlers/notifications.go` (`EmitNotification` → in-app inbox + `notification_rules` that route events to `notification_targets`: Slack, Discord, Telegram incl. forum topics, webhooks; `notification_deliveries` is the delivery log with retries). UI: `NotificationsView.vue` (tabs inbox / integrations / rules / deliveries; `?tab=` selects one), linked from Settings as "Notification channels". The old Settings › Alert channels + Alert history pages are gone: `MigrateAlertSettingsToNotifications` (startup, once) copies their channels into targets with a `laravel_queue.failed_job` rule; `alert_settings.go` only reads the old rows for that.
- **AI** — `handlers/ai.go` for AI-assisted SQL/analytics; provider configured via `AI_API_KEY`, `AI_BASE_URL`, `AI_MODEL` env vars.
- **Scheduler** — `handlers/scheduler.go` for cron-style scheduled queries.
- **Cron / Scheduler (servers)** — `handlers/cron.go` is a **native crontab manager**: it reads and edits each server's own crontab live over SSH rather than storing jobs in Anveesa (so schedulers already on the VMs show up and are editable). No cron DB tables. It **reuses the shared SSH Hosts (`docker_hosts`)** as targets — `GET /api/cron/hosts` is a cron-permissioned pick-list over `docker_hosts` (so cron users don't need Docker perms), and all SSH work loads the host via `loadDockerHost` + `sshClientForHost`. Endpoints: `GET /api/cron/hosts/{id}/crontab` runs `crontab -l` (plus a best-effort read-only cat of `/etc/crontab` + `/etc/cron.d/*` as `system_crontab`); `PUT .../crontab` writes the connecting user's crontab back via `crontab -` (stdin), surfacing crontab's own validation errors; `POST .../run` executes one command immediately. `runSSHCommand` captures stdout/stderr + exit code with a timeout that kills the session (non-zero exit is an outcome, not a transport error). Crontab parsing/serialization (into editable entries + preserved comment/env lines, with disable = comment-out) lives in the frontend `CronView.vue`, which is a host list + per-host table/raw crontab editor with run-now output. Permissions: `cron.view`, `cron.manage`, `cron.exec` (run-now, high-risk).
- **Approval Workflows** — `handlers/workflow_approval.go` for multi-step query approval flows. **Approvals inbox** (`handlers/approvals_inbox.go`, `GET /api/approvals/inbox` → `{waiting, mine}`; `ApprovalsInboxView.vue` at `/approvals`) lists every open review across SQL requests (`query_approval_request`), change sets, data script runs (`data_change_plans`) and table access requests; "waiting" = caller is an approver of the current workflow step (admins: all; table access: reviewers). Rows deep-link to each kind's own page: `/sql-requests?id=` (the old Approvals page, `ApprovalRequestsView.vue`), `/change-sets?id=`, `/data-script-requests?id=` (no longer in the menu), `/table-access?conn=`. Backup download requests are left out because their review UI is disabled.
- **Nginx** — `handlers/nginx.go` for SSH-based nginx config management, site toggling, log streaming, cert inspection, and fleet health. `NginxView.vue` tracks `hostStatus` (`unknown | connecting | connected | error`) via `GET /api/docker/hosts/{id}/ping`; Connect/Disconnect buttons control the active SSH session.
- **Docker** — `handlers/docker.go` for managing remote Docker daemons over SSH (containers, images, volumes, networks, compose, exec terminal). Hosts stored in `docker_hosts` table with AES-encrypted SSH credentials.
- **Kubernetes** — `handlers/kube.go` + `handlers/kube_exec.go` for read-only management of ACK/CCE (or any) clusters via a stored kubeconfig (AES-encrypted in `kube_clusters`). A lightweight REST client parses the kubeconfig (client-cert or token auth, no exec plugins / `client-go`) and reads nodes, namespaces, pods, deployments, statefulsets, daemonsets, jobs, cronjobs, services, ingresses, configmaps, secrets (masked), pvcs, events, and pod logs; plus a Describe (YAML) view, live log follow, and an exec terminal over WebSocket. Permissions: `kube.view`, `kube.manage`, `kube.exec` (high-risk). WS endpoints (`.../logstream`, `.../exec`) self-auth via `?token=` with an admin bypass mirroring the HTTP middleware. `KubernetesView.vue` is a Lens-style page (left resource sidebar); `KubeClustersView.vue` manages cluster connections. The `provider` field (alibaba/huawei/other) is informational and leaves room to add cloud-API cluster discovery later.
