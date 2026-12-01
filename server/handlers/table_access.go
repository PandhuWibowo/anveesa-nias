package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	appdb "github.com/anveesa/nias/db"
)

// ── Table Access: HTTP handlers ──────────────────────────────────────
//
// Routes (all under /api/connections/{id}/table-access):
//
//	GET    /me                       my DB identity + every table with my R C U D
//	GET    /me/requests              my requests on this connection
//	POST   /requests                 request table privileges for my own DB login
//	DELETE /requests/{rid}           cancel my pending request
//	GET    /requests?status=         reviewer: list requests (pending | all)
//	POST   /requests/{rid}/decide    reviewer: approve (fully, partly, or to a role) or reject
//	GET    /matrix                   reviewer: tables × principals with direct grants
//	POST   /plan                     admin: changes → SQL; mode preview | apply | request
//	GET    /inbox                    reviewer: pending requests + new tables
//	POST   /scan                     reviewer: look for new tables now
//	POST   /new-tables/dismiss       admin: hide new tables that need no grants
//
// Grants run with the connection's own (admin) login, never with the
// requester's. A request always targets the requester's own DB login.

const taMaxRequestsPerHour = 20

func taNow() string { return time.Now().UTC().Format("2006-01-02 15:04:05") }

// taSubPath returns the path segments after ".../table-access/".
func taSubPath(path string) []string {
	i := strings.Index(path, "/table-access")
	if i < 0 {
		return nil
	}
	rest := strings.Trim(path[i+len("/table-access"):], "/")
	if rest == "" {
		return nil
	}
	return strings.Split(rest, "/")
}

type taConn struct {
	ID       int64
	Name     string
	Driver   string
	Username string
	Database string
	AuthMode string
	// Visibility/OwnerID: a private connection's own login counts as its
	// owner's personal login (see taIdentityFor).
	Visibility string
	OwnerID    int64
}

func taLoadConn(connID int64) (*taConn, error) {
	c := &taConn{ID: connID}
	err := appdb.DB.QueryRow(appdb.ConvertQuery(`
		SELECT name, driver, COALESCE(username,''), COALESCE(database,''), COALESCE(auth_mode,'shared'),
		       COALESCE(visibility,'shared'), COALESCE(owner_id,0)
		FROM connections WHERE id=?`), connID).Scan(&c.Name, &c.Driver, &c.Username, &c.Database, &c.AuthMode, &c.Visibility, &c.OwnerID)
	if err != nil {
		return nil, fmt.Errorf("connection not found")
	}
	if c.AuthMode == "" {
		c.AuthMode = "shared"
	}
	return c, nil
}

// taCanUseConn mirrors RequireConnectionAccess for handlers routed through the
// header-based permission middleware.
func taCanUseConn(r *http.Request, connID int64) bool {
	if !isAuthEnabled() {
		return true
	}
	userID, _, role := currentUserFromHeaders(r)
	if role == "admin" {
		return true
	}
	if userID == 0 {
		return false
	}
	ids, err := appdb.GetAccessibleConnectionIDs(userID, role)
	if err != nil {
		return false
	}
	if ids == nil {
		return true
	}
	for _, id := range ids {
		if id == connID {
			return true
		}
	}
	return false
}

// taIsReviewer: admins, dbusers.manage and tableaccess.review.
func taIsReviewer(userID int64, role string) bool {
	if !isAuthEnabled() || role == "admin" {
		return true
	}
	return appdb.HasUserAppPermission(userID, PermDBUsersManage) || appdb.HasUserAppPermission(userID, PermTableAccessReview)
}

func taCanManage(userID int64, role string) bool {
	if !isAuthEnabled() || role == "admin" {
		return true
	}
	return appdb.HasUserAppPermission(userID, PermDBUsersManage)
}

// taReviewerIDs lists active users who may review requests (for notifications).
func taReviewerIDs() []int64 {
	rows, err := appdb.DB.Query(appdb.ConvertQuery(`SELECT id FROM users WHERE COALESCE(is_active, 1) = 1`))
	if err != nil {
		return nil
	}
	var all []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			all = append(all, id)
		}
	}
	rows.Close()
	var out []int64
	for _, id := range all {
		role, _ := appdb.GetUserRole(id)
		if role == "admin" || appdb.HasUserAppPermission(id, PermDBUsersManage) || appdb.HasUserAppPermission(id, PermTableAccessReview) {
			out = append(out, id)
		}
	}
	return out
}

