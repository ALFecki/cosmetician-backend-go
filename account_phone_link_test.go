package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestLinkPhoneFromLegacyAccount(t *testing.T) {
	for _, tc := range []struct {
		name       string
		source     string
		targetCart bool
		overlap    bool
		retry      bool
		want       int
	}{
		{name: "moves the phone account cart", source: "phone", want: http.StatusOK},
		{name: "combines both carts", source: "phone", targetCart: true, want: http.StatusOK},
		{name: "coalesces overlapping cart lines before applying the limit", source: "phone", targetCart: true, overlap: true, want: http.StatusOK},
		{name: "retries the verified SMS after a rolled back merge", source: "phone", targetCart: true, retry: true, want: http.StatusOK},
		{name: "preserves a separate email account", source: "email", want: http.StatusConflict},
		{name: "preserves an archived account", source: "archived", want: http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := accountWritesFixture(t, "testdata/checkout_confirmation_schema.sql")
			writes.redis = testAccountRedis(t)
			writes.checkoutEnabled = true
			writes.cartDB = writes.store
			writes.confirmation = &checkoutConfirmation{}
			const phone = "+375290004207"
			writes.phone = phoneAuthentication{provider: testAccountSMS{phone}, dailyLimit: 200}
			defer cleanupAccountRedis(t, writes.redis, "phone:cooldown:"+phone, "phone:hour:"+phone, "phone:day:"+phone, "phone:ip:192.0.2.1", "phone:global:day")

			source, orderID, sourceCart, targetCart, checkoutKey := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
			variant := uuid.MustParse("00000000-0000-4000-8000-000000000601")
			var email, password *string
			if tc.source == "email" {
				email, password = new("separate@example.invalid"), new("fixture-password-hash")
			}
			tx, err := writes.store.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadWrite})
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackCart(t.Context(), tx)
			if _, err := tx.Exec(t.Context(), `INSERT INTO person (id, first_name, second_name, email, password, phone, verified_phone,
				phone_verified_at, is_deleted, checkout_details)
				VALUES ($1, 'Новый', 'Профиль', $2, $3, $4, $4, now(), $5, '{"city":"Минск"}')`, source, email, password, phone, tc.source == "archived"); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(t.Context(), `INSERT INTO "order" (id, person_id, status, total_price, cart_revision, checkout_key)
				VALUES ($1, $2, 'Completed', 120, 1, $4), ($3, $2, 'NotChecked', 100, 1, NULL)`, orderID, source, sourceCart, checkoutKey); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(t.Context(), `INSERT INTO order_product (order_id,variant_id,quantity) VALUES ($1,$2,2)`, sourceCart, variant); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(t.Context(), `INSERT INTO promo_code_usage (promo_code_id, order_id, person_id, discount_amount)
				SELECT id,$1,$2,5 FROM promo_code WHERE code='FIXTURE-ONLY'`, orderID, source); err != nil {
				t.Fatal(err)
			}
			if tc.targetCart {
				if _, err := tx.Exec(t.Context(), `INSERT INTO "order" (id, person_id, status, total_price, cart_revision)
					VALUES ($1,$2,'NotChecked',50,1)`, targetCart, testAdminID); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(t.Context(), `INSERT INTO order_product (order_id,variant_id,quantity) VALUES ($1,$2,1)`, targetCart, variant); err != nil {
					t.Fatal(err)
				}
			}
			if tc.overlap {
				if _, err := tx.Exec(t.Context(), `WITH variants AS (
					INSERT INTO product_variant (id,product_id,volume,price,cost_price,is_default,is_deleted,created_at)
					SELECT gen_random_uuid(), product_id, n, price, cost_price, false, false, now()
					FROM product_variant CROSS JOIN generate_series(1,50) n WHERE id=$1 RETURNING id
				) INSERT INTO order_product (order_id,variant_id,quantity)
				SELECT orders.id, variants.id, 1 FROM variants CROSS JOIN unnest(ARRAY[$2::uuid,$3::uuid]) AS orders(id)`, variant, sourceCart, targetCart); err != nil {
					t.Fatal(err)
				}
			}
			if tc.retry {
				if _, err := tx.Exec(t.Context(), `ALTER TABLE promo_code_usage ADD CONSTRAINT fixture_write_failure
					CHECK (person_id <> '00000000-0000-4000-8000-000000000602')`); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}

			handler := accountWriteHandler(writes)
			login := accountRequest(handler, http.MethodPost, "/api/login", `{"email":"admin@example.invalid","password":"test-password"}`, nil)
			claims := accountPayload(t, login)["claims"].(map[string]any)
			legacyCookie := login.Result().Cookies()[0]
			legacyCSRF := claims["csrf_token"].(string)
			start := accountWriteRequest(handler, http.MethodPost, "/api/auth/phone/start", fmt.Sprintf(`{"phone":%q,"purpose":"link"}`, phone), legacyCSRF, legacyCookie)
			challenge := accountRoutePayload(t, start)
			challengeID := challenge["challengeId"].(string)
			defer cleanupAccountRedis(t, writes.redis, phoneChallengePrefix+challengeID)
			verify := func() *httptest.ResponseRecorder {
				request := httptest.NewRequest(http.MethodPost, "/api/auth/phone/verify", strings.NewReader(fmt.Sprintf(`{"challengeId":%q,"code":"12345"}`, challengeID)))
				request.Header.Set("Origin", guestOrigin)
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("X-CSRF-Token", legacyCSRF)
				request.Header.Set("X-Phone-CSRF", challenge["csrfToken"].(string))
				request.AddCookie(legacyCookie)
				request.AddCookie(start.Result().Cookies()[0])
				linked := httptest.NewRecorder()
				handler.ServeHTTP(linked, request)
				return linked
			}
			if tc.retry {
				assertCartStatus(t, verify(), http.StatusInternalServerError)
				var owner uuid.UUID
				if err := writes.db.QueryRow(t.Context(), `SELECT person_id FROM "order" WHERE id=$1`, orderID).Scan(&owner); err != nil || owner != source {
					t.Fatalf("failed merge changed order ownership: %v", err)
				}
				fix, err := writes.store.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadWrite})
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackCart(t.Context(), fix)
				if _, err := fix.Exec(t.Context(), `ALTER TABLE promo_code_usage DROP CONSTRAINT fixture_write_failure`); err != nil {
					t.Fatal(err)
				}
				if err := fix.Commit(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			linked := verify()
			assertCartStatus(t, linked, tc.want)
			if tc.want != http.StatusOK {
				var owner uuid.UUID
				if err := writes.db.QueryRow(t.Context(), `SELECT id FROM person WHERE verified_phone=$1`, phone).Scan(&owner); err != nil || owner != source {
					t.Fatalf("phone owner changed on conflict: %v", err)
				}
				return
			}

			profile := accountPayload(t, linked)["user"].(map[string]any)
			if profile["id"] != testAdminID || profile["verifiedPhone"] != phone || profile["email"] != "admin@example.invalid" ||
				profile["checkoutDetails"].(map[string]any)["city"] != "Минск" {
				t.Fatal("email account did not retain its identity and take the verified phone and checkout details")
			}
			claims = accountPayload(t, linked)["claims"].(map[string]any)
			if claims["is_admin"] != true || claims["phone_auth"] != false {
				t.Fatal("linking dropped the password session's privileges")
			}
			cookie, csrf := linked.Result().Cookies()[0], claims["csrf_token"].(string)
			var historical struct{ Data orderSummary }
			readOrderHistory(t, accountWriteRequest(handler, http.MethodGet, "/api/order_minimal/"+orderID.String(), "", csrf, cookie), &historical)
			summary := historical.Data
			if summary.ID != orderID || summary.PersonID.String() != testAdminID || summary.Status != "Completed" {
				t.Fatal("old order did not transfer to the legacy account")
			}
			var attempt order
			readOrderHistory(t, accountWriteRequest(handler, http.MethodGet, "/api/checkout/attempt/"+checkoutKey.String(), "", csrf, cookie), &attempt)
			if attempt.ID != orderID {
				t.Fatal("checkout attempt no longer resolves to the transferred order")
			}
			var archived bool
			var verified *string
			if err := writes.db.QueryRow(t.Context(), `SELECT is_deleted, verified_phone FROM person WHERE id=$1`, source).Scan(&archived, &verified); err != nil || !archived || verified != nil {
				t.Fatalf("duplicate account remains active: %v", err)
			}
			oldPhoneCookie := profileCookie(t, writes.key, source.String(), false, false, true)
			assertCartStatus(t, accountRequest(handler, http.MethodGet, "/api/check_auth", "", oldPhoneCookie), http.StatusUnauthorized)
			var promoOwner uuid.UUID
			if err := writes.db.QueryRow(t.Context(), `SELECT person_id FROM promo_code_usage WHERE order_id=$1`, orderID).Scan(&promoOwner); err != nil || promoOwner.String() != testAdminID {
				t.Fatalf("promo code use did not move with the order: %v", err)
			}
			var cart cartQuote
			readOrderHistory(t, accountWriteRequest(handler, http.MethodGet, "/api/checkout/cart", "", csrf, cookie), &cart)
			wantCart, wantQuantity := sourceCart, int32(2)
			if tc.targetCart {
				wantCart, wantQuantity = targetCart, 3
			}
			wantLines := 1
			if tc.overlap {
				wantLines = 51
			}
			if cart.Order.ID != wantCart || len(cart.Items) != wantLines || cart.Items[0].VariantID != variant || cart.Items[0].Quantity != wantQuantity {
				t.Fatal("active cart did not retain both profiles' items")
			}
			orderBody, err := json.Marshal(checkoutRequest{
				CartID: cart.Order.ID, ExpectedRevision: &cart.Order.CartRevision, CheckoutKey: uuid.New(),
				Items: cart.Items, ExpectedTotalCents: &cart.TotalCents,
				Details: &checkoutDetails{Phone: new(phone), FirstName: "Тест", SecondName: "Покупатель", DeliveryMethod: "pickup", PaymentMethod: "cash", OfferConsent: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			assertCartStatus(t, accountWriteRequest(handler, http.MethodPost, "/api/checkout", string(orderBody), csrf, cookie), http.StatusOK)

			cleanupAccountRedis(t, writes.redis, "phone:cooldown:"+phone)
			smsStart := accountRequest(handler, http.MethodPost, "/api/auth/phone/start", fmt.Sprintf(`{"phone":%q,"purpose":"login"}`, phone), nil)
			smsChallenge := accountRoutePayload(t, smsStart)
			smsChallengeID := smsChallenge["challengeId"].(string)
			defer cleanupAccountRedis(t, writes.redis, phoneChallengePrefix+smsChallengeID)
			smsVerify := phoneWriteRequest(handler, "/api/auth/phone/verify", fmt.Sprintf(`{"challengeId":%q,"code":"12345"}`, smsChallengeID), smsChallenge["csrfToken"].(string), smsStart.Result().Cookies()[0])
			claims = accountPayload(t, smsVerify)["claims"].(map[string]any)
			if claims["id"] != testAdminID || claims["phone_auth"] != true || claims["is_admin"] != false || claims["is_moderator"] != false {
				t.Fatal("SMS login must reach the same account without administrative privileges")
			}
		})
	}
}
