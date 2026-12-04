package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestAnalyticsRange(t *testing.T) {
	now := time.Date(2025, time.August, 3, 22, 30, 0, 0, time.UTC)
	r, err := parseAnalyticsRange("", "", now)
	if err != nil || r.From.Format(time.DateOnly) != "2025-07-29" || r.Previous.Format(time.DateOnly) != "2025-07-22" ||
		r.ToExclusive.UTC().Format(time.RFC3339) != "2025-08-04T21:00:00Z" {
		t.Fatalf("unexpected Minsk calendar bounds: %+v %v", r, err)
	}
	for _, dates := range [][2]string{{"2025-08-01", "2025-08-05"}, {"2024-01-01", "2025-01-02"}, {"2025-08-04", ""}} {
		if _, err := parseAnalyticsRange(dates[0], dates[1], now); err == nil {
			t.Fatalf("accepted invalid range %v", dates)
		}
	}
}

func TestAnalyticsReportAndCollection(t *testing.T) {
	pool := testCartDatabase(t, "testdata/guest_history_rows.sql", "testdata/checkout_confirmation_schema.sql",
		"migrations/0004_articles.sql", "migrations/0006_product_collections.sql")
	auth := &accountAuth{db: pool, fullDB: pool, key: []byte("test-only"), guestOrigin: "https://shop.example.test"}
	handler := newHandler(pool, nil, auth, false)
	visit, product := uuid.New(), uuid.MustParse("00000000-0000-4000-8000-000000000501")
	batch := analyticsBatch{VisitID: visit, Events: []analyticsEvent{
		{ID: visit, Kind: "visit", Source: "instagram", Campaign: "winter_care", Device: "mobile"},
		{ID: uuid.New(), Kind: "product_view", EntityID: &product, Context: "product"},
		{ID: uuid.New(), Kind: "cart_add", EntityID: &product, Context: "product"},
		{ID: uuid.New(), Kind: "checkout_start"},
		{ID: uuid.New(), Kind: "sms_requested"},
		{ID: uuid.New(), Kind: "sms_verified"},
		{ID: uuid.New(), Kind: "delivery_outside"},
		{ID: uuid.New(), Kind: "delivery_recovered"},
		{ID: uuid.New(), Kind: "payment_redirect"},
	}}
	data, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	post := func(origin string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/analytics/events", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	assertCartStatus(t, post("https://unrelated.example.test", data), http.StatusForbidden)
	invalid := append([]byte(`{"email":"unused@example.test",`), data[1:]...)
	assertCartStatus(t, post(auth.guestOrigin, invalid), http.StatusBadRequest)
	assertCartStatus(t, post(auth.guestOrigin, data), http.StatusNoContent)
	assertCartStatus(t, post(auth.guestOrigin, data), http.StatusNoContent)

	tx, err := pool.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadWrite})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	var count int
	if err := tx.QueryRow(t.Context(), "SELECT count(*) FROM analytics_event").Scan(&count); err != nil || count != len(batch.Events) {
		t.Fatalf("duplicate recording: %d / %v", count, err)
	}
	writes := []struct {
		sql  string
		args []any
	}{
		{`UPDATE analytics_event SET occurred_at = '2025-08-03T22:00:00Z'`, nil},
		{`UPDATE "order" SET created_at = '2025-08-03T22:30:00Z', status = 'Completed', payment_status = 'Completed',
				payment_method = 'online', delivery_method = 'standart', total_price = 55.25, delivery_cost = 10,
				analytics_visit_id = $1, promo_code_id = '00000000-0000-4000-8000-000000000711',
				discount_amount = 30 WHERE id = '00000000-0000-4000-8000-000000000921'`, []any{visit}},
		{`UPDATE order_product SET unit_price = 55.25, analytics_promotion_discount_cents = 1000,
				analytics_promotion_id = gen_random_uuid() WHERE order_id = '00000000-0000-4000-8000-000000000921'`, nil},
		{`INSERT INTO order_product (order_id, variant_id, quantity, unit_price, unit_cost_price)
			VALUES ('00000000-0000-4000-8000-000000000921', '00000000-0000-4000-8000-000000000604', 1, 20, 10)`, nil},
		{`INSERT INTO promo_code_usage (promo_code_id, order_id, person_id, discount_amount)
			VALUES ('00000000-0000-4000-8000-000000000711', '00000000-0000-4000-8000-000000000921',
				'00000000-0000-4000-8000-000000000611', 20)`, nil},
		{`UPDATE "order" SET status = 'Cancelled' WHERE id = '00000000-0000-4000-8000-000000000925'`, nil},
	}
	for _, write := range writes {
		if _, err := tx.Exec(t.Context(), write.sql, write.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}

	admin := profileCookie(t, auth.key, testAdminID, true, true, false)
	customer := profileCookie(t, auth.key, testAccountID, false, false, false)
	const reportURL = "/api/analytics/report?from=2025-08-04&to=2025-08-04"
	assertCartStatus(t, newCartRequest(t, handler, http.MethodGet, reportURL, nil, customer), http.StatusUnauthorized)
	response := newCartRequest(t, handler, http.MethodGet, reportURL, nil, admin)
	var report struct {
		TrackingSince string
		Current       map[string]int
		Previous      map[string]int
		Daily         []struct{ Date string }
		Funnel        []map[string]any
		Tables        map[string][]map[string]any
	}
	readOrderHistory(t, response, &report)
	want := map[string]int{
		"orders": 3, "completed": 1, "cancelled": 1, "salesCents": 4525, "deliveryCents": 1000,
		"averageCents": 4525, "repeatCustomers": 1, "customers": 1, "visits": 1, "converted": 1,
	}
	for name, value := range want {
		if report.Current[name] != value {
			t.Errorf("current[%s] = %d, want %d", name, report.Current[name], value)
		}
	}
	if report.TrackingSince != "2025-08-04" || len(report.Daily) != 1 || report.Daily[0].Date != "2025-08-04" || report.Previous["orders"] != 0 {
		t.Fatalf("unexpected reporting dates: %+v", report)
	}
	if len(report.Funnel) != 3 || report.Funnel[1]["paymentPaid"] != float64(1) ||
		report.Funnel[1]["deliveryRecovered"] != float64(1) || report.Funnel[2]["visits"] != float64(0) ||
		report.Funnel[1]["productToCart"] != float64(1) || report.Funnel[1]["cartToCheckout"] != float64(1) ||
		report.Funnel[1]["checkoutToOrder"] != float64(1) {
		t.Fatalf("unexpected funnel result: %+v", report.Funnel)
	}
	if rows := report.Tables["products"]; len(rows) != 2 || rows[0]["amountCents"] != float64(3138) ||
		rows[1]["amountCents"] != float64(1387) || rows[0]["views"] != float64(1) {
		t.Fatalf("expected product price snapshots, a single view, and the exact net amount split, got %+v", rows)
	}
	if rows := report.Tables["promotions"]; len(rows) != 1 || rows[0]["discountCents"] != float64(1000) {
		t.Fatalf("expected actual historical item discount, got %+v", rows)
	}
	if rows := report.Tables["promoCodes"]; len(rows) != 1 || rows[0]["discountCents"] != float64(2000) {
		t.Fatalf("expected promo code discount only, got %+v", rows)
	}
	if rows := report.Tables["campaigns"]; len(rows) != 1 || rows[0]["context"] != "winter_care" || rows[0]["orders"] != float64(1) {
		t.Fatalf("expected attribution to the visit campaign, got %+v", rows)
	}
	if err := pruneAnalytics(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM analytics_event").Scan(&count); err != nil || count != 0 {
		t.Fatalf("expired events retained: %d / %v", count, err)
	}
}
