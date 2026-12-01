# Which page for what

Some Nias pages look alike at first glance. This page says what each one is for, so you open the right one and so new features land in the right place. When a feature would blur one of these lines, change this page in the same pull request.

## Table access vs DB Users & Grants

Both run `GRANT` and `REVOKE` on the database. They answer different questions.

| | Table access (`/table-access`, `/my-access`) | DB Users & Grants (`/db-users`) |
|---|---|---|
| Question it answers | Who can read or change which table, and who is asking for more? | Which database users exist, and what can each one do anywhere on the server? |
| Privileges | Only R C U D on tables and views (`SELECT`, `INSERT`, `UPDATE`, `DELETE`) | Every privilege: database, schema, table, sequence, function, `TRUNCATE`, `REFERENCES`, `TRIGGER`, MySQL `db.*` and `*.*` |
| Scope of a change | One table × one user or role at a time (in bulk) | One user across all databases; schema-wide grants and default privileges for future tables |
| Users and passwords | Read only (shows users, roles and memberships) | Create, drop, change password |
| Who uses it | Everyone (My access) and reviewers / admins | DBAs (`dbusers.manage`) |
| Requests | Users request tables; reviewers approve | None |

Rule of thumb: day-to-day "give Budi read access to `invoices`" and "who can see `salaries`?" belong in Table access. Setting up a user, a role or a whole schema (including future tables with `ALTER DEFAULT PRIVILEGES`) belongs in DB Users & Grants. New table-level request or review features go to Table access; anything about users themselves or non-table privileges goes to DB Users & Grants.

## Nias connection permissions vs database grants

A query in Nias passes two independent checks. Both must allow it.

| | Nias connection permissions | Database grants |
|---|---|---|
| Where it is set | Settings › Users / Access groups: per user and connection, `select`, `insert`, `update`, `delete`, `create`, `alter`, `drop` (`user_connections.permissions`) | On the database: `GRANT …` (Table access, DB Users & Grants, or your own SQL) |
| What it checks | The kind of statement, parsed from the SQL before it is sent (`RequireDbPermissionForSQL`) | The exact table, schema and privilege, checked by the database itself |
| Granularity | Whole connection | Per table (or finer) |
| Applies to | Everyone using Nias on that connection | The database login the query runs as (personal login, or the connection's own user) |

Use the Nias permission as a coarse gate ("this person may only read on production") and database grants for the detail ("…and only these tables"). If Nias allows a statement but the database refuses it, the error is a database `permission denied`; SQL Studio then offers **Request access to …**, which opens My access. If Nias blocks it, the message comes from Nias and an admin changes it in Settings, not in Table access.

With a connection's shared login (no personal login), database grants are the same for everyone, so only the Nias permission tells people apart.

## Monitoring pages

| Page | Shows | Source | Use it when |
|---|---|---|---|
| Health (`/health`) | Whether each saved connection answers right now, and how fast | Nias pings every connection | "Is the database up?" |
| Uptime (`/uptime`) | Up/down history, latency and TLS expiry of services | Heartbeat documents in Elasticsearch / OpenSearch (`heartbeat-*`) | "Was the service up last night?" |
| Sessions (`/database-audit`) | Who is connected to the database now, from where, running what | The database's own session views (`pg_stat_activity`, `processlist`) | "Who is on the database right now?" |
| Query performance (`/query-performance`) | Slow and failing queries | Nias audit log, plus `pg_stat_statements` / `performance_schema` when available | "What is slow?" |
| Audit log (`/audit`) | Everything people did through Nias | Nias audit log | "Who ran this, when?" |
| Row history (`/row-history`) | Before/after of rows edited in Nias | Nias row change log | "What did this row look like before?" |
| Database logs (`/database-logs`) | Slow log, error log, SQL audit of a cloud PostgreSQL | The cloud provider's log API | Logs written by the database itself |
| Log explorer (`/discover`) | Application logs | Elasticsearch / OpenSearch indices | Searching app logs across services |
| Log service (`/sls`) | Alibaba Cloud SLS logstores | SLS API | Logs kept in SLS |

New monitoring features go to the page whose *source* they read. A new source gets its own page with a distinct name (see DESIGN.md: no two pages share a label).

## Alerts and notifications

All outgoing alerts go through **Notifications** (Settings › Notification channels): features emit events, **Rules** decide which events go to which **targets** (Slack, Discord, Telegram, webhook), and the **Delivery log** records every attempt. A new feature that wants to alert someone calls `EmitNotification` with its own event type; it does not get its own channel settings. (The former Alert channels and Alert history pages were merged into it.)

## Reviews

**Approvals** (`/approvals`) is the one inbox for anything waiting for a review: SQL requests, change sets, data script runs and table access. Each kind keeps its own page for the details and actions. A new kind of request adds itself to the inbox (`handlers/approvals_inbox.go`) instead of becoming another place approvers must check.

## Scheduled and live queries

**Schedules** (`/scheduler`) has two tabs: *Scheduled* runs on the server (query checks with row-count alerts, AI summaries, dashboard reports) and keeps running when nobody is looking; *Live* re-runs a query from your browser every few seconds while the tab is open and stops when you leave. Use Live to watch something right now; **Save as schedule** when it should keep running or alert. Pipelines and Cron are not schedules of queries: Pipelines move data between systems, Cron edits crontabs on servers.

## Saved queries vs Snippets

| | Saved queries (`/saved-queries`) | Snippets (SQL editor › Snippets) |
|---|---|---|
| What it is | A finished query for one connection, to run again or reuse | A reusable piece of SQL text to insert while writing |
| Tied to a connection | Yes | No |
| Used by | Dashboards, schedules, reports, Analytics | The SQL editor only |
| Example | "Daily revenue on shop-prod" | `WHERE created_at >= now() - interval '7 days'` |

If something will be run as-is, save it as a query; if it is a building block you paste into other queries, make it a snippet. A later change may fold snippets into saved queries as a "snippet" type; until then, keep them apart.