// taOpen picks the database to inspect. pooled is the connection's own pool
// (pass it to execGrantBatches); db is where the catalog is read and must be
// closed with closeFn.
func taOpen(ctx context.Context, conn *taConn, requested string) (pooled, db *sql.DB, database string, databases []string, closeFn func(), err error) {
	closeFn = func() {}
	pooled, driver, err := GetDB(conn.ID)
	if err != nil {
		return nil, nil, "", nil, closeFn, err
	}
	conn.Driver = driver
	requested = strings.TrimSpace(requested)

	switch driver {
	case "postgres":
		cur := pgCurrentDatabase(ctx, pooled)
		databases = []string{cur}
		if !connUsesSSH(conn.ID) {
			if rows, qerr := pooled.QueryContext(ctx, `
				SELECT datname FROM pg_database
				WHERE NOT datistemplate AND datallowconn
				  AND has_database_privilege(current_user, datname, 'CONNECT')
				ORDER BY datname LIMIT 200`); qerr == nil {
				databases = nil
				for rows.Next() {
					var n string
					if rows.Scan(&n) == nil {
						databases = append(databases, n)
					}
				}
				rows.Close()
			}
		}
		target := requested
		if target == "" {
			target = cur
		}
		if !containsStr(databases, target) {
			return nil, nil, "", databases, closeFn, fmt.Errorf("database %q is not reachable from this connection", target)
		}
		if target == cur {
			return pooled, pooled, cur, databases, closeFn, nil
		}
		tc, _, oerr := openTempConn(conn.ID, target)
		if oerr != nil {
			return nil, nil, "", databases, closeFn, fmt.Errorf("cannot connect to database %q: %w", target, oerr)
		}
		return pooled, tc, target, databases, func() { tc.Close() }, nil

	case "mysql", "mariadb":
		if rows, qerr := pooled.QueryContext(ctx, `SHOW DATABASES`); qerr == nil {
			for rows.Next() {
				var n string
				if rows.Scan(&n) == nil {
					switch strings.ToLower(n) {
					case "information_schema", "performance_schema", "mysql", "sys":
					default:
						databases = append(databases, n)
					}
				}
			}
			rows.Close()
		}
		target := requested
		if target == "" && containsStr(databases, conn.Database) {
			target = conn.Database
		}
		if target == "" && len(databases) > 0 {
			target = databases[0]
		}
		if target == "" || !containsStr(databases, target) {
			return nil, nil, "", databases, closeFn, fmt.Errorf("choose a database")
		}
		return pooled, pooled, target, databases, closeFn, nil
	}
	return nil, nil, "", nil, closeFn, fmt.Errorf("table access is only supported for PostgreSQL, MySQL and MariaDB")
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// taResolvePrincipal finds a DB login by name. MySQL accounts are user@host;
// prefer the '%' host when several exist.
func taResolvePrincipal(m *taModel, name string) *taPrincipal {
	if name == "" {
		return nil
	}
	if m.Driver == "postgres" {
		return m.principal(name)
	}
	var best *taPrincipal
	for _, p := range m.Principals {
		if p.Name != name || p.IsRole {
			continue
		}
		if p.Host == "%" {
			return p
		}
		if best == nil {
			best = p
		}
	}
	return best
}

func taWriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	if status != http.StatusOK {
		w.WriteHeader(status)
	}
	json.NewEncoder(w).Encode(v)
}

func taError(w http.ResponseWriter, status int, msg string) {
	http.Error(w, jsonError(msg), status)
}

// ── Identity ─────────────────────────────────────────────────────────

type taIdentity struct {
	AuthMode         string   `json:"auth_mode"`
	HasPersonalLogin bool     `json:"has_personal_login"`
	Principal        string   `json:"principal"`
	DBUser           string   `json:"db_user"`
	Host             string   `json:"host,omitempty"`
	DirectRoles      []string `json:"direct_roles"`
	Roles            []string `json:"roles"`
	IsSuperuser      bool     `json:"is_superuser"`
	// LoginSource says where the login comes from:
	// personal (Settings › Users credential) | private_owner (the login of a
	// private connection the user owns) | connection (the connection's
	// login, used by everyone without a personal one) | none
	LoginSource string `json:"login_source"`
	CanRequest  bool   `json:"can_request"`
	// Reason explains why requests are disabled:
	// shared_login | no_login | login_not_found
	Reason string `json:"reason,omitempty"`
}

func taIdentityFor(r *http.Request, conn *taConn, m *taModel) (taIdentity, *taPrincipal) {
	id := taIdentity{AuthMode: conn.AuthMode, DirectRoles: []string{}, Roles: []string{}}
	userID, _, _ := currentUserFromHeaders(r)
	dbUser, _, personal := loadUserConnCredential(userID, conn.ID)
	switch {
	case personal:
		id.HasPersonalLogin = true
		id.DBUser = dbUser
		id.LoginSource = "personal"
	case conn.AuthMode == "per_user":
		id.Reason = "no_login"
		id.LoginSource = "none"
		return id, nil
	case conn.Visibility == "private" && userID > 0 && conn.OwnerID == userID:
		// The owner made this private connection with their own database
		// login (e.g. production_kiki_user), so it is theirs to request for.
		id.HasPersonalLogin = true
		id.DBUser = conn.Username
		id.LoginSource = "private_owner"
	default:
		id.DBUser = conn.Username
		id.Reason = "shared_login"
		id.LoginSource = "connection"
	}
	p := taResolvePrincipal(m, id.DBUser)
	if p == nil {
		if id.Reason == "" {
			id.Reason = "login_not_found"
		}
		return id, nil
	}
	id.Principal = p.Key
	id.Host = p.Host
	id.DirectRoles = append(id.DirectRoles, p.MemberOf...)
	id.Roles = append(id.Roles, p.Inherits...)
	id.IsSuperuser = p.IsSuperuser
	id.CanRequest = id.HasPersonalLogin
	return id, p
}

// ── GET /me ──────────────────────────────────────────────────────────

type taMyTable struct {
	Schema      string                  `json:"schema"`
	Name        string                  `json:"name"`
	Kind        string                  `json:"kind"`
	Rows        int64                   `json:"rows"`
	Comment     string                  `json:"comment,omitempty"`
	Privileges  map[string]*taPrivState `json:"privileges"`
	SchemaUsage bool                    `json:"schema_usage"`
	Pending     []string                `json:"pending"`
}

func TableAccessMe() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		connID, err := dbConnIDFromPath(r.URL.Path)
		if err != nil {
			taError(w, http.StatusBadRequest, "invalid connection id")
			return
		}
		if !taCanUseConn(r, connID) {
			taError(w, http.StatusForbidden, "you do not have access to this connection")
			return
		}
		conn, err := taLoadConn(connID)
		if err != nil {
			taError(w, http.StatusNotFound, err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		_, db, database, databases, closeFn, err := taOpen(ctx, conn, r.URL.Query().Get("database"))
		defer closeFn()
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}
		m, err := loadTableAccessModel(ctx, db, conn.Driver, database)
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}
		identity, p := taIdentityFor(r, conn, m)
		userID, _, _ := currentUserFromHeaders(r)
		refreshTableAccessApprovals(connID)
		pending := taPendingFor(connID, database, userID)

		tables := make([]taMyTable, 0, len(m.Tables))
		accessible := 0
		for _, t := range m.Tables {
			row := taMyTable{Schema: t.Schema, Name: t.Name, Kind: t.Kind, Rows: t.Rows, Comment: t.Comment, Pending: pending[t.qualified()]}
			if row.Pending == nil {
				row.Pending = []string{}
			}
			row.Privileges = m.effective(p, t)
			row.SchemaUsage = m.schemaUsage(p, t.Schema)
			for _, st := range row.Privileges {
				if st.Has && row.SchemaUsage {
					accessible++
					break
				}
			}
			tables = append(tables, row)
		}
		var pendingCount int
		_ = appdb.DB.QueryRow(appdb.ConvertQuery(`
			SELECT COUNT(*) FROM table_access_request
			WHERE conn_id=? AND requester_id=? AND status IN ('pending','in_approval')`), connID, userID).Scan(&pendingCount)

		taWriteJSON(w, http.StatusOK, map[string]any{
			"connection": map[string]any{"id": conn.ID, "name": conn.Name, "driver": conn.Driver},
			"database":   database,
			"databases":  databases,
			"identity":   identity,
			"tables":     tables,
			"summary": map[string]int{
				"total":            len(m.Tables),
				"accessible":       accessible,
				"pending_requests": pendingCount,
			},
		})
	}
}

