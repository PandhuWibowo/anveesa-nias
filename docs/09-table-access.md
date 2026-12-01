# Table Access

Table Access makes least-privilege table grants practical. With least privilege, a database login does not get every table: it gets only the tables it was granted. That is safer, but every Laravel migration that adds a table means an admin has to grant the new table to everyone who needs it, and users can't tell which tables they're missing.

Table Access fixes both sides:

- **Users** see which tables their own database login can read and change (R C U D), see the tables they can't use, and request access without writing SQL.
- **Admins** see every user and role on a connection in one matrix, grant or revoke many cells at once with a SQL preview, review requests, and get an inbox of new tables that nobody can use yet.

Every change ends as a native `GRANT` / `REVOKE` on the database. Nias stores requests and a list of known tables, never the privileges themselves: the database catalog is always the source of truth.

Supported drivers: PostgreSQL, MySQL, MariaDB.

## Concepts

### R C U D

Table Access manages four table privileges, shown everywhere with the same letters:

| Letter | Meaning | PostgreSQL / MySQL privilege |
|---|---|---|
| R | Read rows | `SELECT` |
| C | Create (insert) rows | `INSERT` |
| U | Update rows | `UPDATE` |
| D | Delete rows | `DELETE` |

Other privileges (`TRUNCATE`, `REFERENCES`, `TRIGGER`, `ALTER`, `INDEX`, …) are out of scope. Manage them in **DB Users & Grants**.

### Whose access?

Each Nias user maps to one database login per connection:

| Connection login mode | The user's database login | Can request access? |
|---|---|---|
| Any mode, and the user has a personal login (Settings › Users › connection credential) | Their own login | Yes |
| `shared`, the connection is **Private** and the user owns it | The connection's database user (they created the connection with it) | Yes |
| `per_user`, no personal login yet | None | No: My access asks them to get a login from an admin |
| `shared`, anyone else | The database user saved in the connection | No: everyone without their own login runs as it, so a grant would apply to all of them. My access is read-only and explains why |

"Shared / Private" in the connection form is the connection's visibility in Nias (who sees it in the list). It only matters here in the owner case above.

Requests always target the requester's own login. Grants are run with the connection's own (admin) login, never with the requester's.

### Where a privilege comes from

A login can hold a privilege in several ways. Table Access shows the source next to every privilege, because that is where it has to be removed:

- **granted directly** to the login on the table,
- **via role** `x` (PostgreSQL roles the login inherits; MySQL 8 and MariaDB granted roles),
- **PUBLIC** (PostgreSQL grants to everyone),
- **owner** of the table, or **superuser** (PostgreSQL),
- **database-wide** (`db.*`) or **server-wide** (`*.*`) grants (MySQL / MariaDB).

On PostgreSQL a table grant only works when the login can also use the table's schema (`USAGE`). When it can't, My access marks the table as "Missing access to the schema", and the planner adds `GRANT USAGE ON SCHEMA` automatically. When `INSERT` is granted on a table with a `serial` column, it also grants `USAGE, SELECT` on that sequence so Laravel inserts work.

## My access (users)

Route: `/my-access` (Database place, tab **My access**). Needs `connections.view`, `sqlstudio.access` or `query.execute`.

![My access](screenshots/table-access-my-access.png)

What it shows:

1. **Signed in to the database as**: your database login, whether it is your own or a shared login, and the roles it inherits.
2. **Tables you can use**: for example 4 / 11, and how many requests are still waiting.
3. **Tables**: every table and view in the chosen database with its R C U D. Green = you can, amber = requested, dashed = you can't. Filter with **All / Can access / No access**, by schema, or by name. The **Access comes from** column says why you have it.
4. **My requests**: each request with its status, what was approved, who reviewed it and their note.

Requesting access:

1. Click a dashed letter, tick a row, or press **Request** on a row. A bar shows how many tables you picked.
2. Press **Review request**. In the panel, adjust R C U D per table (or use **Read only** / **Read & write**).
3. Write why you need it (at least 10 characters; the reviewer sees it) and press **Send request**.

