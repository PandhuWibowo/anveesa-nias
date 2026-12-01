package handlers

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// ── Table Access: access model ───────────────────────────────────────
//
// Table Access shows, per connection and database, which DB principals (users
// and roles) can read or change which tables, and turns requested changes into
// native GRANT/REVOKE statements. The database catalog is the only source of
// truth: nothing about privileges is stored in Nias.
//
// v1 manages exactly four table privileges, shown in the UI as R C U D:
// SELECT, INSERT, UPDATE, DELETE. Other privileges are left to DB Users &
// Grants.

// taPrivs are the privileges Table Access manages, in display order.
var taPrivs = []string{"SELECT", "INSERT", "UPDATE", "DELETE"}

var taPrivSet = map[string]bool{"SELECT": true, "INSERT": true, "UPDATE": true, "DELETE": true}

// taPublicKey is the pseudo principal PostgreSQL uses for PUBLIC grants.
const taPublicKey = "PUBLIC"

type taPrincipal struct {
	Key         string   `json:"key"` // PostgreSQL: role name; MySQL: user@host
	Name        string   `json:"name"`
	Host        string   `json:"host,omitempty"`
	IsRole      bool     `json:"is_role"`
	CanLogin    bool     `json:"can_login"`
	IsSuperuser bool     `json:"is_superuser"`
	MemberOf    []string `json:"member_of"` // direct memberships (keys)
	Inherits    []string `json:"inherits"`  // every role whose privileges apply (keys, transitive)
	NiasUsers   []string `json:"nias_users,omitempty"`

	inherit bool
	hidden  bool
}

type taTable struct {
	Schema  string `json:"schema"`
	Name    string `json:"name"`
	Kind    string `json:"kind"` // table | view | matview | foreign | partitioned
	Rows    int64  `json:"rows"`
	Comment string `json:"comment,omitempty"`
	Owner   string `json:"owner,omitempty"`
	// Grants holds the direct table-level grants: principal key (or PUBLIC) -> privileges.
	Grants map[string][]string `json:"grants"`
	IsNew  bool                `json:"is_new,omitempty"`

	oid int64
}

func (t *taTable) qualified() string { return t.Schema + "." + t.Name }

type taSeq struct{ Schema, Name string }

type taModel struct {
	Driver     string
	Database   string
	Principals []*taPrincipal
	Tables     []*taTable

	byKey   map[string]*taPrincipal
	byTable map[string]*taTable
	// PostgreSQL: schema -> principal key (or PUBLIC) -> schema privileges (USAGE, CREATE).
	// MySQL: the database-level grants live under the database name.
	scopeGrants map[string]map[string][]string
	schemaOwner map[string]string
	// MySQL: *.* grants per principal key.
	globalGrants map[string][]string
	// PostgreSQL: serial sequences per table (needed for INSERT).
	sequences map[string][]taSeq
}

func (m *taModel) principal(key string) *taPrincipal { return m.byKey[key] }

func (m *taModel) table(schema, name string) *taTable {
	return m.byTable[schema+"."+name]
}

func (m *taModel) index() {
	m.byKey = make(map[string]*taPrincipal, len(m.Principals))
	for _, p := range m.Principals {
		m.byKey[p.Key] = p
	}
	m.byTable = make(map[string]*taTable, len(m.Tables))
	for _, t := range m.Tables {
		m.byTable[t.qualified()] = t
	}
	for _, p := range m.Principals {
		p.Inherits = m.closure(p)
	}
}

// closure returns every role whose privileges apply to p (not p itself).
// PostgreSQL follows memberships only through roles that inherit (rolinherit);
// MySQL and MariaDB roles are treated as inherited (granted roles are what an
// administrator expects to apply; activation is a session detail).
func (m *taModel) closure(p *taPrincipal) []string {
	seen := map[string]bool{p.Key: true}
	out := []string{}
	var walk func(x *taPrincipal)
	walk = func(x *taPrincipal) {
		if m.Driver == "postgres" && !x.inherit {
			return
		}
		for _, k := range x.MemberOf {
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, k)
			if r := m.byKey[k]; r != nil {
				walk(r)
			}
		}
	}
	walk(p)
	sort.Strings(out)
	return out
}