// taPendingFor: table -> privileges the user is still waiting for.
func taPendingFor(connID int64, database string, userID int64) map[string][]string {
	out := map[string][]string{}
	rows, err := appdb.DB.Query(appdb.ConvertQuery(`
		SELECT i.schema_name, i.table_name, i.privileges
		FROM table_access_request_item i
		JOIN table_access_request r ON r.id = i.request_id
		WHERE r.conn_id=? AND r.database_name=? AND r.requester_id=? AND r.status IN ('pending','in_approval')`), connID, database, userID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var schema, table, privs string
		if rows.Scan(&schema, &table, &privs) != nil {
			continue
		}
		k := schema + "." + table
		for _, p := range taDecodePrivs(privs) {
			if !hasPriv(out[k], p) {
				out[k] = append(out[k], p)
			}
		}
	}
	return out
}

func taDecodePrivs(s string) []string {
	var out []string
	_ = json.Unmarshal([]byte(s), &out)
	return normalizeTAPrivs(out)
}

func taEncodePrivs(p []string) string {
	p = normalizeTAPrivs(p)
	if p == nil {
		p = []string{}
	}
	b, _ := json.Marshal(p)
	return string(b)
}

// ── Requests ─────────────────────────────────────────────────────────

type taRequestItem struct {
	ID                int64    `json:"id"`
	Schema            string   `json:"schema"`
	Table             string   `json:"table"`
	Privileges        []string `json:"privileges"`
	GrantedPrivileges []string `json:"granted_privileges"`
}

type taRequest struct {
	ID                 int64           `json:"id"`
	ConnID             int64           `json:"conn_id"`
	Database           string          `json:"database"`
	RequesterID        int64           `json:"requester_id"`
	RequesterName      string          `json:"requester_name"`
	Grantee            string          `json:"grantee"`
	Reason             string          `json:"reason"`
	Status             string          `json:"status"`
	GrantedTo          string          `json:"granted_to"`
	DecidedBy          string          `json:"decided_by"`
	DecisionNote       string          `json:"decision_note"`
	ApprovalRequestIDs []int64         `json:"approval_request_ids"`
	Error              string          `json:"error,omitempty"`
	CreatedAt          string          `json:"created_at"`
	UpdatedAt          string          `json:"updated_at"`
	DecidedAt          string          `json:"decided_at,omitempty"`
	Items              []taRequestItem `json:"items"`
}

const taRequestCols = `id, conn_id, database_name, requester_id, requester_name, grantee, reason, status,
	granted_to, decided_by, decision_note, approval_request_ids, error,
	COALESCE(CAST(created_at AS TEXT),''), COALESCE(CAST(updated_at AS TEXT),''), COALESCE(CAST(decided_at AS TEXT),'')`

func taRequestColsFor() string {
	if appdb.IsMySQL() {
		return strings.ReplaceAll(taRequestCols, "AS TEXT", "AS CHAR")
	}
	return taRequestCols
}

