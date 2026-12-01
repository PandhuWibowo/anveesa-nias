package handlers

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	_ "github.com/lib/pq"
)

// ── Pure logic ───────────────────────────────────────────────────────

func TestMySQLDBPatternMatch(t *testing.T) {
	cases := []struct {
		pattern, db string
		want        bool
	}{
		{"shop", "shop", true},
		{"shop", "SHOP", true},
		{"shop", "shop2", false},
		{"shop%", "shop_reporting", true},
		{"sh_p", "ship", true},
		{`shop\_x`, "shop_x", true},
		{`shop\_x`, "shopax", false},
		{"%", "anything", true},
	}
	for _, c := range cases {
		if got := mysqlDBPatternMatch(c.pattern, c.db); got != c.want {
			t.Errorf("mysqlDBPatternMatch(%q, %q) = %v, want %v", c.pattern, c.db, got, c.want)
		}
	}
}

func testPGModel() *taModel {
	m := &taModel{
		Driver:   "postgres",
		Database: "app",
		Principals: []*taPrincipal{
			{Key: "analyst", Name: "analyst", IsRole: true, inherit: true, MemberOf: []string{}},
			{Key: "budi", Name: "budi", CanLogin: true, inherit: true, MemberOf: []string{"analyst"}},
			{Key: "noinherit", Name: "noinherit", CanLogin: true, inherit: false, MemberOf: []string{"analyst"}},
			{Key: "root", Name: "root", CanLogin: true, IsSuperuser: true, inherit: true, MemberOf: []string{}},
			{Key: "app", Name: "app", CanLogin: true, inherit: true, MemberOf: []string{}},
		},
		Tables: []*taTable{
			{Schema: "public", Name: "orders", Owner: "app", Grants: map[string][]string{"analyst": {"SELECT"}, "budi": {"UPDATE"}}},
			{Schema: "public", Name: "invoices", Owner: "app", Grants: map[string][]string{}},
			{Schema: "public", Name: "countries", Owner: "app", Grants: map[string][]string{taPublicKey: {"SELECT"}}},
		},
		scopeGrants: map[string]map[string][]string{"public": {"analyst": {"USAGE"}}},
		schemaOwner: map[string]string{"public": "app"},
		sequences:   map[string][]taSeq{"public.invoices": {{Schema: "public", Name: "invoices_id_seq"}}},
	}
	m.index()
	return m
}

func TestTableAccessEffective(t *testing.T) {
	m := testPGModel()
	orders := m.table("public", "orders")

	eff := m.effective(m.principal("budi"), orders)
	if !eff["SELECT"].Has || eff["SELECT"].Sources[0].Kind != "role" || eff["SELECT"].Sources[0].Via != "analyst" {
		t.Fatalf("budi SELECT should come via role analyst, got %+v", eff["SELECT"])
	}
	if !eff["UPDATE"].Has || eff["UPDATE"].Sources[0].Kind != "direct" {
		t.Fatalf("budi UPDATE should be direct, got %+v", eff["UPDATE"])
	}
	if eff["DELETE"].Has || eff["INSERT"].Has {
		t.Fatalf("budi should not have INSERT/DELETE")
	}

	// NOINHERIT roles do not pass their privileges on.
	if m.effective(m.principal("noinherit"), orders)["SELECT"].Has {
		t.Fatalf("noinherit must not inherit SELECT from analyst")
	}
	if !m.effective(m.principal("root"), orders)["DELETE"].Has {
		t.Fatalf("superuser has everything")
	}
	if !m.effective(m.principal("app"), orders)["DELETE"].Has {
		t.Fatalf("owner has everything")
	}
	if !m.effective(m.principal("budi"), m.table("public", "countries"))["SELECT"].Has {
		t.Fatalf("PUBLIC grant applies to everyone")
	}
	if !m.schemaUsage(m.principal("budi"), "public") {
		t.Fatalf("budi has USAGE through analyst")
	}
	if m.schemaUsage(m.principal("noinherit"), "public") {
		t.Fatalf("noinherit has no USAGE")
	}
}