Reviewers get a notification. You get one when the request is granted, declined, or sent to an approval workflow. A pending request can be cancelled from **My requests**.

**From a query error.** When SQL Studio or the Query page shows `permission denied for table orders` (PostgreSQL) or `SELECT command denied … for table 'orders'` (MySQL), the error shows **Request access to orders**. It opens My access with that table and privilege already picked.

## Table access (admins and reviewers)

Route: `/table-access` (Database place, tab **Table access**). Needs `dbusers.manage` (full access) or `tableaccess.review` (review requests only).

Opening the page also checks for new tables. The header shows requests to review, new tables without access, roles / users, and tables in the database.

### Inbox

![Table access inbox](screenshots/table-access-inbox.png)

**Access requests.** Each card shows who asked, for which login, why, and per table what the login has now and what was asked. Then:

- **Approve part of it**: click a letter to leave it out. The button changes to "Approve 2 of 3".
- **Grant to a role instead**: the card says when other members of the requester's role already have this access ("3 of 4 other members of `analyst` already have this access"). Choose the role under **Grant to** so the whole team gets it and the next person doesn't need to ask.
- **Approve & grant** re-plans against the database as it is now (anything the login gained in the meantime, for example through a role, is skipped) and runs the grant. If an approval workflow applies to the connection and you are not an admin, Nias offers to send the grant to that workflow; the request shows as *In approval workflow* until it finishes.
- **Decline…** needs a short note for the requester.

**New tables without access.** Tables created since Nias started watching the database (usually by a migration) that nobody but their owner can use. Select one or more, then:

- **Copy access from** a similar existing table (Nias suggests the one with the closest name, e.g. `invoices` for `invoice_lines`): every direct grant on that table is copied.
- **Grant to…** pick users or roles and **Read only** or **Read & write**.
- **Not needed** hides tables nobody else needs (for example `jobs` or `cache`).

These actions put changes in the tray (below); nothing runs until you apply it. A new table also leaves the inbox once someone is granted access on it outside Nias.

**Recently decided** lists the last decisions with who made them.

### Who has access (matrix)

![Table access matrix](screenshots/table-access-matrix.png)

Rows are tables, columns are roles (first) and users. Each cell shows R C U D:

- solid green: granted directly,
- dashed green: through a role, PUBLIC or ownership,
- amber: requested,
- blue: staged to grant, red strike-through: staged to revoke.

Owner and superuser cells show *owner* / *super* and can't be changed. Column headers show the Nias users that log in as that database user.

Changing access:

- Click a letter to grant it, or to revoke it if it is a direct grant. Inherited privileges can't be revoked here: the tray warns you and names the role they come from.
- Click cells to select them (Cmd/Ctrl-click adds, Shift-click selects a range), or click a table name to select its row or a user/role to select its column. Then use **+R**, **+C**, **+U**, **+D**, **Read only**, **Read & write** or **Revoke all**.
- Filter tables and users, show only roles or only users, or tick **Only tables nobody has been given**.

Prefer granting to roles: one grant to a role covers every member, now and later.

### The change tray

Every change waits in the tray in the bottom-right corner. Open it to see each change, remove the ones you don't want, then **Preview SQL** to see the exact statements and any warnings. **Apply now** runs them (one transaction per PostgreSQL database). When an approval workflow applies, **Send to approval** creates approval requests instead, which run the same statements after approval. Every applied change is written to the audit log.

## New-table detection

The first time a reviewer opens Table Access on a connection and database, Nias records its tables as the baseline (nothing is flagged). Afterwards a background job rescans every tracked connection/database **every 10 minutes**, and **Check for new tables** rescans on demand. A table that appears later is flagged *new* until:

- someone grants access through Nias,
- access is granted outside Nias (any table grant to someone other than the owner), or
- an admin marks it **Not needed**.