func taParseIDs(s string) []int64 {
	out := []int64{}
	for _, part := range strings.Split(s, ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

func taJoinIDs(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

func taQueryRequests(where string, args ...any) ([]taRequest, error) {
	rows, err := appdb.DB.Query(appdb.ConvertQuery(`SELECT `+taRequestColsFor()+` FROM table_access_request WHERE `+where), args...)
	if err != nil {
		return nil, err
	}
	var out []taRequest
	for rows.Next() {
		var q taRequest
		var ids string
		if err := rows.Scan(&q.ID, &q.ConnID, &q.Database, &q.RequesterID, &q.RequesterName, &q.Grantee, &q.Reason, &q.Status,
			&q.GrantedTo, &q.DecidedBy, &q.DecisionNote, &ids, &q.Error, &q.CreatedAt, &q.UpdatedAt, &q.DecidedAt); err != nil {
			rows.Close()
			return nil, err
		}
		q.ApprovalRequestIDs = taParseIDs(ids)
		q.Items = []taRequestItem{}
		out = append(out, q)
	}
	rows.Close()
	if len(out) == 0 {
		return []taRequest{}, nil
	}
	idx := map[int64]int{}
	ids := make([]string, len(out))
	for i, q := range out {
		idx[q.ID] = i
		ids[i] = strconv.FormatInt(q.ID, 10)
	}
	irows, err := appdb.DB.Query(`SELECT id, request_id, schema_name, table_name, privileges, granted_privileges
		FROM table_access_request_item WHERE request_id IN (` + strings.Join(ids, ",") + `) ORDER BY id`)
	if err == nil {
		for irows.Next() {
			var it taRequestItem
			var reqID int64
			var privs, granted string
			if irows.Scan(&it.ID, &reqID, &it.Schema, &it.Table, &privs, &granted) != nil {
				continue
			}
			it.Privileges = taDecodePrivs(privs)
			it.GrantedPrivileges = taDecodePrivs(granted)
			if it.Privileges == nil {
				it.Privileges = []string{}
			}
			if it.GrantedPrivileges == nil {
				it.GrantedPrivileges = []string{}
			}
			if i, ok := idx[reqID]; ok {
				out[i].Items = append(out[i].Items, it)
			}
		}
		irows.Close()
	}
	return out, nil
}

func taGetRequest(id int64) (*taRequest, error) {
	list, err := taQueryRequests(`id=?`, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, sql.ErrNoRows
	}
	return &list[0], nil
}

type taCreateRequestBody struct {
	Database string `json:"database"`
	Reason   string `json:"reason"`
	Items    []struct {
		Schema     string   `json:"schema"`
		Table      string   `json:"table"`
		Privileges []string `json:"privileges"`
	} `json:"items"`
}

// CreateTableAccessRequest handles POST .../table-access/requests.
func CreateTableAccessRequest() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		connID, err := dbConnIDFromPath(r.URL.Path)
		if err != nil {
			taError(w, http.StatusBadRequest, "invalid connection id")
			return
		}
		if !taCanUseConn(r, connID) {
			taError(w, http.StatusForbidden, "you do not have access to this connection")
			return
		}
		var body taCreateRequestBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			taError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		body.Reason = strings.TrimSpace(body.Reason)
		if len([]rune(body.Reason)) < 10 {
			taError(w, http.StatusBadRequest, "tell the reviewer why you need this access (at least 10 characters)")
			return
		}
		if len(body.Items) == 0 {
			taError(w, http.StatusBadRequest, "choose at least one table")
			return
		}
		if len(body.Items) > 200 {
			taError(w, http.StatusBadRequest, "a request can hold at most 200 tables")
			return
		}
		userID, username, _ := currentUserFromHeaders(r)

		var recent int
		_ = appdb.DB.QueryRow(appdb.ConvertQuery(`SELECT COUNT(*) FROM table_access_request WHERE requester_id=? AND created_at >= ?`),
			userID, time.Now().UTC().Add(-time.Hour).Format("2006-01-02 15:04:05")).Scan(&recent)
		if recent >= taMaxRequestsPerHour {
			taError(w, http.StatusTooManyRequests, "too many requests in the last hour; try again later")
			return
		}

		conn, err := taLoadConn(connID)
		if err != nil {
			taError(w, http.StatusNotFound, err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		_, db, database, _, closeFn, err := taOpen(ctx, conn, body.Database)
		defer closeFn()
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}
		m, err := loadTableAccessModel(ctx, db, conn.Driver, database)
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}
		identity, p := taIdentityFor(r, conn, m)
		if !identity.CanRequest || p == nil {
			switch identity.Reason {
			case "shared_login":
				taError(w, http.StatusConflict, "this connection uses a shared login; ask an admin for your own database login first")
			case "no_login":
				taError(w, http.StatusConflict, "you have no database login on this connection yet; ask an admin to set one up")
			default:
				taError(w, http.StatusConflict, "your database login was not found on the server")
			}
			return
		}

		pending := taPendingFor(connID, database, userID)
		type item struct {
			schema, table string
			privs         []string
		}
		var items []item
		seen := map[string]bool{}
		for _, it := range body.Items {
			t := m.table(it.Schema, it.Table)
			if t == nil {
				taError(w, http.StatusBadRequest, fmt.Sprintf("table %s.%s does not exist", it.Schema, it.Table))
				return
			}
			if seen[t.qualified()] {
				continue
			}
			seen[t.qualified()] = true
			eff := m.effective(p, t)
			usage := m.schemaUsage(p, t.Schema)
			var want []string
			for _, priv := range normalizeTAPrivs(it.Privileges) {
				if (eff[priv].Has && usage) || hasPriv(pending[t.qualified()], priv) {
					continue
				}
				want = append(want, priv)
			}
			if len(want) > 0 {
				items = append(items, item{t.Schema, t.Name, want})
			}
		}
		if len(items) == 0 {
			taError(w, http.StatusBadRequest, "you already have (or are waiting for) everything you asked for")
			return
		}

		now := taNow()
		reqID, err := insertRowReturningID(appdb.ConvertQuery(`
			INSERT INTO table_access_request
				(conn_id, database_name, requester_id, requester_name, grantee, reason, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, 'pending', ?, ?)`),
			connID, database, userID, username, p.Key, body.Reason, now, now)
		if err != nil {
			taError(w, http.StatusInternalServerError, "failed to save the request")
			return
		}
		var names []string
		for _, it := range items {
			_, _ = appdb.DB.Exec(appdb.ConvertQuery(`
				INSERT INTO table_access_request_item (request_id, schema_name, table_name, privileges, granted_privileges)
				VALUES (?, ?, ?, ?, '[]')`), reqID, it.schema, it.table, taEncodePrivs(it.privs))
			names = append(names, it.table)
		}

		summary := strings.Join(names, ", ")
		if len(names) > 3 {
			summary = strings.Join(names[:3], ", ") + fmt.Sprintf(" and %d more", len(names)-3)
		}
		EmitNotification(NotificationEventInput{
			EventType:     "table_access.requested",
			Category:      "access",
			Severity:      "info",
			Title:         "Table access requested",
			Message:       fmt.Sprintf("%s asked for access to %s on %s", username, summary, conn.Name),
			EntityType:    "table_access_request",
			EntityID:      reqID,
			ConnectionID:  connID,
			ActorUserID:   userID,
			TargetUserIDs: taReviewerIDs(),
			Payload:       map[string]any{"database": database, "tables": len(items)},
		})

		req, _ := taGetRequest(reqID)
		taWriteJSON(w, http.StatusOK, req)
	}
}

// ListMyTableAccessRequests handles GET .../table-access/me/requests.
func ListMyTableAccessRequests() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		connID, err := dbConnIDFromPath(r.URL.Path)
		if err != nil {
			taError(w, http.StatusBadRequest, "invalid connection id")
			return
		}
		userID, _, _ := currentUserFromHeaders(r)
		refreshTableAccessApprovals(connID)
		list, err := taQueryRequests(`conn_id=? AND requester_id=? ORDER BY id DESC LIMIT 100`, connID, userID)
		if err != nil {
			taError(w, http.StatusInternalServerError, "failed to load requests")
			return
		}
		taWriteJSON(w, http.StatusOK, list)
	}
}

