package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// ListUsers used to run a query per user while its own cursor was still open.
// On SQLite the pool has one connection, so the nested query waited forever
// and every later request hung. It must answer with more than one user.
func TestListUsersDoesNotDeadlockOnSQLite(t *testing.T) {
	initAccessTestDB(t)
	insertReturningID(t, `INSERT INTO users (username, password, role) VALUES ('lu_a', 'x', 'user')`)
	insertReturningID(t, `INSERT INTO users (username, password, role) VALUES ('lu_b', 'x', 'user')`)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		ListUsers()(rec, httptest.NewRequest(http.MethodGet, "/api/admin/users", nil))
		done <- rec
	}()
	select {
	case rec := <-done:
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		var users []UserInfo
		if err := json.Unmarshal(rec.Body.Bytes(), &users); err != nil {
			t.Fatal(err)
		}
		if len(users) < 2 {
			t.Fatalf("expected at least 2 users, got %d", len(users))
		}
		for _, u := range users {
			if u.EffectivePermissions == nil {
				t.Fatalf("user %s has no effective permissions", u.Username)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ListUsers hung (nested query while the cursor held the only SQLite connection)")
	}
}
