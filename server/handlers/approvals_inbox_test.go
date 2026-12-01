package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// The inbox lists a request under "waiting" only for approvers of its current
// step (and admins), and under "mine" for its creator.
func TestApprovalsInbox(t *testing.T) {
	initAccessTestDB(t)
	creator := insertReturningID(t, `INSERT INTO users (username, password, role) VALUES ('ap_creator','x','user')`)
	approver := insertReturningID(t, `INSERT INTO users (username, password, role) VALUES ('ap_approver','x','user')`)
	other := insertReturningID(t, `INSERT INTO users (username, password, role) VALUES ('ap_other','x','user')`)
	conn := insertReturningID(t, `INSERT INTO connections (name, driver, host, port, database, username, password, ssl) VALUES ('ap-db','postgres','h',5432,'d','u','p',0)`)
	wf := insertReturningID(t, `INSERT INTO approval_workflow (name) VALUES ('ap-wf')`)
	step := insertReturningID(t, `INSERT INTO workflow_step (workflow_id, step_order, name) VALUES (`+itoa(wf)+`, 1, 'review')`)
	insertReturningID(t, `INSERT INTO step_approver (step_id, approver_type, approver_id) VALUES (`+itoa(step)+`, 'user', `+itoa(approver)+`)`)
	insertReturningID(t, `INSERT INTO query_approval_request (title, conn_id, statement, status, creator_id, workflow_id, current_step) VALUES ('Fix totals', `+itoa(conn)+`, 'UPDATE t SET x=1', 'pending_review', `+itoa(creator)+`, `+itoa(wf)+`, 1)`)

	call := func(userID int64, role string) (waiting, mine []approvalInboxItem) {
		req := httptest.NewRequest(http.MethodGet, "/api/approvals/inbox", nil)
		req.Header.Set("X-User-ID", itoa(userID))
		req.Header.Set("X-User-Role", role)
		rec := httptest.NewRecorder()
		ApprovalsInbox()(rec, req)
		var body struct{ Waiting, Mine []approvalInboxItem }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v (%s)", err, rec.Body.String())
		}
		return body.Waiting, body.Mine
	}

	if w, _ := call(approver, "user"); len(w) != 1 || w[0].Kind != "sql" || w[0].Title != "Fix totals" || w[0].Requester != "ap_creator" {
		t.Fatalf("approver should see the request waiting: %+v", w)
	}
	if w, _ := call(other, "user"); len(w) != 0 {
		t.Fatalf("a non-approver must not see it waiting: %+v", w)
	}
	if w, m := call(creator, "user"); len(w) != 0 || len(m) != 1 {
		t.Fatalf("creator: waiting=%+v mine=%+v", w, m)
	}
	if w, _ := call(other, "admin"); len(w) != 1 {
		t.Fatalf("admin sees everything waiting: %+v", w)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
