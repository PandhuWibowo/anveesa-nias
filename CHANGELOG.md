# Changelog

This project follows a human-readable changelog format.

## Unreleased

- Added **Table Access** for least-privilege table grants on PostgreSQL, MySQL and MariaDB (see `docs/09-table-access.md`):
  - **My access** (`/my-access`): users see their database login and roles, every table with their R C U D and where each privilege comes from, and request the tables they can't use. Query errors like `permission denied for table orders` link straight to a pre-filled request.
  - **Table access** (`/table-access`): reviewers approve requests (fully, partly, or to a role instead) and admins manage a tables × users/roles matrix with bulk grant/revoke, a change tray and a SQL preview; changes apply directly or go through approval workflows.
  - New tables added by migrations are detected every 10 minutes and listed until someone grants them (copy access from a similar table, grant to roles) or marks them not needed.
  - New permission `tableaccess.review` (Review Table Access Requests).
- Every page now has a distinct label: Database logs, Log service (Alibaba SLS), Log explorer, Server files and Bucket files instead of three "Logs" and two "Files". Removed ten unused page files.
- Added `docs/10-feature-boundaries.md`, a "which page for what" guide, and links between Table access and DB Users & Grants.
- Merged **Watchers** into **Schedules** as its *Live* tab (queries polled from the browser while the tab is open), with **Save as schedule** to turn a live query into a server-side scheduled check with alerts. `/watcher` redirects there.
- **Approvals** is now one inbox for every kind of review: SQL requests, change sets, data script runs and table access requests, split into *Waiting for me* and *My open requests*, each row opening the request on its own page. The former Approvals page is now **SQL requests** (`/sql-requests`); *Script requests* left the menu and is reached from the inbox. SQL requests, change sets and script requests accept `?id=` to open one directly, and notifications link straight to the request.
- Merged **Alert channels** and **Alert history** into **Notifications** (Settings › Notification channels). Existing Telegram, Discord, Slack and webhook channels are moved automatically on startup into notification targets with a rule for Laravel failed-job alerts (event `laravel_queue.failed_job`); the delivery log replaces alert history. Telegram targets can now post into a forum topic. The old `/alert-settings` and `/alerts` links open the matching Notifications tab.

## 1.2.0 - 2026-07-30

- Added an SFTP archive preview — viewing a `.zip`/`.tar`/`.tar.gz`/`.tgz` file lists its contents instead of refusing to preview it as binary.
- Added an **Extract** action for SFTP archives ("extract here"), with the same sudo elevation as Compress for restricted destinations.

## 1.1.2 - 2026-07-30

- Fixed the "Browse Data" grid returning inconsistent rows when sorting or paging: queries now always include a deterministic tiebreaker (the table's primary key, or a per-row fallback when there isn't one) after the requested sort column, so identical values — and the no-sort-requested case — no longer shuffle between page fetches.

## 1.1.1 - 2026-07-30

- Added sudo elevation to SFTP file uploads for destinations the SSH user can't write to directly (uploads to a writable scratch path first, then moves the file into place with sudo).
- Fixed SFTP requests hanging indefinitely with no error when the SSH connection succeeded but the SFTP subsystem never responded; now times out with a clear error.

## 1.1.0 - 2026-07-30

- Added pause, resume, cancel, and dismiss controls to the SFTP upload progress dock.

## 1.0.3 - 2026-07-30

- Extended sudo elevation to SFTP New Folder, Delete, and Rename for paths the SSH user can't write to directly.

## 1.0.2 - 2026-07-29

- Added sudo elevation to SFTP Compress for destinations the SSH user can't write to directly (matches the existing Nginx config management convention), with automatic retry-with-sudo in the UI.

## 1.0.1 - 2026-07-29

- Fixed SFTP Compress leaving a broken partial archive behind on failure, which then blocked every retry with a false "already exists" conflict.

## 1.0.0 - 2026-07-28

First stable release.

- Prepared the repository for open-source collaboration.
- Added project governance files, issue templates, security policy, and CI.
- Added dashboard and chart embed support.
- Improved dashboard export support for PDF, PNG, Excel, CSV, SQL, and JSON.
- Added SFTP file search, a read-only file preview, and folder compression (zip/tar.gz).
- Standardized search/filter, sort, and pagination across the frontend onto shared composables (`useListFilter`, `useSort`, `usePagination`) and a shared `<Pagination>` component; fixed a schema explorer sort that updated its arrow but never reordered rows.