func TestPlanTableAccessPG(t *testing.T) {
	m := testPGModel()
	plan := planTableAccess(m, []taChange{
		{Principal: "noinherit", Schema: "public", Table: "invoices", Grant: []string{"select", "INSERT", "TRUNCATE"}},
		{Principal: "budi", Schema: "public", Table: "orders", Grant: []string{"UPDATE"}, Revoke: []string{"UPDATE", "SELECT"}},
		{Principal: "root", Schema: "public", Table: "orders", Grant: []string{"SELECT"}},
		{Principal: "ghost", Schema: "public", Table: "orders", Grant: []string{"SELECT"}},
	})
	if len(plan.Batches) != 1 || plan.Batches[0].Database != "app" {
		t.Fatalf("expected one batch in database app, got %+v", plan.Batches)
	}
	got := strings.Join(plan.Batches[0].Statements, "\n")
	want := strings.Join([]string{
		`GRANT USAGE ON SCHEMA "public" TO "noinherit"`,
		`GRANT SELECT, INSERT ON TABLE "public"."invoices" TO "noinherit"`,
		`GRANT USAGE, SELECT ON SEQUENCE "public"."invoices_id_seq" TO "noinherit"`,
	}, "\n")
	if got != want {
		t.Fatalf("statements:\n%s\nwant:\n%s", got, want)
	}
	// budi: UPDATE is already direct (no grant) and is both granted and revoked
	// → the grant wins and nothing happens; SELECT comes from a role so it is
	// not revoked here.
	warn := strings.Join(plan.Warnings, "\n")
	for _, w := range []string{"via role analyst", "superuser", "ghost"} {
		if !strings.Contains(warn, w) {
			t.Errorf("expected a warning mentioning %q, got:\n%s", w, warn)
		}
	}
	plan = planTableAccess(m, []taChange{{Principal: "budi", Schema: "public", Table: "orders", Revoke: []string{"UPDATE"}}})
	if s := plan.Batches[0].Statements; len(s) != 1 || s[0] != `REVOKE UPDATE ON TABLE "public"."orders" FROM "budi"` {
		t.Fatalf("revoke: %+v", s)
	}
}

func TestPlanTableAccessMySQL(t *testing.T) {
	m := &taModel{
		Driver:   "mysql",
		Database: "shop",
		Principals: []*taPrincipal{
			{Key: "budi@%", Name: "budi", Host: "%", CanLogin: true, MemberOf: []string{"reader@%"}, inherit: true},
			{Key: "reader@%", Name: "reader", Host: "%", IsRole: true, MemberOf: []string{}, inherit: true},
		},
		Tables:       []*taTable{{Schema: "shop", Name: "orders", Grants: map[string][]string{"budi@%": {"SELECT"}}}},
		scopeGrants:  map[string]map[string][]string{"shop": {"reader@%": {"SELECT", "INSERT"}}},
		globalGrants: map[string][]string{},
	}
	m.index()
	eff := m.effective(m.principal("budi@%"), m.table("shop", "orders"))
	if !eff["INSERT"].Has || eff["INSERT"].Sources[0].Kind != "database" || eff["INSERT"].Sources[0].Via != "reader@%" {
		t.Fatalf("INSERT should come from reader's database grant: %+v", eff["INSERT"])
	}
	plan := planTableAccess(m, []taChange{{Principal: "budi@%", Schema: "shop", Table: "orders", Grant: []string{"UPDATE"}, Revoke: []string{"SELECT"}}})
	got := plan.Batches[0].Statements
	if plan.Batches[0].Database != "" || len(got) != 2 ||
		got[0] != "GRANT UPDATE ON `shop`.`orders` TO 'budi'@'%'" ||
		got[1] != "REVOKE SELECT ON `shop`.`orders` FROM 'budi'@'%'" {
		t.Fatalf("mysql plan: %+v", plan.Batches)
	}
}

func TestTableAccessSubPath(t *testing.T) {
	got := taSubPath("/api/connections/3/table-access/requests/12/decide")
	if strings.Join(got, "|") != "requests|12|decide" {
		t.Fatalf("taSubPath: %v", got)
	}
	if taSubPath("/api/connections/3/table-access") != nil {
		t.Fatalf("expected nil")
	}
}