// CancelTableAccessRequest handles DELETE .../table-access/requests/{rid}.
func CancelTableAccessRequest() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		connID, err := dbConnIDFromPath(r.URL.Path)
		if err != nil {
			taError(w, http.StatusBadRequest, "invalid connection id")
			return
		}
		seg := taSubPath(r.URL.Path)
		if len(seg) < 2 {
			taError(w, http.StatusBadRequest, "missing request id")
			return
		}
		rid, _ := strconv.ParseInt(seg[1], 10, 64)
		userID, _, _ := currentUserFromHeaders(r)
		res, err := appdb.DB.Exec(appdb.ConvertQuery(`
			UPDATE table_access_request SET status='cancelled', updated_at=?
			WHERE id=? AND conn_id=? AND requester_id=? AND status='pending'`), taNow(), rid, connID, userID)
		if err != nil {
			taError(w, http.StatusInternalServerError, "failed to cancel the request")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			taError(w, http.StatusConflict, "only your own pending requests can be cancelled")
			return
		}
		taWriteJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
	}
}

// ListTableAccessRequests handles GET .../table-access/requests (reviewers).
func ListTableAccessRequests() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		connID, err := dbConnIDFromPath(r.URL.Path)
		if err != nil {
			taError(w, http.StatusBadRequest, "invalid connection id")
			return
		}
		refreshTableAccessApprovals(connID)
		var list []taRequest
		if r.URL.Query().Get("status") == "all" {
			list, err = taQueryRequests(`conn_id=? ORDER BY id DESC LIMIT 200`, connID)
		} else {
			list, err = taQueryRequests(`conn_id=? AND status IN ('pending','in_approval') ORDER BY id`, connID)
		}
		if err != nil {
			taError(w, http.StatusInternalServerError, "failed to load requests")
			return
		}
		taWriteJSON(w, http.StatusOK, list)
	}
}

// refreshTableAccessApprovals moves requests that went through an approval
// workflow to their final state once every approval request has finished.
func refreshTableAccessApprovals(connID int64) {
	list, err := taQueryRequests(`conn_id=? AND status='in_approval'`, connID)
	if err != nil {
		return
	}
	for _, q := range list {
		if len(q.ApprovalRequestIDs) == 0 {
			continue
		}
		done, failed, rejected := 0, "", false
		for _, aid := range q.ApprovalRequestIDs {
			var status, execErr, note string
			if appdb.DB.QueryRow(appdb.ConvertQuery(`SELECT status, COALESCE(execute_error,''), COALESCE(review_note,'') FROM query_approval_request WHERE id=?`), aid).Scan(&status, &execErr, &note) != nil {
				continue
			}
			switch status {
			case "done":
				done++
			case "failed":
				failed = execErr
			case "rejected":
				rejected = true
				if note != "" {
					failed = note
				}
			}
		}
		next := ""
		switch {
		case rejected:
			next = "rejected"
		case failed != "":
			next = "failed"
		case done == len(q.ApprovalRequestIDs):
			next = "granted"
		}
		if next == "" {
			continue
		}
		_, _ = appdb.DB.Exec(appdb.ConvertQuery(`UPDATE table_access_request SET status=?, error=?, updated_at=? WHERE id=? AND status='in_approval'`), next, failed, taNow(), q.ID)
		taNotifyRequester(&q, next)
	}
}

func taNotifyRequester(q *taRequest, status string) {
	title := map[string]string{
		"granted":     "Table access granted",
		"rejected":    "Table access request declined",
		"failed":      "Table access could not be granted",
		"in_approval": "Table access approved, waiting for the approval workflow",
	}[status]
	if title == "" {
		return
	}
	severity := "info"
	if status == "failed" || status == "rejected" {
		severity = "warning"
	}
	EmitNotification(NotificationEventInput{
		EventType:     "table_access." + status,
		Category:      "access",
		Severity:      severity,
		Title:         title,
		Message:       fmt.Sprintf("Request #%d on %s (%d table(s))", q.ID, connectionNameByID(q.ConnID), len(q.Items)),
		EntityType:    "table_access_request",
		EntityID:      q.ID,
		ConnectionID:  q.ConnID,
		TargetUserIDs: []int64{q.RequesterID},
	})
}

// ── Decide ───────────────────────────────────────────────────────────

type taDecideBody struct {
	Action string `json:"action"` // approve | reject
	Note   string `json:"note"`
	// Items narrows an approval: item id -> privileges to grant. Items not
	// listed are not granted. Omit to grant everything requested.
	Items []struct {
		ID         int64    `json:"id"`
		Privileges []string `json:"privileges"`
	} `json:"items"`
	// Grantee grants to another principal (usually a role the requester is
	// a member of) instead of the requester's own login.
	Grantee    string `json:"grantee"`
	Mode       string `json:"mode"` // apply (default) | request
	WorkflowID int64  `json:"workflow_id"`
}