// visiblePrincipals hides PostgreSQL's built-in pg_* roles.
func (m *taModel) visiblePrincipals() []*taPrincipal {
	out := make([]*taPrincipal, 0, len(m.Principals))
	for _, p := range m.Principals {
		if !p.hidden {
			out = append(out, p)
		}
	}
	return out
}

// ── Effective privileges ─────────────────────────────────────────────

type taSource struct {
	Kind string `json:"kind"` // direct | role | public | owner | superuser | database | global
	Via  string `json:"via,omitempty"`
}

type taPrivState struct {
	Has     bool       `json:"has"`
	Sources []taSource `json:"sources,omitempty"`
}

func hasPriv(list []string, p string) bool {
	for _, x := range list {
		if strings.EqualFold(x, p) {
			return true
		}
	}
	return false
}

// effective computes, for one principal and table, every privilege in taPrivs
// and where it comes from.
func (m *taModel) effective(p *taPrincipal, t *taTable) map[string]*taPrivState {
	out := make(map[string]*taPrivState, len(taPrivs))
	for _, priv := range taPrivs {
		out[priv] = &taPrivState{}
	}
	add := func(priv string, s taSource) {
		st := out[priv]
		st.Has = true
		st.Sources = append(st.Sources, s)
	}
	if p == nil || t == nil {
		return out
	}
	if p.IsSuperuser && m.Driver == "postgres" {
		for _, priv := range taPrivs {
			add(priv, taSource{Kind: "superuser"})
		}
		return out
	}
	keys := append([]string{p.Key}, p.Inherits...)
	for _, k := range keys {
		via := ""
		if k != p.Key {
			via = k
		}
		if t.Owner != "" && t.Owner == k {
			for _, priv := range taPrivs {
				add(priv, taSource{Kind: "owner", Via: via})
			}
		}
		for _, priv := range t.Grants[k] {
			if !taPrivSet[priv] {
				continue
			}
			if via == "" {
				add(priv, taSource{Kind: "direct"})
			} else {
				add(priv, taSource{Kind: "role", Via: via})
			}
		}
		if m.Driver != "postgres" {
			for _, priv := range m.scopeGrants[t.Schema][k] {
				if taPrivSet[priv] {
					add(priv, taSource{Kind: "database", Via: via})
				}
			}
			for _, priv := range m.globalGrants[k] {
				if taPrivSet[priv] {
					add(priv, taSource{Kind: "global", Via: via})
				}
			}
		}
	}
	for _, priv := range t.Grants[taPublicKey] {
		if taPrivSet[priv] {
			add(priv, taSource{Kind: "public"})
		}
	}
	return out
}

// schemaUsage reports whether p can use the schema (PostgreSQL). Without USAGE
// a table grant has no effect, so the planner adds it when it is missing.
func (m *taModel) schemaUsage(p *taPrincipal, schema string) bool {
	if m.Driver != "postgres" {
		return true
	}
	if p == nil {
		return false
	}
	if p.IsSuperuser {
		return true
	}
	keys := append([]string{p.Key}, p.Inherits...)
	for _, k := range keys {
		if m.schemaOwner[schema] == k || hasPriv(m.scopeGrants[schema][k], "USAGE") {
			return true
		}
	}
	return hasPriv(m.scopeGrants[schema][taPublicKey], "USAGE")
}

// ── Loading ──────────────────────────────────────────────────────────

func loadTableAccessModel(ctx context.Context, db *sql.DB, driver, database string) (*taModel, error) {
	var m *taModel
	var err error
	switch driver {
	case "postgres":
		m, err = loadPGAccessModel(ctx, db)
	case "mysql", "mariadb":
		m, err = loadMySQLAccessModel(ctx, db, database)
	default:
		return nil, fmt.Errorf("table access is only supported for PostgreSQL, MySQL and MariaDB")
	}
	if err != nil {
		return nil, err
	}
	m.Driver = driver
	if driver == "mariadb" {
		m.Driver = "mysql"
	}
	if m.Database == "" {
		m.Database = database
	}
	m.index()
	return m, nil
}

