package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

type testGuestOrderLimiter struct {
	calls  atomic.Int32
	reject atomic.Bool
}

func (limiter *testGuestOrderLimiter) allow(_ context.Context, _ uuid.UUID, _ *http.Request) error {
	limiter.calls.Add(1)
	if limiter.reject.Load() {
		return cartRequestError{http.StatusTooManyRequests, "Слишком много попыток. Попробуйте позже"}
	}
	return nil
}

func TestCheckoutConfirmation(t *testing.T) {
	pool := testCartDatabase(t, "testdata/order_history_schema.sql", "testdata/guest_history_rows.sql", "testdata/checkout_confirmation_schema.sql")
	key := []byte("test-only")
	limit := &testGuestOrderLimiter{}
	auth := &accountAuth{
		db: pool, cartDB: pool, key: key, guestOrigin: guestOrigin,
		confirmation: &checkoutConfirmation{guestEnabled: true, guestLimiter: limit},
	}
	handler := newHandler(pool, nil, auth, true)
	account := profileCookie(t, key, testAccountID, false, false, false)
	admin := profileCookie(t, key, testAdminID, true, true, false)
	guest := guestHistoryCookie(t, key, firstGuestID, guestAudience, time.Now().Add(time.Hour).Unix())
	variant := uuid.MustParse("00000000-0000-4000-8000-000000000601")
	items := []cartItem{{VariantID: variant, Quantity: 2}}

	const cartPath = "/api/checkout/cart"
	cart := parseSavedQuote(t, newCartRequest(t, handler, http.MethodGet, cartPath, nil, account))
	promo := "FIXTURE-ONLY"
	cartRequest := cartRequest{CartID: cart.Order.ID, ExpectedRevision: &cart.Order.CartRevision, Items: items, PromoCode: &promo}
	response := newCartRequest(t, handler, http.MethodPut, cartPath, cartRequest, account)
	var saved cartQuote
	readOrderHistory(t, response, &saved)

	phone := "+375290000001"
	request := checkoutRequest{
		CartID: saved.Order.ID, ExpectedRevision: &saved.Order.CartRevision, CheckoutKey: uuid.New(),
		Items: items, PromoCode: &promo, ExpectedTotalCents: &saved.TotalCents,
		Details: &checkoutDetails{Phone: &phone, FirstName: "Тест", SecondName: "Покупатель",
			DeliveryMethod: "pickup", PaymentMethod: "cash", OfferConsent: true},
	}
	accountPath := "/api/checkout"
	outsideZone := request
	outsideDetails := *request.Details
	outsideDetails.DeliveryMethod = "standart"
	outsideDetails.Address = &deliveryAddress{City: "Витебск", Street: "Тестовая", House: "4"}
	outsideZone.Details = &outsideDetails
	assertCartStatus(t, newCartRequest(t, handler, http.MethodPost, accountPath, outsideZone, account), http.StatusBadRequest)
	subtotal := saved.TotalCents + 1
	changedPrice := request
	changedPrice.ExpectedTotalCents = &subtotal
	assertCartStatus(t, newCartRequest(t, handler, http.MethodPost, accountPath, changedPrice, account), http.StatusConflict)
	oldRevision := *request.ExpectedRevision - 1
	staleCart := request
	staleCart.ExpectedRevision = &oldRevision
	assertCartStatus(t, newCartRequest(t, handler, http.MethodPost, accountPath, staleCart, account), http.StatusConflict)
	assertCartStatus(t, newCartRequest(t, handler, http.MethodPost, accountPath, request, nil), http.StatusUnauthorized)

	accountVisit := uuid.NewString()
	var outstanding sync.WaitGroup
	for range 10 {
		outstanding.Go(func() {
			response := newCartRequest(t, handler, http.MethodPost, accountPath, request, account, accountVisit)
			if response.Code != http.StatusOK {
				t.Errorf("checkout status = %d, want 200: %s", response.Code, response.Body)
				return
			}
			var result order
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Error(err)
				return
			}
			if result.ID != request.CartID || result.Status != "Checked" || result.PaymentStatus != "Pending" ||
				len(result.Products) != 1 || result.Products[0].HistoricalPrice != 90.13 ||
				result.Products[0].Quantity != 2 || result.TotalPrice != saved.Order.TotalPrice {
				t.Error("checkout returned an inconsistent order")
			}
		})
	}
	outstanding.Wait()
	assertCartStatus(t, newCartRequest(t, handler, http.MethodPost, accountPath, request, account, uuid.NewString()), http.StatusOK)
	var storedVisit *string
	var used, logged, events int
	if err := pool.QueryRow(t.Context(), `
		SELECT used_count, (SELECT count(*) FROM promo_code_usage),
			(SELECT analytics_visit_id::text FROM "order" WHERE id = $2), (SELECT count(*) FROM analytics_event)
		FROM promo_code WHERE code = $1`, promo, request.CartID).Scan(&used, &logged, &storedVisit, &events); err != nil {
		t.Fatal(err)
	}
	if storedVisit == nil || *storedVisit != accountVisit {
		t.Fatal("phone checkout did not preserve the initial visit on retry")
	}
	if used != 1 || logged != 1 {
		t.Fatalf("repeated checkout consumed promo %d times, logged %d", used, logged)
	}
	if events != 0 {
		t.Fatalf("checkout created %d analytics events", events)
	}
	assertCartStatus(t, newCartRequest(t, handler, http.MethodPost, accountPath, request, admin), http.StatusConflict)
	otherDetails := *request.Details
	message := "Другая просьба"
	otherDetails.Comment = &message
	conflict := request
	conflict.Details = &otherDetails
	assertCartStatus(t, newCartRequest(t, handler, http.MethodPost, accountPath, conflict, account), http.StatusConflict)

	guestPhone := "+375290000011"
	guestDetails := *request.Details
	guestDetails.Phone = &guestPhone
	guestDetails.PaymentMethod = "online"
	guestDetails.DeliveryMethod = "post"
	guestDetails.IsCourierDelivery = true
	guestDetails.PostPlacementID = new(int32(24))
	guestDetails.DeliveryPostAddress = new("Отделение №24 - Витебск, Тестовая, 10")
	guestDetails.Address = outsideDetails.Address
	guestPrice, err := quoteCart(t.Context(), pool, quoteRequest{Items: items, DeliveryMethod: &guestDetails.DeliveryMethod, IsCourierDelivery: &guestDetails.IsCourierDelivery})
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(0)
	guestRequest := checkoutRequest{
		CartID: uuid.New(), ExpectedRevision: &revision, CheckoutKey: uuid.New(), Items: items,
		Details: &guestDetails, ExpectedTotalCents: &guestPrice.TotalCents,
	}
	guestID := uuid.Nil
	guestVisit := uuid.NewString()
	for _, visit := range []string{guestVisit, uuid.NewString()} {
		var original order
		readOrderHistory(t, guestCheckoutRequest(t, handler, guestRequest, guest, guestCSRF, visit), &original)
		if original.ID == uuid.Nil || original.PersonID.String() != firstGuestID ||
			original.PaymentStatus != "Processing" || original.PaymentID != nil || original.PaymentFormURL != nil {
			t.Fatal("guest checkout returned the wrong owner or payment state")
		}
		if guestID != uuid.Nil && original.ID != guestID {
			t.Fatal("guest retry created another order")
		}
		guestID = original.ID
	}
	if err := pool.QueryRow(t.Context(), `SELECT analytics_visit_id::text FROM "order" WHERE id = $1`, guestID).Scan(&storedVisit); err != nil {
		t.Fatal(err)
	}
	if storedVisit == nil || *storedVisit != guestVisit {
		t.Fatal("guest checkout did not preserve the initial visit on retry")
	}
	if limit.calls.Load() != 1 {
		t.Fatalf("guest retries reserved %d quota entries, want one", limit.calls.Load())
	}
	assertCartStatus(t, guestCheckoutRequest(t, handler, guestRequest, guest, "wrong"), http.StatusUnauthorized)
	guestRequest.CheckoutKey = uuid.New()
	invalidGuest := guestRequest
	invalidDetails := *guestRequest.Details
	invalidDetails.OfferConsent = false
	invalidGuest.Details = &invalidDetails
	assertCartStatus(t, guestCheckoutRequest(t, handler, invalidGuest, guest, guestCSRF), http.StatusBadRequest)
	if limit.calls.Load() != 2 {
		t.Fatalf("invalid new checkout left the quota count at %d, want 2", limit.calls.Load())
	}
	limit.reject.Store(true)
	rejected := guestCheckoutRequest(t, handler, guestRequest, guest, guestCSRF)
	assertCartStatus(t, rejected, http.StatusTooManyRequests)
	if rejected.Header().Get("Retry-After") != "60" {
		t.Fatal("throttled checkout did not return Retry-After")
	}
}