// ── Against a real PostgreSQL ────────────────────────────────────────
//
// NIAS_TEST_TARGET_PG_URL points at a throwaway database the test may create
// roles and tables in, e.g.
//
//	NIAS_TEST_TARGET_PG_URL="postgres://postgres@localhost:5432/ta_target?sslmode=disable" \
//	  go test -run TestTableAccessPGIntegration ./handlers/

func TestTableAccessPGIntegration(t *testing.T) {
	url := os.Getenv("NIAS_TEST_TARGET_PG_URL")
	if url == "" {
		t.Skip("NIAS_TEST_TARGET_PG_URL not set")
	}
	db, err := sql.Open("postgres", url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Skipf("target PostgreSQL unreachable: %v", err)
	}
	ctx := context.Background()
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	cleanup := func() {
		for _, q := range []string{
			`DROP SCHEMA IF EXISTS ta_app CASCADE`,
			`DROP ROLE IF EXISTS ta_budi`, `DROP ROLE IF EXISTS ta_analyst`,
		} {
			db.ExecContext(ctx, q)
		}
	}
	cleanup()
	defer cleanup()
	exec(`CREATE ROLE ta_analyst NOLOGIN`)
	exec(`CREATE ROLE ta_budi LOGIN PASSWORD 'x' IN ROLE ta_analyst`)
	exec(`CREATE SCHEMA ta_app`)
	exec(`CREATE TABLE ta_app.orders (id serial primary key, total int)`)
	exec(`CREATE TABLE ta_app.invoices (id serial primary key)`)
	exec(`CREATE VIEW ta_app.order_totals AS SELECT sum(total) AS s FROM ta_app.orders`)
	exec(`GRANT USAGE ON SCHEMA ta_app TO ta_analyst`)
	exec(`GRANT SELECT ON ta_app.orders TO ta_analyst`)

	m, err := loadTableAccessModel(ctx, db, "postgres", "")
	if err != nil {
		t.Fatal(err)
	}
	budi := m.principal("ta_budi")
	if budi == nil || !containsStr(budi.Inherits, "ta_analyst") {
		t.Fatalf("ta_budi should inherit ta_analyst: %+v", budi)
	}
	orders := m.table("ta_app", "orders")
	if orders == nil || m.table("ta_app", "order_totals").Kind != "view" {
		t.Fatalf("tables not loaded")
	}
	if e := m.effective(budi, orders); !e["SELECT"].Has || e["INSERT"].Has {
		t.Fatalf("effective on orders: %+v", e)
	}
	if !m.schemaUsage(budi, "ta_app") {
		t.Fatalf("ta_budi should have USAGE via role")
	}
	if len(m.sequences["ta_app.invoices"]) != 1 {
		t.Fatalf("serial sequence not found: %+v", m.sequences)
	}

	plan := planTableAccess(m, []taChange{{Principal: "ta_budi", Schema: "ta_app", Table: "invoices", Grant: []string{"SELECT", "INSERT"}}})
	for _, s := range plan.Batches[0].Statements {
		exec(s)
	}
	m, err = loadTableAccessModel(ctx, db, "postgres", "")
	if err != nil {
		t.Fatal(err)
	}
	e := m.effective(m.principal("ta_budi"), m.table("ta_app", "invoices"))
	if !e["SELECT"].Has || !e["INSERT"].Has || e["SELECT"].Sources[0].Kind != "direct" {
		t.Fatalf("after grant: %+v", e)
	}
	// The grant really works: INSERT through the serial default needs the sequence.
	var ok bool
	if err := db.QueryRowContext(ctx, `SELECT has_sequence_privilege('ta_budi', 'ta_app.invoices_id_seq', 'USAGE')`).Scan(&ok); err != nil || !ok {
		t.Fatalf("sequence USAGE missing: %v %v", ok, err)
	}
	if !taTableAssigned(m.table("ta_app", "invoices")) || taTableAssigned(m.table("ta_app", "order_totals")) {
		t.Fatalf("taTableAssigned mismatch")
	}
}