Renamed PostgreSQL tables keep their status (tracked by OID). Dropped tables are forgotten. Reviewers get a notification when new tables are found.

## Permissions

| Permission | Allows |
|---|---|
| `connections.view`, `sqlstudio.access` or `query.execute` | My access: view own access, request, cancel own requests |
| `tableaccess.review` (*Review Table Access Requests*) | Table access page read-only: inbox, matrix, approve / decline requests, check for new tables |
| `dbusers.manage` (*Manage Database Users & Grants*) | Everything above, plus changing grants from the matrix and the new-tables inbox |

Admins have all of them. Non-admins who approve or apply grants on a connection with an approval workflow go through that workflow.

## API

All routes are under `/api/connections/{id}/table-access`.

| Method & path | Purpose | Permission |
|---|---|---|
| `GET /me?database=` | Identity, every table with effective R C U D and its source, summary | viewer |
| `GET /me/requests` | The caller's requests on this connection | viewer |
| `POST /requests` | Create a request: `{database, reason, items: [{schema, table, privileges}]}` | viewer |
| `DELETE /requests/{rid}` | Cancel the caller's pending request | viewer |
| `GET /requests?status=all` | Pending (default) or all requests | reviewer |
| `POST /requests/{rid}/decide` | `{action: approve\|reject, note, items?: [{id, privileges}], grantee?, mode?: apply\|request, workflow_id?}` | reviewer |
| `GET /matrix?database=` | Principals (with roles and linked Nias users), tables with direct grants, MySQL database/global grants, pending cells | reviewer |
| `POST /plan` | `{database, changes: [{principal, schema, table, grant, revoke}], mode: preview\|apply\|request}` | `dbusers.manage` |
| `GET /inbox` | Pending / in-approval requests, recent decisions, new tables | reviewer |
| `POST /scan` | `{database}`: look for new tables now (first call sets the baseline) | reviewer |
| `POST /new-tables/dismiss` | `{ids}`: mark new tables as not needed | `dbusers.manage` |

Request statuses: `pending` → `granted` | `rejected` | `failed`, or `pending` → `in_approval` → `granted` | `rejected` | `failed`; `cancelled` by the requester.

## Implementation notes

- Backend: `server/handlers/table_access_model.go` (reads the catalog, computes effective privileges, plans statements), `table_access.go` (HTTP handlers), `table_access_scanner.go` (snapshot and 10-minute worker). Tests: `table_access_test.go`; set `NIAS_TEST_TARGET_PG_URL` to run the PostgreSQL integration test against a throwaway database.
- PostgreSQL reads `pg_roles`, `pg_auth_members` (respecting `NOINHERIT`), `pg_class.relacl`, `pg_namespace.nspacl` and `pg_depend` (serial sequences). Partitions are hidden; grants go on the partitioned parent.
- MySQL / MariaDB read `mysql.user`, `mysql.db` (with `%` / `_` patterns), `mysql.tables_priv`, `mysql.role_edges` (MySQL 8) and `mysql.roles_mapping` (MariaDB). The connection login needs `SELECT` on the `mysql` schema. Granted roles are treated as active.
- Statements run through the same executor and approval script format (`-- nias:db-access database=<db>`) as DB Users & Grants.
- Internal tables: `table_access_request`, `table_access_request_item`, `table_access_snapshot`.
- Frontend: `web/src/views/MyAccessView.vue`, `web/src/views/TableAccessView.vue`, `web/src/composables/useTableAccess.ts`, `web/src/components/ui/PermissionDeniedHint.vue`.

## Limitations

- Only R C U D on tables and views; no column or row-level grants.
- PostgreSQL connections that go through an SSH tunnel can only manage their own database (same limit as DB Users & Grants).
- Not yet available: time-limited access with automatic revoke, rules that grant new tables automatically, and triggering the new-table check from CI after `php artisan migrate`. On PostgreSQL, `ALTER DEFAULT PRIVILEGES` (DB Users & Grants › Grant access › include future tables) can already cover new tables for a role.