func TestCheckoutRejectsTotalsThatLoseCentsWhenStored(t *testing.T) {
	pool := testCartDatabase(t, "testdata/checkout_confirmation_schema.sql")
	catalogPriceFixtureWrite(t, pool, `UPDATE product_variant SET price_cents = 200001
		WHERE id = '00000000-0000-4000-8000-000000000601';
		UPDATE promotion SET is_active = false`)
	key := []byte("test-only")
	auth := &accountAuth{
		db: pool, cartDB: pool, fullDB: pool, key: key,
		confirmation: &checkoutConfirmation{guestEnabled: true},
	}
	handler := newHandler(pool, nil, auth, true)
	account := profileCookie(t, key, testAccountID, false, false, false)
	items := []cartItem{{VariantID: uuid.MustParse("00000000-0000-4000-8000-000000000601"), Quantity: 99}}

	const cartPath = "/api/checkout/cart"
	cart := parseSavedQuote(t, newCartRequest(t, handler, http.MethodGet, cartPath, nil, account))
	save := cartRequest{CartID: cart.Order.ID, ExpectedRevision: &cart.Order.CartRevision, Items: items}
	var saved cartQuote
	readOrderHistory(t, newCartRequest(t, handler, http.MethodPut, cartPath, save, account), &saved)
	if saved.TotalCents != 19800099 {
		t.Fatalf("quote total = %d, want 19800099", saved.TotalCents)
	}

	phone := "+375290000001"
	checkout := checkoutRequest{
		CartID: saved.Order.ID, ExpectedRevision: &saved.Order.CartRevision, CheckoutKey: uuid.New(),
		Items: items, ExpectedTotalCents: &saved.TotalCents,
		Details: &checkoutDetails{Phone: &phone, FirstName: "Тест", SecondName: "Покупатель",
			DeliveryMethod: "pickup", PaymentMethod: "online", OfferConsent: true},
	}
	assertCartStatus(t, newCartRequest(t, handler, http.MethodPost, "/api/checkout", checkout, account), http.StatusBadRequest)
	assertCartStatus(t, newCartRequest(t, handler, http.MethodGet, "/api/order/person/checkout?withPayment=true", nil, account), http.StatusBadRequest)

	var status, paymentStatus string
	var unsaved bool
	err := pool.QueryRow(t.Context(), `SELECT status::text, payment_status::text,
		checkout_key IS NULL AND payment_id IS NULL AND unit_price IS NULL AND unit_cost_price IS NULL
		FROM "order" o JOIN order_product op ON op.order_id = o.id WHERE o.id = $1`, saved.Order.ID).
		Scan(&status, &paymentStatus, &unsaved)
	if err != nil || !unsaved || status != "NotChecked" || paymentStatus != "Pending" {
		t.Fatalf("checkout changed order: status=%s payment=%s unsaved=%t error=%v", status, paymentStatus, unsaved, err)
	}
}

