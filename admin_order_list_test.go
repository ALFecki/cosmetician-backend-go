package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestAdminOrderListUsesCheckoutContactsAndPages(t *testing.T) {
	pool := testCartDatabase(t)
	key := []byte("admin-orders-fixture")
	handler := newHandler(pool, nil, &accountAuth{db: pool, key: key}, false)
	path := "/api/admin/orders/search"
	for _, role := range []struct {
		id        string
		moderator bool
	}{
		{testAccountID, false},
		{testModeratorID, true},
	} {
		cookie := profileCookie(t, key, role.id, false, role.moderator, false)
		assertCartStatus(t, newCartRequest(t, handler, http.MethodPost, path, map[string]any{}, cookie), http.StatusUnauthorized)
	}
	assertCartStatus(t, newCartRequest(t, handler, http.MethodPost, path, map[string]any{}, nil), http.StatusUnauthorized)

	tx, err := pool.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadWrite})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	_, err = tx.Exec(t.Context(), `INSERT INTO "order" (id, person_id, status, order_id, total_price, is_deleted, created_at, contact_snapshot)
		VALUES
		('10000000-0000-4000-8000-000000000001', $1, 'Checked', '101', 81, false, '2026-11-18 20:59:59Z', NULL),
		('10000000-0000-4000-8000-000000000002', $1, 'InDelivery', '102', 124, false, '2026-11-18 21:00Z',
		 '{"firstName":"Анна","secondName":"Примерова","phone":"+375291234567","email":null}'),
		('10000000-0000-4000-8000-000000000003', $1, 'Checked', '103', 19, false, '2026-11-18 21:00Z', NULL),
		('10000000-0000-4000-8000-000000000004', $1, 'NotChecked', '104', 15, false, '2026-11-20 07:00Z', NULL),
		('10000000-0000-4000-8000-000000000005', $1, 'Checked', '105', 15, true, '2026-11-20 07:00Z', NULL)`, testAccountID)
	if err != nil {
		t.Fatal(err)
	}

	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}

	admin := profileCookie(t, key, testAdminID, true, true, false)
	for _, test := range []struct {
		name, query string
		total       int
		orders      []string
	}{
		{"stable date sort and first page", `{"limit":2}`, 3, []string{"103", "102"}},
		{"second page keeps total", `{"limit":2,"page":2}`, 3, []string{"101"}},
		{"empty page keeps total", `{"limit":2,"page":3}`, 3, []string{}},
		{"created ascending", `{"sort":"oldest"}`, 3, []string{"101", "102", "103"}},
		{"amount and status", `{"status":"Checked","sort":"amount_low"}`, 2, []string{"103", "101"}},
		{"Minsk date boundaries and status", `{"status":"Checked","from":"2026-11-19","to":"2026-11-19"}`, 1, []string{"103"}},
		{"upper bound alone excludes next midnight", `{"to":"2026-11-18"}`, 1, []string{"101"}},
		{"lower bound alone includes midnight", `{"from":"2026-11-19","limit":1}`, 2, []string{"103"}},
		{"order number", `{"q":"#102"}`, 1, []string{"102"}},
		{"snapshot name", `{"q":"анна примерова"}`, 1, []string{"102"}},
		{"formatted snapshot phone", `{"q":"+375 (29) 123-45-67"}`, 1, []string{"102"}},
		{"legacy email only", `{"q":"test@example.invalid"}`, 2, []string{"103", "101"}},
		{"literal percent", `{"q":"%"}`, 0, []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var page struct {
				Data []struct {
					OrderID   string    `json:"orderId"`
					FirstName string    `json:"firstName"`
					Phone     string    `json:"phone"`
					Email     *string   `json:"email"`
					CreatedAt time.Time `json:"createdAt"`
				} `json:"data"`
				Total int `json:"total"`
			}
			response := newCartRequest(t, handler, http.MethodPost, path, json.RawMessage(test.query), admin)
			readOrderHistory(t, response, &page)
			if page.Data == nil {
				t.Fatal("data must be an array")
			}
			actual := make([]string, 0, len(page.Data))
			for _, entry := range page.Data {
				actual = append(actual, entry.OrderID)
				if entry.CreatedAt.IsZero() {
					t.Fatal("creation date is missing")
				}
				if entry.OrderID == "102" {
					if entry.FirstName != "Анна" || entry.Phone != "+375291234567" || entry.Email != nil {
						t.Fatalf("snapshot contact was replaced by the profile: %+v", entry)
					}
				} else if entry.FirstName != "Тест" || entry.Email == nil || *entry.Email != "test@example.invalid" {
					t.Fatalf("legacy profile contact missing: %+v", entry)
				}
			}
			if !slices.Equal(actual, test.orders) || page.Total != test.total {
				t.Fatalf("got %v of %d, want %v of %d", actual, page.Total, test.orders, test.total)
			}
			if response.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("admin responses must not be cached")
			}
		})
	}
	for i, query := range []string{`{"page":0,"limit":2}`, `{"limit":0}`, `{"limit":101}`, `{"status":"NotChecked"}`, `{"sort":"random"}`, `{"q":"x","q":"y"}`,
		`{"from":"2026-11-31"}`, `{"to":"2026-11-9"}`, `{"from":"2026-11-20","to":"2026-11-19"}`} {
		t.Run(fmt.Sprintf("reject %d", i), func(t *testing.T) {
			assertCartStatus(t, newCartRequest(t, handler, http.MethodPost, path, json.RawMessage(query), admin), http.StatusBadRequest)
		})
	}
}
