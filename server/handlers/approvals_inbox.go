package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	appdb "github.com/anveesa/nias/db"
)

// ── Approvals inbox ──────────────────────────────────────────────────
//
// One list of everything that waits for a review, whatever kind it is:
// SQL requests (query_approval_request), change sets, data script runs
// (data_change_plans) and table access requests. Each kind keeps its own
// page for the details and the review actions; the inbox links there.
//
// GET /api/approvals/inbox → { waiting: [...], mine: [...] }
//   waiting: open items the caller can review now (approver of the current
//            workflow step; admins see all; table access → reviewers)
//   mine:    the caller's own items that are still open

type approvalInboxItem struct {
	Kind        string `json:"kind"` // sql | change_set | data_script | table_access
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	Status      string `json:"status"`
	ConnID      int64  `json:"conn_id"`
	Connection  string `json:"connection"`
	Database    string `json:"database"`
	Requester   string `json:"requester"`
	RequesterID int64  `json:"requester_id"`
	CurrentStep int    `json:"current_step"`
	CreatedAt   string `json:"created_at"`
}

// workflowInboxSources are the kinds that go through approval workflows.
var workflowInboxSources = []struct {
	kind, table, title, join string
}{
	{"sql", "query_approval_request", "x.title", ""},
	{"change_set", "change_sets", "x.title", ""},
	{"data_script", "data_change_plans", "COALESCE(ds.name, 'Data script run')", "LEFT JOIN data_scripts ds ON ds.id = x.script_id"},
}

func approvalsTextCast(col string) string {
	if appdb.IsMySQL() {
		return "COALESCE(CAST(" + col + " AS CHAR),'')"
	}
	return "COALESCE(CAST(" + col + " AS TEXT),'')"
}

func ApprovalsInbox() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		userID, _, role := currentUserFromHeaders(r)
		admin := !isAuthEnabled() || role == "admin"

		waiting := []approvalInboxItem{}
		mine := []approvalInboxItem{}

		for _, src := range workflowInboxSources {
			base := fmt.Sprintf(`
				SELECT x.id, %s, x.status, x.conn_id, COALESCE(c.name,''), COALESCE(x.database_name,''),
				       COALESCE(u.username,''), x.creator_id, x.current_step, %s
				FROM %s x
				LEFT JOIN connections c ON c.id = x.conn_id
				LEFT JOIN users u ON u.id = x.creator_id
				%s`, src.title, approvalsTextCast("x.created_at"), src.table, src.join)

			// Waiting for the caller.
			q := base + ` WHERE x.status = 'pending_review'`
			args := []any{}
			if !admin {
				q += `
				  AND EXISTS (
					SELECT 1 FROM workflow_step ws
					JOIN step_approver sa ON sa.step_id = ws.id
					LEFT JOIN roles r ON sa.approver_type = 'role' AND sa.approver_id = r.id
					WHERE ws.workflow_id = x.workflow_id AND ws.step_order = x.current_step
					  AND ((sa.approver_type = 'user' AND sa.approver_id = ?)
					    OR (sa.approver_type = 'role' AND COALESCE(r.name, '') = ?)))`
				args = append(args, userID, role)
			}
			waiting = append(waiting, scanInboxItems(src.kind, q+` ORDER BY x.created_at`, args...)...)

			// The caller's own open items (drafts sent back for changes included).
			if userID > 0 {
				q = base + ` WHERE x.creator_id = ? AND x.status IN ('draft','pending_review','approved','executing')`
				mine = append(mine, scanInboxItems(src.kind, q+` ORDER BY x.created_at DESC`, userID)...)
			}
		}

		// Table access requests have no workflow step: reviewers decide them.
		if taIsReviewer(userID, role) {
			waiting = append(waiting, tableAccessInboxItems(`status = 'pending'`)...)
		}
		if userID > 0 {
			mine = append(mine, tableAccessInboxItems(`requester_id = ? AND status IN ('pending','in_approval')`, userID)...)
		}

		sort.SliceStable(waiting, func(i, j int) bool { return waiting[i].CreatedAt < waiting[j].CreatedAt })
		sort.SliceStable(mine, func(i, j int) bool { return mine[i].CreatedAt > mine[j].CreatedAt })
		json.NewEncoder(w).Encode(map[string]any{"waiting": waiting, "mine": mine})
	}
}

func scanInboxItems(kind, query string, args ...any) []approvalInboxItem {
	rows, err := appdb.DB.Query(appdb.ConvertQuery(query), args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []approvalInboxItem
	for rows.Next() {
		it := approvalInboxItem{Kind: kind}
		if rows.Scan(&it.ID, &it.Title, &it.Status, &it.ConnID, &it.Connection, &it.Database,
			&it.Requester, &it.RequesterID, &it.CurrentStep, &it.CreatedAt) == nil {
			out = append(out, it)
		}
	}
	return out
}

func tableAccessInboxItems(where string, args ...any) []approvalInboxItem {
	list, err := taQueryRequests(where+` ORDER BY id`, args...)
	if err != nil {
		return nil
	}
	out := make([]approvalInboxItem, 0, len(list))
	for _, q := range list {
		names := make([]string, 0, len(q.Items))
		for _, it := range q.Items {
			names = append(names, it.Table)
		}
		title := "Table access: " + strings.Join(names, ", ")
		if len(names) > 3 {
			title = fmt.Sprintf("Table access: %s and %d more", strings.Join(names[:3], ", "), len(names)-3)
		}
		out = append(out, approvalInboxItem{
			Kind: "table_access", ID: q.ID, Title: title, Status: q.Status,
			ConnID: q.ConnID, Connection: connectionNameByID(q.ConnID), Database: q.Database,
			Requester: q.RequesterName, RequesterID: q.RequesterID, CreatedAt: q.CreatedAt,
		})
	}
	return out
}