func TestCheckoutKeepsBundleCompositionAfterCatalogChanges(t *testing.T) {
	pool := testCartDatabase(t, "testdata/checkout_confirmation_schema.sql", "migrations/0002_promotion_draft.sql")
	catalogPriceFixtureWrite(t, pool, `UPDATE product SET bundle_items = '[
		{"variantId":"00000000-0000-4000-8000-000000000604","name":"Бета: сыворотка","volume":50,"quantity":1,"isGift":false},
		{"name":"Пробник","quantity":2,"isGift":true}]'
		WHERE id = '00000000-0000-4000-8000-000000000501'`)
	key := []byte("test-only")
	auth := &accountAuth{db: pool, cartDB: pool, promotionDB: pool, key: key, confirmation: &checkoutConfirmation{guestEnabled: true}}
	handler := newHandler(pool, nil, auth, true)
	account := profileCookie(t, key, testAccountID, false, false, false)
	items := []cartItem{{VariantID: uuid.MustParse("00000000-0000-4000-8000-000000000601"), Quantity: 2}}
	const cartPath = "/api/checkout/cart"
	cart := parseSavedQuote(t, newCartRequest(t, handler, http.MethodGet, cartPath, nil, account))
	save := cartRequest{CartID: cart.Order.ID, ExpectedRevision: &cart.Order.CartRevision, Items: items}
	var saved cartQuote
	readOrderHistory(t, newCartRequest(t, handler, http.MethodPut, cartPath, save, account), &saved)
	phone := "+375290000001"
	request := checkoutRequest{
		CartID: saved.Order.ID, ExpectedRevision: &saved.Order.CartRevision, CheckoutKey: uuid.New(),
		Items: items, ExpectedTotalCents: &saved.TotalCents,
		Details: &checkoutDetails{Phone: &phone, FirstName: "Тест", SecondName: "Покупатель",
			DeliveryMethod: "pickup", PaymentMethod: "cash", OfferConsent: true},
	}
	assertBundle := func(result order) {
		t.Helper()
		if result.TotalPrice != saved.Order.TotalPrice || len(result.Products) != 1 || result.Products[0].Quantity != 2 {
			t.Fatalf("expected the same bundle price and quantity: %+v", result)
		}
		composition := result.Products[0].BundleItems
		if len(result.Products[0].Product.BundleItems) != 0 || len(composition) != 2 || composition[0].Name != "Бета: сыворотка" || composition[0].IsGift ||
			composition[1].Name != "Пробник" || composition[1].Quantity != 2 || !composition[1].IsGift {
			t.Fatalf("expected the original bundle composition: %+v", composition)
		}
	}
	var result order
	readOrderHistory(t, newCartRequest(t, handler, http.MethodPost, "/api/checkout", request, account, "invalid"), &result)
	assertBundle(result)
	catalogPriceFixtureWrite(t, pool, `UPDATE product SET bundle_items = '[{"name":"Упаковка","quantity":1,"isGift":true}]'
		WHERE id = '00000000-0000-4000-8000-000000000501';
		UPDATE promotion SET is_active = false`)
	var historical struct{ Data order }
	readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, "/api/order/"+request.CartID.String(), nil, account), &historical)
	assertBundle(historical.Data)
	var retried order
	readOrderHistory(t, newCartRequest(t, handler, http.MethodPost, "/api/checkout", request, account, uuid.NewString()), &retried)
	assertBundle(retried)
	var visit *string
	var discount *int64
	var promotion *string
	if err := pool.QueryRow(t.Context(), `SELECT o.analytics_visit_id::text, op.analytics_promotion_id::text,
		op.analytics_promotion_discount_cents FROM "order" o JOIN order_product op ON op.order_id = o.id WHERE o.id = $1`,
		result.ID).Scan(&visit, &promotion, &discount); err != nil {
		t.Fatal(err)
	}
	if visit != nil {
		t.Fatal("invalid visit ID was recorded or retry attached a later visit")
	}
	if promotion == nil || *promotion != "00000000-0000-4000-8000-000000000701" || discount == nil || *discount != 3696 {
		t.Fatal("the winning automatic promotion and the whole-line discount were not preserved")
	}
}

func guestCheckoutRequest(t *testing.T, handler http.Handler, body checkoutRequest, cookie *http.Cookie, csrf string, visit ...string) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, guestReadPath, bytes.NewReader(payload))
	req.AddCookie(cookie)
	req.Header.Set("Origin", guestOrigin)
	req.Header.Set("X-Guest-CSRF", csrf)
	req.Header.Set("Content-Type", "application/json")
	if len(visit) > 0 {
		req.Header.Set("X-Analytics-Visit", visit[0])
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}