const pgUserSchemaFilter = `n.nspname NOT IN ('pg_catalog','information_schema')
	AND n.nspname NOT LIKE 'pg\_toast%' AND n.nspname NOT LIKE 'pg\_temp%'`

func loadPGAccessModel(ctx context.Context, db *sql.DB) (*taModel, error) {
	m := &taModel{
		scopeGrants: map[string]map[string][]string{},
		schemaOwner: map[string]string{},
		sequences:   map[string][]taSeq{},
	}
	_ = db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&m.Database)

	// Roles (all of them, so owners and ACL grantees resolve to names).
	names := map[int64]string{0: taPublicKey}
	byOID := map[int64]*taPrincipal{}
	rows, err := db.QueryContext(ctx, `
		SELECT oid::bigint, rolname, rolcanlogin, rolsuper, rolinherit
		FROM pg_roles ORDER BY rolname`)
	if err != nil {
		return nil, fmt.Errorf("read roles: %w", err)
	}
	for rows.Next() {
		var oid int64
		p := &taPrincipal{}
		if err := rows.Scan(&oid, &p.Name, &p.CanLogin, &p.IsSuperuser, &p.inherit); err != nil {
			rows.Close()
			return nil, err
		}
		p.Key = p.Name
		p.IsRole = !p.CanLogin
		p.hidden = strings.HasPrefix(p.Name, "pg_")
		p.MemberOf = []string{}
		names[oid] = p.Name
		byOID[oid] = p
		m.Principals = append(m.Principals, p)
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT member::bigint, roleid::bigint FROM pg_auth_members`)
	if err == nil {
		for rows.Next() {
			var member, role int64
			if rows.Scan(&member, &role) == nil {
				if p := byOID[member]; p != nil && names[role] != "" {
					p.MemberOf = append(p.MemberOf, names[role])
				}
			}
		}
		rows.Close()
	}

	// Tables, views, materialized views, foreign tables and partitioned
	// parents (partitions themselves are hidden: grants go on the parent).
	rows, err = db.QueryContext(ctx, `
		SELECT c.oid::bigint, n.nspname, c.relname, c.relkind::text,
		       GREATEST(c.reltuples, 0)::bigint,
		       COALESCE(obj_description(c.oid, 'pg_class'), ''),
		       c.relowner::bigint
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r','p','v','m','f')
		  AND `+pgUserSchemaFilter+`
		  AND NOT EXISTS (
		      SELECT 1 FROM pg_inherits i JOIN pg_class pc ON pc.oid = i.inhparent
		      WHERE i.inhrelid = c.oid AND pc.relkind = 'p')
		ORDER BY n.nspname, c.relname`)
	if err != nil {
		return nil, fmt.Errorf("read tables: %w", err)
	}
	byTableOID := map[int64]*taTable{}
	for rows.Next() {
		var owner int64
		var kind string
		t := &taTable{Grants: map[string][]string{}}
		if err := rows.Scan(&t.oid, &t.Schema, &t.Name, &kind, &t.Rows, &t.Comment, &owner); err != nil {
			rows.Close()
			return nil, err
		}
		t.Kind = pgRelKind(kind)
		t.Owner = names[owner]
		byTableOID[t.oid] = t
		m.Tables = append(m.Tables, t)
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `
		SELECT c.oid::bigint, a.grantee::bigint, a.privilege_type
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN LATERAL aclexplode(c.relacl) a
		WHERE c.relacl IS NOT NULL
		  AND c.relkind IN ('r','p','v','m','f')
		  AND `+pgUserSchemaFilter)
	if err != nil {
		return nil, fmt.Errorf("read table grants: %w", err)
	}
	for rows.Next() {
		var oid, grantee int64
		var priv string
		if rows.Scan(&oid, &grantee, &priv) != nil {
			continue
		}
		t := byTableOID[oid]
		name := names[grantee]
		if t == nil || name == "" || !taPrivSet[priv] {
			continue
		}
		if !hasPriv(t.Grants[name], priv) {
			t.Grants[name] = append(t.Grants[name], priv)
		}
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `
		SELECT n.nspname, n.nspowner::bigint, a.grantee::bigint, a.privilege_type
		FROM pg_namespace n
		CROSS JOIN LATERAL aclexplode(COALESCE(n.nspacl, acldefault('n', n.nspowner))) a
		WHERE `+pgUserSchemaFilter)
	if err == nil {
		for rows.Next() {
			var schema, priv string
			var owner, grantee int64
			if rows.Scan(&schema, &owner, &grantee, &priv) != nil {
				continue
			}
			m.schemaOwner[schema] = names[owner]
			name := names[grantee]
			if name == "" {
				continue
			}
			if m.scopeGrants[schema] == nil {
				m.scopeGrants[schema] = map[string][]string{}
			}
			if !hasPriv(m.scopeGrants[schema][name], priv) {
				m.scopeGrants[schema][name] = append(m.scopeGrants[schema][name], priv)
			}
		}
		rows.Close()
	}

	// serial columns: INSERT needs USAGE on the owned sequence. Identity
	// columns (deptype 'i') do not, so they are left out.
	rows, err = db.QueryContext(ctx, `
		SELECT d.refobjid::bigint, n.nspname, s.relname
		FROM pg_depend d
		JOIN pg_class s ON s.oid = d.objid AND s.relkind = 'S'
		JOIN pg_namespace n ON n.oid = s.relnamespace
		WHERE d.classid = 'pg_class'::regclass
		  AND d.refclassid = 'pg_class'::regclass
		  AND d.deptype = 'a'`)
	if err == nil {
		for rows.Next() {
			var oid int64
			var sq taSeq
			if rows.Scan(&oid, &sq.Schema, &sq.Name) != nil {
				continue
			}
			if t := byTableOID[oid]; t != nil {
				m.sequences[t.qualified()] = append(m.sequences[t.qualified()], sq)
			}
		}
		rows.Close()
	}

	return m, nil
}

func pgRelKind(k string) string {
	switch k {
	case "v":
		return "view"
	case "m":
		return "matview"
	case "f":
		return "foreign"
	case "p":
		return "partitioned"
	}
	return "table"
}

func mysqlKey(user, host string) string { return user + "@" + host }

func mysqlFlagPrivs(sel, ins, upd, del string) []string {
	var out []string
	for i, v := range []string{sel, ins, upd, del} {
		if strings.EqualFold(v, "Y") {
			out = append(out, taPrivs[i])
		}
	}
	return out
}

// mysqlDBPatternMatch reports whether a mysql.db `Db` value (which may hold the
// LIKE wildcards % and _, escaped with a backslash) matches database.
func mysqlDBPatternMatch(pattern, database string) bool {
	var match func(p, s string) bool
	match = func(p, s string) bool {
		for len(p) > 0 {
			switch {
			case p[0] == '\\' && len(p) > 1:
				if len(s) == 0 || s[0] != p[1] {
					return false
				}
				p, s = p[2:], s[1:]
			case p[0] == '%':
				for i := 0; i <= len(s); i++ {
					if match(p[1:], s[i:]) {
						return true
					}
				}
				return false
			case p[0] == '_':
				if len(s) == 0 {
					return false
				}
				p, s = p[1:], s[1:]
			default:
				if len(s) == 0 || !strings.EqualFold(p[:1], s[:1]) {
					return false
				}
				p, s = p[1:], s[1:]
			}
		}
		return len(s) == 0
	}
	return match(pattern, database)
}

func loadMySQLAccessModel(ctx context.Context, db *sql.DB, database string) (*taModel, error) {
	if !safeObjName(database) {
		return nil, fmt.Errorf("choose a database")
	}
	m := &taModel{
		Database:     database,
		scopeGrants:  map[string]map[string][]string{database: {}},
		globalGrants: map[string][]string{},
	}

	rows, err := db.QueryContext(ctx, `
		SELECT User, Host, Super_priv, Select_priv, Insert_priv, Update_priv, Delete_priv
		FROM mysql.user ORDER BY User, Host`)
	if err != nil {
		return nil, fmt.Errorf("read users (the connection login needs SELECT on mysql.*): %w", err)
	}
	for rows.Next() {
		var user, host, super, s, i, u, d string
		if rows.Scan(&user, &host, &super, &s, &i, &u, &d) != nil {
			continue
		}
		p := &taPrincipal{Key: mysqlKey(user, host), Name: user, Host: host, CanLogin: true, MemberOf: []string{}, inherit: true}
		p.IsSuperuser = strings.EqualFold(super, "Y")
		if g := mysqlFlagPrivs(s, i, u, d); len(g) > 0 {
			m.globalGrants[p.Key] = g
		}
		m.Principals = append(m.Principals, p)
	}
	rows.Close()
	byKey := map[string]*taPrincipal{}
	for _, p := range m.Principals {
		byKey[p.Key] = p
	}
	markRole := func(key string) {
		if p := byKey[key]; p != nil {
			p.IsRole = true
			p.CanLogin = false
		}
	}

	// MySQL 8 roles.
	if rows, err := db.QueryContext(ctx, `SELECT FROM_USER, FROM_HOST, TO_USER, TO_HOST FROM mysql.role_edges`); err == nil {
		for rows.Next() {
			var fu, fh, tu, th string
			if rows.Scan(&fu, &fh, &tu, &th) != nil {
				continue
			}
			role := mysqlKey(fu, fh)
			markRole(role)
			if p := byKey[mysqlKey(tu, th)]; p != nil {
				p.MemberOf = append(p.MemberOf, role)
			}
		}
		rows.Close()
	}
	// MariaDB roles (roles live in mysql.user with an empty host).
	if rows, err := db.QueryContext(ctx, `SELECT User, Host, Role FROM mysql.roles_mapping`); err == nil {
		for rows.Next() {
			var u, h, role string
			if rows.Scan(&u, &h, &role) != nil {
				continue
			}
			rk := mysqlKey(role, "")
			markRole(rk)
			if p := byKey[mysqlKey(u, h)]; p != nil {
				p.MemberOf = append(p.MemberOf, rk)
			}
		}
		rows.Close()
	}

	if rows, err := db.QueryContext(ctx, `SELECT User, Host, Db, Select_priv, Insert_priv, Update_priv, Delete_priv FROM mysql.db`); err == nil {
		for rows.Next() {
			var user, host, dbPat, s, i, u, d string
			if rows.Scan(&user, &host, &dbPat, &s, &i, &u, &d) != nil {
				continue
			}
			if !mysqlDBPatternMatch(dbPat, database) {
				continue
			}
			k := mysqlKey(user, host)
			for _, priv := range mysqlFlagPrivs(s, i, u, d) {
				if !hasPriv(m.scopeGrants[database][k], priv) {
					m.scopeGrants[database][k] = append(m.scopeGrants[database][k], priv)
				}
			}
		}
		rows.Close()
	}

	rows, err = db.QueryContext(ctx, `
		SELECT TABLE_NAME, TABLE_TYPE, COALESCE(TABLE_ROWS, 0), COALESCE(TABLE_COMMENT, '')
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ?
		ORDER BY TABLE_NAME`, database)
	if err != nil {
		return nil, fmt.Errorf("read tables: %w", err)
	}
	byName := map[string]*taTable{}
	for rows.Next() {
		var typ string
		t := &taTable{Schema: database, Grants: map[string][]string{}}
		if rows.Scan(&t.Name, &typ, &t.Rows, &t.Comment) != nil {
			continue
		}
		t.Kind = "table"
		if strings.Contains(strings.ToUpper(typ), "VIEW") {
			t.Kind = "view"
		}
		byName[strings.ToLower(t.Name)] = t
		m.Tables = append(m.Tables, t)
	}
	rows.Close()

	if rows, err := db.QueryContext(ctx, `SELECT User, Host, Table_name, Table_priv FROM mysql.tables_priv WHERE Db = ?`, database); err == nil {
		for rows.Next() {
			var user, host, table, privs string
			if rows.Scan(&user, &host, &table, &privs) != nil {
				continue
			}
			t := byName[strings.ToLower(table)]
			if t == nil {
				continue
			}
			k := mysqlKey(user, host)
			for _, priv := range strings.Split(privs, ",") {
				priv = strings.ToUpper(strings.TrimSpace(priv))
				if taPrivSet[priv] && !hasPriv(t.Grants[k], priv) {
					t.Grants[k] = append(t.Grants[k], priv)
				}
			}
		}
		rows.Close()
	}
	return m, nil
}

// ── Planning ─────────────────────────────────────────────────────────

// taChange is one requested change: privileges to add and/or remove for one
// principal on one table.
type taChange struct {
	Principal string   `json:"principal"`
	Schema    string   `json:"schema"`
	Table     string   `json:"table"`
	Grant     []string `json:"grant"`
	Revoke    []string `json:"revoke"`
}

// taPlanItem is the human-readable line for one planned change.
type taPlanItem struct {
	Action     string   `json:"action"` // grant | revoke
	Principal  string   `json:"principal"`
	Schema     string   `json:"schema"`
	Table      string   `json:"table"`
	Privileges []string `json:"privileges"`
}

type taPlan struct {
	Batches  []grantBatch `json:"batches"`
	Items    []taPlanItem `json:"items"`
	Warnings []string     `json:"warnings"`
}

func normalizeTAPrivs(in []string) []string {
	set := map[string]bool{}
	for _, p := range in {
		p = strings.ToUpper(strings.TrimSpace(p))
		if taPrivSet[p] {
			set[p] = true
		}
	}
	var out []string
	for _, p := range taPrivs {
		if set[p] {
			out = append(out, p)
		}
	}
	return out
}

func mysqlAccountSpec(p *taPrincipal) string {
	return fmt.Sprintf("'%s'@'%s'", escapeMySQL(p.Name), escapeMySQL(p.Host))
}

// planTableAccess turns changes into GRANT/REVOKE statements. It grants only
// what the principal does not hold directly yet and revokes only direct
// table-level grants (an inherited privilege must be removed where it comes
// from). On PostgreSQL it adds USAGE on the schema when the principal lacks it
// and USAGE, SELECT on serial sequences when INSERT is granted.
func planTableAccess(m *taModel, changes []taChange) taPlan {
	plan := taPlan{Batches: []grantBatch{}, Items: []taPlanItem{}, Warnings: []string{}}
	var stmts []string
	schemaDone := map[string]bool{}
	seqDone := map[string]bool{}

	for _, c := range changes {
		p := m.principal(c.Principal)
		if p == nil {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s: principal not found, skipped", c.Principal))
			continue
		}
		t := m.table(c.Schema, c.Table)
		if t == nil {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s.%s: table not found, skipped", c.Schema, c.Table))
			continue
		}
		if p.IsSuperuser && m.Driver == "postgres" {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s is a superuser and already has full access; skipped", p.Key))
			continue
		}
		if t.Owner != "" && t.Owner == p.Key {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s owns %s and already has full access; skipped", p.Key, t.qualified()))
			continue
		}
		direct := t.Grants[p.Key]
		wanted := normalizeTAPrivs(c.Grant)
		var toGrant, toRevoke []string
		for _, priv := range wanted {
			if !hasPriv(direct, priv) {
				toGrant = append(toGrant, priv)
			}
		}
		for _, priv := range normalizeTAPrivs(c.Revoke) {
			if hasPriv(wanted, priv) {
				continue // asked to both grant and revoke: keep it
			}
			if hasPriv(direct, priv) {
				toRevoke = append(toRevoke, priv)
			} else if eff := m.effective(p, t)[priv]; eff.Has {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s keeps %s on %s: it is not a direct grant (%s)", p.Key, priv, t.qualified(), describeSources(eff.Sources)))
			}
		}

		// A table grant is useless without USAGE on its schema (PostgreSQL),
		// also when the table privilege itself is already there.
		if len(wanted) > 0 && m.Driver == "postgres" && !m.schemaUsage(p, t.Schema) && !schemaDone[p.Key+"|"+t.Schema] {
			schemaDone[p.Key+"|"+t.Schema] = true
			stmts = append(stmts, fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", quoteIdentPG(t.Schema), quoteIdentPG(p.Name)))
			if len(toGrant) == 0 {
				plan.Items = append(plan.Items, taPlanItem{Action: "grant", Principal: p.Key, Schema: t.Schema, Table: t.Name, Privileges: []string{}})
			}
		}
		if len(toGrant) > 0 {
			if m.Driver == "postgres" {
				stmts = append(stmts, fmt.Sprintf("GRANT %s ON TABLE %s.%s TO %s", strings.Join(toGrant, ", "), quoteIdentPG(t.Schema), quoteIdentPG(t.Name), quoteIdentPG(p.Name)))
				if hasPriv(toGrant, "INSERT") {
					for _, sq := range m.sequences[t.qualified()] {
						k := p.Key + "|" + sq.Schema + "." + sq.Name
						if seqDone[k] {
							continue
						}
						seqDone[k] = true
						stmts = append(stmts, fmt.Sprintf("GRANT USAGE, SELECT ON SEQUENCE %s.%s TO %s", quoteIdentPG(sq.Schema), quoteIdentPG(sq.Name), quoteIdentPG(p.Name)))
					}
				}
			} else {
				stmts = append(stmts, fmt.Sprintf("GRANT %s ON %s TO %s", strings.Join(toGrant, ", "), mysqlGrantTarget("table", m.Database, t.Name), mysqlAccountSpec(p)))
			}
			plan.Items = append(plan.Items, taPlanItem{Action: "grant", Principal: p.Key, Schema: t.Schema, Table: t.Name, Privileges: toGrant})
		}
		if len(toRevoke) > 0 {
			if m.Driver == "postgres" {
				stmts = append(stmts, fmt.Sprintf("REVOKE %s ON TABLE %s.%s FROM %s", strings.Join(toRevoke, ", "), quoteIdentPG(t.Schema), quoteIdentPG(t.Name), quoteIdentPG(p.Name)))
			} else {
				stmts = append(stmts, fmt.Sprintf("REVOKE %s ON %s FROM %s", strings.Join(toRevoke, ", "), mysqlGrantTarget("table", m.Database, t.Name), mysqlAccountSpec(p)))
			}
			plan.Items = append(plan.Items, taPlanItem{Action: "revoke", Principal: p.Key, Schema: t.Schema, Table: t.Name, Privileges: toRevoke})
		}
	}

	if len(stmts) > 0 {
		b := grantBatch{Statements: stmts}
		if m.Driver == "postgres" {
			b.Database = m.Database
		}
		plan.Batches = append(plan.Batches, b)
	}
	return plan
}

func describeSources(src []taSource) string {
	var parts []string
	for _, s := range src {
		switch s.Kind {
		case "role":
			parts = append(parts, "via role "+s.Via)
		case "public":
			parts = append(parts, "granted to PUBLIC")
		case "owner":
			parts = append(parts, "owner")
		case "superuser":
			parts = append(parts, "superuser")
		case "database":
			parts = append(parts, "database-wide grant")
		case "global":
			parts = append(parts, "global grant")
		default:
			parts = append(parts, s.Kind)
		}
	}
	return strings.Join(parts, ", ")
}