// DecideTableAccessRequest handles POST .../table-access/requests/{rid}/decide.
func DecideTableAccessRequest() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		connID, err := dbConnIDFromPath(r.URL.Path)
		if err != nil {
			taError(w, http.StatusBadRequest, "invalid connection id")
			return
		}
		seg := taSubPath(r.URL.Path)
		if len(seg) < 3 {
			taError(w, http.StatusBadRequest, "missing request id")
			return
		}
		rid, _ := strconv.ParseInt(seg[1], 10, 64)
		var body taDecideBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			taError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		q, err := taGetRequest(rid)
		if err != nil || q.ConnID != connID {
			taError(w, http.StatusNotFound, "request not found")
			return
		}
		if q.Status != "pending" {
			taError(w, http.StatusConflict, "this request was already decided")
			return
		}
		userID, username, _ := currentUserFromHeaders(r)
		note := strings.TrimSpace(body.Note)

		if body.Action == "reject" {
			if note == "" {
				taError(w, http.StatusBadRequest, "tell the requester why (a short note is required)")
				return
			}
			_, _ = appdb.DB.Exec(appdb.ConvertQuery(`UPDATE table_access_request SET status='rejected', decided_by=?, decision_note=?, decided_at=?, updated_at=? WHERE id=?`),
				username, note, taNow(), taNow(), rid)
			q.Status = "rejected"
			taNotifyRequester(q, "rejected")
			taWriteJSON(w, http.StatusOK, map[string]any{"status": "rejected"})
			return
		}
		if body.Action != "approve" {
			taError(w, http.StatusBadRequest, "action must be approve or reject")
			return
		}

		conn, err := taLoadConn(connID)
		if err != nil {
			taError(w, http.StatusNotFound, err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		pooled, db, database, _, closeFn, err := taOpen(ctx, conn, q.Database)
		defer closeFn()
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}
		m, err := loadTableAccessModel(ctx, db, conn.Driver, database)
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}
		grantee := q.Grantee
		if g := strings.TrimSpace(body.Grantee); g != "" {
			grantee = g
		}
		p := m.principal(grantee)
		if p == nil {
			taError(w, http.StatusBadRequest, fmt.Sprintf("%s was not found on the server", grantee))
			return
		}

		chosen := map[int64][]string{}
		if len(body.Items) > 0 {
			for _, it := range body.Items {
				chosen[it.ID] = normalizeTAPrivs(it.Privileges)
			}
		}
		var changes []taChange
		granted := map[int64][]string{}
		for _, it := range q.Items {
			privs := it.Privileges
			if len(body.Items) > 0 {
				var keep []string
				for _, priv := range chosen[it.ID] {
					if hasPriv(it.Privileges, priv) {
						keep = append(keep, priv)
					}
				}
				privs = keep
			}
			if len(privs) == 0 {
				continue
			}
			granted[it.ID] = privs
			t := m.table(it.Schema, it.Table)
			if t == nil {
				continue
			}
			// Re-plan against the database as it is now: skip what the grantee
			// already holds (for example through a role granted meanwhile).
			eff := m.effective(p, t)
			usage := m.schemaUsage(p, t.Schema)
			var missing []string
			for _, priv := range privs {
				if !(eff[priv].Has && usage) {
					missing = append(missing, priv)
				}
			}
			if len(missing) > 0 {
				changes = append(changes, taChange{Principal: p.Key, Schema: t.Schema, Table: t.Name, Grant: missing})
			}
		}
		if len(granted) == 0 {
			taError(w, http.StatusBadRequest, "nothing selected to grant; reject the request instead")
			return
		}
		plan := planTableAccess(m, changes)

		saveGranted := func() {
			for id, privs := range granted {
				_, _ = appdb.DB.Exec(appdb.ConvertQuery(`UPDATE table_access_request_item SET granted_privileges=? WHERE id=?`), taEncodePrivs(privs), id)
			}
		}
		finish := func(status string, approvalIDs []int64, errMsg string) {
			_, _ = appdb.DB.Exec(appdb.ConvertQuery(`
				UPDATE table_access_request
				SET status=?, granted_to=?, decided_by=?, decision_note=?, approval_request_ids=?, error=?, decided_at=?, updated_at=?
				WHERE id=?`), status, p.Key, username, note, taJoinIDs(approvalIDs), errMsg, taNow(), taNow(), rid)
		}

		if countStatements(plan.Batches) == 0 {
			if note == "" {
				note = "Already had this access"
			}
			saveGranted()
			finish("granted", nil, "")
			q.Status = "granted"
			taNotifyRequester(q, "granted")
			taWriteJSON(w, http.StatusOK, map[string]any{"status": "granted", "plan": plan})
			return
		}

		title := fmt.Sprintf("Table access for %s (request #%d)", p.Key, rid)
		desc := fmt.Sprintf("Requested by %s: %s", q.RequesterName, q.Reason)
		out := runTableAccessPlan(r, connID, pooled, conn.Driver, plan.Batches, body.Mode, body.WorkflowID, title, desc)
		switch {
		case out.status == http.StatusConflict:
			taWriteJSON(w, http.StatusConflict, out.body)
			return
		case out.err != nil:
			finish("failed", nil, out.err.Error())
			q.Status = "failed"
			taNotifyRequester(q, "failed")
			taError(w, out.status, out.err.Error())
			return
		case len(out.approvalIDs) > 0:
			saveGranted()
			finish("in_approval", out.approvalIDs, "")
			taNotifyRequester(q, "in_approval")
		default:
			saveGranted()
			finish("granted", nil, "")
			taNotifyRequester(q, "granted")
			taMarkAssigned(connID, database, plan.Items, username)
		}
		_ = userID
		resp := out.body
		resp["plan"] = plan
		taWriteJSON(w, http.StatusOK, resp)
	}
}

type taRunResult struct {
	status      int
	body        map[string]any
	approvalIDs []int64
	err         error
}

// runTableAccessPlan applies a plan or sends it for approval, following the
// same rule as DB Users & Grants: when an approval workflow applies to this
// connection, non-admins must go through it (409 on apply).
func runTableAccessPlan(r *http.Request, connID int64, pooled *sql.DB, driver string, batches []grantBatch, mode string, workflowID int64, title, desc string) taRunResult {
	required, workflows, err := dbAccessApprovalState(r, connID)
	if err != nil {
		return taRunResult{status: http.StatusInternalServerError, err: fmt.Errorf("failed to resolve approval workflows")}
	}
	if mode == "request" {
		userID, username, role := currentUserFromHeaders(r)
		var ids []int64
		var created []map[string]any
		for _, b := range batches {
			if len(b.Statements) == 0 {
				continue
			}
			req, status, err := createApprovalRequestRecord(userID, username, role, CreateQueryApprovalRequest{
				Title:       title,
				Description: desc,
				ConnID:      connID,
				Database:    b.Database,
				Statement:   buildDBAccessScript(b),
				WorkflowID:  workflowID,
			})
			if err != nil {
				return taRunResult{status: status, err: err}
			}
			ids = append(ids, req.ID)
			created = append(created, map[string]any{"id": req.ID, "title": req.Title})
		}
		return taRunResult{status: http.StatusOK, body: map[string]any{"status": "requested", "requests": created}, approvalIDs: ids}
	}
	if required {
		return taRunResult{status: http.StatusConflict, body: map[string]any{
			"error":             "approval required before changing database grants",
			"approval_required": true,
			"workflows":         workflows,
			"batches":           batches,
		}}
	}
	start := time.Now()
	execErr := execGrantBatches(r.Context(), connID, pooled, driver, batches)
	var all []string
	for _, b := range batches {
		prefix := ""
		if b.Database != "" {
			prefix = "-- database " + b.Database + "\n"
		}
		all = append(all, prefix+strings.Join(b.Statements, ";\n")+";")
	}
	errMsg := ""
	if execErr != nil {
		errMsg = execErr.Error()
	}
	go WriteAuditLog(r.Header.Get("X-Username"), connID, connectionNameByID(connID), "-- table access\n"+strings.Join(all, "\n"), time.Since(start).Milliseconds(), 0, errMsg)
	if execErr != nil {
		return taRunResult{status: http.StatusInternalServerError, err: execErr}
	}
	return taRunResult{status: http.StatusOK, body: map[string]any{"status": "applied", "batches": batches}}
}

