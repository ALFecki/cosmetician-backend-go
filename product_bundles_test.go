package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
)

const (
	adminBundlePath = "/api/admin/bundles"
	alphaProduct    = "00000000-0000-4000-8000-000000000501"
	betaProduct     = "00000000-0000-4000-8000-000000000502"
	gammaProduct    = "00000000-0000-4000-8000-000000000503"
	archivedProduct = "00000000-0000-4000-8000-000000000504"
	alphaVariant    = "00000000-0000-4000-8000-000000000601"
	archivedVariant = "00000000-0000-4000-8000-000000000603"
	betaVariant     = "00000000-0000-4000-8000-000000000604"
)

type bundleTestItem struct {
	VariantID string
	Name      string
	Volume    *float32
	Quantity  int
	IsGift    bool
}

type bundleTestProduct struct {
	ID, ProductID, Title     string
	Items, BundleItems       []bundleTestItem
	BundleSeparatePriceCents *int64
}

func TestAdminProductBundle(t *testing.T) {
	pool := testCartDatabase(t)
	key := []byte("bundle-test-only")
	handler := newHandler(pool, nil, &accountAuth{db: pool, fullDB: pool, key: key}, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	customer := profileCookie(t, key, testAccountID, false, false, false)
	path := adminBundlePath + "/" + alphaProduct
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodGet, adminBundlePath, "", customer, "fixture-csrf"), http.StatusUnauthorized)
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPut, path, "{}", moderator, ""), http.StatusUnauthorized)
	var entry bundleTestProduct
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, path, "", moderator, "fixture-csrf"), &entry)
	if entry.ProductID != alphaProduct || entry.Title != "Альфа" || entry.Items == nil || len(entry.Items) != 0 {
		t.Fatalf("unconfigured bundle = %+v", entry)
	}

	payload := `{"items":[{"variantId":"` + betaVariant + `","name":"Fake","quantity":2,"isGift":false},` +
		`{"name":"  Миниатюра  ","quantity":1,"isGift":true}]}`
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodPut, path, payload, moderator, "fixture-csrf"), &entry)
	if len(entry.Items) != 2 || entry.Items[0].VariantID != betaVariant || entry.Items[0].Name != "Бета" ||
		entry.Items[0].Volume == nil || *entry.Items[0].Volume != 50 || entry.Items[0].Quantity != 2 || entry.Items[0].IsGift ||
		entry.Items[1].Name != "Миниатюра" || !entry.Items[1].IsGift || entry.Items[1].VariantID != "" || entry.Items[1].Volume != nil {
		t.Fatalf("saved items = %+v", entry.Items)
	}
	var list []bundleTestProduct
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, adminBundlePath, "", moderator, "fixture-csrf"), &list)
	if len(list) != 1 || list[0].ProductID != alphaProduct || len(list[0].Items) != 2 {
		t.Fatalf("bundle list = %+v", list)
	}

	for _, tc := range []struct{ name, id, body string }{
		{"self", alphaProduct, bundleItemPayload(alphaVariant)},
		{"nested gift", gammaProduct, `{"items":[{"variantId":"` + alphaVariant + `","quantity":1,"isGift":true}]}`},
		{"referenced product cannot become a bundle", betaProduct, `{"items":[{"name":"Подарок","quantity":1,"isGift":true}]}`},
		{"archived owner", archivedProduct, `{"items":[{"name":"Подарок","quantity":1,"isGift":true}]}`},
		{"archived variant", gammaProduct, bundleItemPayload(archivedVariant)},
		{"missing variant", gammaProduct, bundleItemPayload("00000000-0000-4000-8000-000000000999")},
		{"incorrect quantity", alphaProduct, `{"items":[{"name":"Подарок","quantity":100,"isGift":true}]}`},
		{"missing gift flag", alphaProduct, `{"items":[{"name":"Подарок","quantity":1}]}`},
		{"empty manual name", alphaProduct, `{"items":[{"name":"  ","quantity":1,"isGift":true}]}`},
		{"too many items", alphaProduct, `{"items":[` + strings.Repeat(`{"name":"Подарок","quantity":1,"isGift":true},`, 30) + `{"name":"Подарок","quantity":1,"isGift":true}]}`},
		{"missing items", alphaProduct, `{"items":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPut, adminBundlePath+"/"+tc.id, tc.body, moderator, "fixture-csrf"), http.StatusBadRequest)
		})
	}

	err := pgx.BeginTxFunc(t.Context(), pool, pgx.TxOptions{AccessMode: pgx.ReadWrite}, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "UPDATE product SET title = 'Изменённая Бета', is_deleted = true WHERE id = $1", betaProduct)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodPut, path, payload, moderator, "fixture-csrf"), &entry)
	if len(entry.Items) != 2 || entry.Items[0].Name != "Бета" || entry.Items[0].Volume == nil || *entry.Items[0].Volume != 50 {
		t.Fatalf("archived component metadata = %+v", entry.Items)
	}
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPut, adminBundlePath+"/"+gammaProduct,
		bundleItemPayload(betaVariant), moderator, "fixture-csrf"), http.StatusBadRequest)
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodPut, path, `{"items":[]}`, moderator, "fixture-csrf"), &entry)
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, adminBundlePath, "", moderator, "fixture-csrf"), &list)
	if entry.Items == nil || len(entry.Items) != 0 || list == nil || len(list) != 0 {
		t.Fatalf("cleared bundle = %+v, list = %+v", entry, list)
	}
}

func TestProductBundleComparison(t *testing.T) {
	pool := testCartDatabase(t, "migrations/0006_product_collections.sql")
	key := []byte("bundle-test-only")
	auth := &accountAuth{db: pool, fullDB: pool, key: key, promotionDB: pool}
	handler := newHandler(pool, nil, auth, false)
	legacyAuth := *auth
	legacyAuth.promotionDB = nil
	legacy := newHandler(pool, nil, &legacyAuth, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	adminPath := adminBundlePath + "/" + gammaProduct
	productPath := "/api/product/" + gammaProduct
	paid := `{"variantId":"` + betaVariant + `","quantity":2,"isGift":false}`
	gift := `{"variantId":"` + alphaVariant + `","quantity":3,"isGift":true}`
	payload := `{"items":[` + paid + `,` + gift + `]}`
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPut, adminPath, payload, moderator, "fixture-csrf"), http.StatusOK)
	update := func(query string, args ...any) {
		t.Helper()
		err := pgx.BeginTxFunc(t.Context(), pool, pgx.TxOptions{AccessMode: pgx.ReadWrite}, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), query, args...)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	update(`INSERT INTO product_collection (slug, title, description, is_published, product_ids)
		VALUES ('sets', 'Набор', '', true, ARRAY[$1::uuid, $2::uuid])`, gammaProduct, betaProduct)

	var entry bundleTestProduct
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, productPath, "", nil, ""), &entry)
	assertBundleComparison(t, entry, 7548)
	if len(entry.BundleItems) != 2 || entry.BundleItems[1].VariantID != alphaVariant || !entry.BundleItems[1].IsGift {
		t.Fatalf("public bundle items = %+v", entry.BundleItems)
	}
	assertBundleHasNoComparison(t, legacy, productPath)
	var list []bundleTestProduct
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, "/api/product?title=Гамма", "", nil, ""), &list)
	if len(list) != 1 || list[0].ID != gammaProduct {
		t.Fatalf("listed products = %+v", list)
	}
	assertBundleComparison(t, list[0], 7548)
	var page struct{ Products []bundleTestProduct }
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, "/api/collections/sets", "", nil, ""), &page)
	if len(page.Products) != 2 || page.Products[0].ID != gammaProduct || page.Products[1].BundleItems != nil || page.Products[1].BundleSeparatePriceCents != nil {
		t.Fatalf("collection products = %+v", page.Products)
	}
	assertBundleComparison(t, page.Products[0], 7548)

	for _, tc := range []struct{ name, update, reverse string }{
		{"hidden price", "UPDATE product SET is_price_hidden = true WHERE id = $1", "UPDATE product SET is_price_hidden = false WHERE id = $1"},
		{"archived product", "UPDATE product SET is_deleted = true WHERE id = $1", "UPDATE product SET is_deleted = false WHERE id = $1"},
		{"archived variant", "UPDATE product_variant SET is_deleted = true WHERE product_id = $1", "UPDATE product_variant SET is_deleted = false WHERE product_id = $1"},
		{"changed variant volume", "UPDATE product_variant SET volume = 75 WHERE product_id = $1", "UPDATE product_variant SET volume = 50 WHERE product_id = $1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			update(tc.update, betaProduct)
			defer update(tc.reverse, betaProduct)
			assertBundleHasNoComparison(t, handler, productPath)
		})
	}

	for _, items := range []string{gift, paid + `,{"name":"Ручная позиция","quantity":1,"isGift":false}`} {
		assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPut, adminPath, `{"items":[`+items+`]}`, moderator, "fixture-csrf"), http.StatusOK)
		assertBundleHasNoComparison(t, handler, productPath)
	}
}

func TestBundleConfigurationRejectsConcurrentCycle(t *testing.T) {
	pool := testCartDatabase(t)
	key := []byte("bundle-test-only")
	handler := newHandler(pool, nil, &accountAuth{db: pool, fullDB: pool, key: key}, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	var left, right int
	var writes sync.WaitGroup
	writes.Go(func() {
		left = bannerRawRequest(t, handler, http.MethodPut, adminBundlePath+"/"+alphaProduct,
			bundleItemPayload(betaVariant), moderator, "fixture-csrf").Code
	})
	writes.Go(func() {
		right = bannerRawRequest(t, handler, http.MethodPut, adminBundlePath+"/"+betaProduct,
			bundleItemPayload(alphaVariant), moderator, "fixture-csrf").Code
	})
	writes.Wait()
	if left == right || left+right != http.StatusOK+http.StatusBadRequest {
		t.Fatalf("concurrent composition updates = %d and %d", left, right)
	}
}

func bundleItemPayload(id string) string {
	return `{"items":[{"variantId":"` + id + `","quantity":1,"isGift":false}]}`
}

func assertBundleComparison(t *testing.T, entry bundleTestProduct, cents int64) {
	t.Helper()
	if entry.BundleSeparatePriceCents == nil || *entry.BundleSeparatePriceCents != cents {
		t.Fatalf("bundle comparison = %v, want %d", entry.BundleSeparatePriceCents, cents)
	}
}

func assertBundleHasNoComparison(t *testing.T, handler http.Handler, path string) {
	t.Helper()
	var entry map[string]json.RawMessage
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, path, "", nil, ""), &entry)
	if _, present := entry["bundleSeparatePriceCents"]; present {
		t.Fatalf("comparison should be omitted: %s", entry["bundleSeparatePriceCents"])
	}
	if entry["bundleItems"] == nil {
		t.Fatal("bundle composition was omitted")
	}
}

func TestBundleComponentCannotMoveToAnotherProduct(t *testing.T) {
	pool := testCartDatabase(t)
	key := []byte("bundle-test-only")
	handler := newHandler(pool, nil, &accountAuth{db: pool, fullDB: pool, key: key}, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	err := pgx.BeginTxFunc(t.Context(), pool, pgx.TxOptions{AccessMode: pgx.ReadWrite}, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `UPDATE product SET bundle_items = $2::jsonb WHERE id = $1`, alphaProduct,
			`[{"variantId":"`+betaVariant+`","name":"Бета","volume":50,"quantity":1,"isGift":false}]`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	variantPath := "/api/product_variant/" + betaVariant
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPatch, variantPath,
		`{"productId":"`+betaProduct+`"}`, moderator, "fixture-csrf"), http.StatusOK)
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPatch, variantPath,
		`{"productId":"`+alphaProduct+`"}`, moderator, "fixture-csrf"), http.StatusConflict)
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPatch, "/api/product_variant/"+alphaVariant,
		`{"productId":"`+gammaProduct+`"}`, moderator, "fixture-csrf"), http.StatusOK)
}