// ── Matrix & plan (admin) ────────────────────────────────────────────

// TableAccessMatrix handles GET .../table-access/matrix.
func TableAccessMatrix() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		connID, err := dbConnIDFromPath(r.URL.Path)
		if err != nil {
			taError(w, http.StatusBadRequest, "invalid connection id")
			return
		}
		conn, err := taLoadConn(connID)
		if err != nil {
			taError(w, http.StatusNotFound, err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		_, db, database, databases, closeFn, err := taOpen(ctx, conn, r.URL.Query().Get("database"))
		defer closeFn()
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}
		m, err := loadTableAccessModel(ctx, db, conn.Driver, database)
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}

		// Which Nias users log in as which DB principal.
		links := map[string][]string{}
		if rows, err := appdb.DB.Query(appdb.ConvertQuery(`
			SELECT c.db_username, u.username FROM user_connection_credentials c
			JOIN users u ON u.id = c.user_id WHERE c.conn_id=? ORDER BY u.username`), connID); err == nil {
			for rows.Next() {
				var dbu, nu string
				if rows.Scan(&dbu, &nu) == nil {
					links[dbu] = append(links[dbu], nu)
				}
			}
			rows.Close()
		}
		principals := m.visiblePrincipals()
		type principalOut struct {
			*taPrincipal
			IsConnectionLogin bool `json:"is_connection_login"`
		}
		outP := make([]principalOut, 0, len(principals))
		for _, p := range principals {
			p.NiasUsers = links[p.Name]
			outP = append(outP, principalOut{taPrincipal: p, IsConnectionLogin: p.Name == conn.Username})
		}

		newSet := map[string]bool{}
		if rows, err := appdb.DB.Query(appdb.ConvertQuery(`SELECT schema_name, table_name FROM table_access_snapshot WHERE conn_id=? AND database_name=? AND state='new'`), connID, database); err == nil {
			for rows.Next() {
				var s, t string
				if rows.Scan(&s, &t) == nil {
					newSet[s+"."+t] = true
				}
			}
			rows.Close()
		}
		for _, t := range m.Tables {
			t.IsNew = newSet[t.qualified()]
		}

		type pendingOut struct {
			RequestID  int64    `json:"request_id"`
			Principal  string   `json:"principal"`
			Schema     string   `json:"schema"`
			Table      string   `json:"table"`
			Privileges []string `json:"privileges"`
		}
		pending := []pendingOut{}
		if reqs, err := taQueryRequests(`conn_id=? AND database_name=? AND status='pending'`, connID, database); err == nil {
			for _, q := range reqs {
				for _, it := range q.Items {
					pending = append(pending, pendingOut{q.ID, q.Grantee, it.Schema, it.Table, it.Privileges})
				}
			}
		}

		userID, _, role := currentUserFromHeaders(r)
		databaseGrants := map[string][]string{}
		if m.Driver != "postgres" {
			databaseGrants = m.scopeGrants[m.Database]
		}
		globalGrants := m.globalGrants
		if globalGrants == nil {
			globalGrants = map[string][]string{}
		}
		taWriteJSON(w, http.StatusOK, map[string]any{
			"connection":      map[string]any{"id": conn.ID, "name": conn.Name, "driver": conn.Driver, "login": conn.Username},
			"driver":          m.Driver,
			"database":        database,
			"databases":       databases,
			"principals":      outP,
			"tables":          m.Tables,
			"database_grants": databaseGrants,
			"global_grants":   globalGrants,
			"pending":         pending,
			"can_manage":      taCanManage(userID, role),
		})
	}
}

type taPlanBody struct {
	Database    string     `json:"database"`
	Changes     []taChange `json:"changes"`
	Mode        string     `json:"mode"` // preview | apply | request
	WorkflowID  int64      `json:"workflow_id"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
}

// PlanTableAccess handles POST .../table-access/plan.
func PlanTableAccess() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		connID, err := dbConnIDFromPath(r.URL.Path)
		if err != nil {
			taError(w, http.StatusBadRequest, "invalid connection id")
			return
		}
		var body taPlanBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			taError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if len(body.Changes) == 0 {
			taError(w, http.StatusBadRequest, "nothing to change")
			return
		}
		if len(body.Changes) > 5000 {
			taError(w, http.StatusBadRequest, "too many changes at once (max 5000)")
			return
		}
		conn, err := taLoadConn(connID)
		if err != nil {
			taError(w, http.StatusNotFound, err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		pooled, db, database, _, closeFn, err := taOpen(ctx, conn, body.Database)
		defer closeFn()
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}
		m, err := loadTableAccessModel(ctx, db, conn.Driver, database)
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}
		plan := planTableAccess(m, body.Changes)

		if body.Mode == "preview" || body.Mode == "" {
			required, workflows, err := dbAccessApprovalState(r, connID)
			if err != nil {
				taError(w, http.StatusInternalServerError, "failed to resolve approval workflows")
				return
			}
			taWriteJSON(w, http.StatusOK, map[string]any{
				"batches":           plan.Batches,
				"items":             plan.Items,
				"warnings":          plan.Warnings,
				"approval_required": required,
				"workflows":         workflows,
			})
			return
		}
		if countStatements(plan.Batches) == 0 {
			taWriteJSON(w, http.StatusOK, map[string]any{"status": "unchanged", "items": plan.Items, "warnings": plan.Warnings})
			return
		}
		title := strings.TrimSpace(body.Title)
		if title == "" {
			title = fmt.Sprintf("Table access changes on %s (%d)", database, len(plan.Items))
		}
		out := runTableAccessPlan(r, connID, pooled, conn.Driver, plan.Batches, body.Mode, body.WorkflowID, title, strings.TrimSpace(body.Description))
		if out.status == http.StatusConflict {
			taWriteJSON(w, http.StatusConflict, out.body)
			return
		}
		if out.err != nil {
			taError(w, out.status, out.err.Error())
			return
		}
		if len(out.approvalIDs) == 0 {
			_, username, _ := currentUserFromHeaders(r)
			taMarkAssigned(connID, database, plan.Items, username)
		}
		resp := out.body
		resp["items"] = plan.Items
		resp["warnings"] = plan.Warnings
		taWriteJSON(w, http.StatusOK, resp)
	}
}

// ── Inbox, scan, dismiss ─────────────────────────────────────────────

type taSnapshotRow struct {
	ID          int64  `json:"id"`
	Database    string `json:"database"`
	Schema      string `json:"schema"`
	Table       string `json:"table"`
	State       string `json:"state"`
	FirstSeenAt string `json:"first_seen_at"`
}

func taNewTables(connID int64) []taSnapshotRow {
	out := []taSnapshotRow{}
	cast := "CAST(first_seen_at AS TEXT)"
	if appdb.IsMySQL() {
		cast = "CAST(first_seen_at AS CHAR)"
	}
	rows, err := appdb.DB.Query(appdb.ConvertQuery(`
		SELECT id, database_name, schema_name, table_name, state, COALESCE(`+cast+`,'')
		FROM table_access_snapshot WHERE conn_id=? AND state='new' ORDER BY first_seen_at DESC, table_name`), connID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var s taSnapshotRow
		if rows.Scan(&s.ID, &s.Database, &s.Schema, &s.Table, &s.State, &s.FirstSeenAt) == nil {
			out = append(out, s)
		}
	}
	return out
}

// TableAccessInbox handles GET .../table-access/inbox.
func TableAccessInbox() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		connID, err := dbConnIDFromPath(r.URL.Path)
		if err != nil {
			taError(w, http.StatusBadRequest, "invalid connection id")
			return
		}
		refreshTableAccessApprovals(connID)
		reqs, err := taQueryRequests(`conn_id=? AND status IN ('pending','in_approval') ORDER BY id`, connID)
		if err != nil {
			taError(w, http.StatusInternalServerError, "failed to load requests")
			return
		}
		recent, _ := taQueryRequests(`conn_id=? AND status NOT IN ('pending','in_approval') ORDER BY id DESC LIMIT 30`, connID)
		var tracked int
		_ = appdb.DB.QueryRow(appdb.ConvertQuery(`SELECT COUNT(*) FROM table_access_snapshot WHERE conn_id=?`), connID).Scan(&tracked)
		taWriteJSON(w, http.StatusOK, map[string]any{
			"requests":   reqs,
			"recent":     recent,
			"new_tables": taNewTables(connID),
			"tracking":   tracked > 0,
		})
	}
}

// ScanTableAccess handles POST .../table-access/scan.
func ScanTableAccess() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		connID, err := dbConnIDFromPath(r.URL.Path)
		if err != nil {
			taError(w, http.StatusBadRequest, "invalid connection id")
			return
		}
		var body struct {
			Database string `json:"database"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		conn, err := taLoadConn(connID)
		if err != nil {
			taError(w, http.StatusNotFound, err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		_, db, database, _, closeFn, err := taOpen(ctx, conn, body.Database)
		defer closeFn()
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}
		m, err := loadTableAccessModel(ctx, db, conn.Driver, database)
		if err != nil {
			taError(w, http.StatusBadGateway, err.Error())
			return
		}
		found, baseline, err := taSnapshotScan(connID, m)
		if err != nil {
			taError(w, http.StatusInternalServerError, err.Error())
			return
		}
		taWriteJSON(w, http.StatusOK, map[string]any{
			"database":   database,
			"baseline":   baseline,
			"found":      found,
			"new_tables": taNewTables(connID),
		})
	}
}

// DismissNewTables handles POST .../table-access/new-tables/dismiss.
func DismissNewTables() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		connID, err := dbConnIDFromPath(r.URL.Path)
		if err != nil {
			taError(w, http.StatusBadRequest, "invalid connection id")
			return
		}
		var body struct {
			IDs []int64 `json:"ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.IDs) == 0 {
			taError(w, http.StatusBadRequest, "choose at least one table")
			return
		}
		_, username, _ := currentUserFromHeaders(r)
		n := 0
		for _, id := range body.IDs {
			res, err := appdb.DB.Exec(appdb.ConvertQuery(`UPDATE table_access_snapshot SET state='dismissed', resolved_by=?, updated_at=? WHERE id=? AND conn_id=? AND state='new'`),
				username, taNow(), id, connID)
			if err == nil {
				if c, _ := res.RowsAffected(); c > 0 {
					n++
				}
			}
		}
		taWriteJSON(w, http.StatusOK, map[string]int{"dismissed": n})
	}
}

// taMarkAssigned resolves "new table" entries once something was granted on them.
func taMarkAssigned(connID int64, database string, items []taPlanItem, actor string) {
	for _, it := range items {
		if it.Action != "grant" {
			continue
		}
		_, _ = appdb.DB.Exec(appdb.ConvertQuery(`
			UPDATE table_access_snapshot SET state='assigned', resolved_by=?, updated_at=?
			WHERE conn_id=? AND database_name=? AND schema_name=? AND table_name=? AND state='new'`),
			actor, taNow(), connID, database, it.Schema, it.Table)
	}
}
