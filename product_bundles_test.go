package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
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
	ProductID string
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

func TestAdminCreatesBundleDirectlyFromExistingVariants(t *testing.T) {
	pool := testCartDatabase(t, "testdata/checkout_confirmation_schema.sql")
	key := []byte("direct-bundle-test-only")
	auth := &accountAuth{db: pool, fullDB: pool, cartDB: pool, key: key, promotionDB: pool, confirmation: &checkoutConfirmation{guestEnabled: true}}
	handler := newHandler(pool, nil, auth, true)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	customer := profileCookie(t, key, testAccountID, false, false, false)
	const bundleID = "e80ace40-f56b-4038-9741-c10bc6592877"
	path := adminBundlePath + "/" + bundleID
	productPath := "/api/product/" + bundleID
	payload := `{"title":"  Утренний набор  ","priceCents":3000,"isActive":true,"items":[` +
		`{"variantId":"` + betaVariant + `","quantity":2,"isGift":false},{"name":"Пробник","quantity":1,"isGift":true}]}`
	save := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		return bannerRawRequest(t, handler, http.MethodPut, path, body, moderator, "fixture-csrf")
	}
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPut, path, payload, customer, "fixture-csrf"), http.StatusUnauthorized)
	assertCartStatus(t, save(adminBundlePath+"/"+betaProduct, payload), http.StatusBadRequest)
	bad := strings.Replace(payload, "3000", "0", 1)
	assertCartStatus(t, save(path, bad), http.StatusBadRequest)
	bad = strings.Replace(payload, `"quantity":2,"isGift":false`, `"quantity":2,"isGift":true`, 1)
	assertCartStatus(t, save(path, bad), http.StatusBadRequest)
	bad = strings.Replace(payload, betaVariant, "00000000-0000-4000-8000-000000000999", 1)
	assertCartStatus(t, save(path, bad), http.StatusBadRequest)
	assertCartStatus(t, newCartRequest(t, handler, http.MethodGet, productPath, nil, nil), http.StatusNotFound)

	var saved struct {
		ProductID, Title string
		PriceCents       int64
		IsActive         bool
		Items            []bundleTestItem
	}
	decodeCollection(t, save(path, payload), &saved)
	if saved.ProductID != bundleID || saved.Title != "Утренний набор" || saved.PriceCents != 3000 || !saved.IsActive ||
		len(saved.Items) != 2 || saved.Items[0].Name != "Бета" || saved.Items[0].Quantity != 2 || !saved.Items[1].IsGift {
		t.Fatalf("direct bundle = %+v", saved)
	}

	var first, second product
	decodeCollection(t, newCartRequest(t, handler, http.MethodGet, productPath, nil, nil), &first)
	if !first.IsManagedBundle || len(first.Variants) != 1 || first.Variants[0].Price != 30 ||
		first.Variants[0].CostPrice != 72.90 || len(first.BundleItems) != 2 {
		t.Fatalf("expected one purchasable bundle offer with saved composition: %+v", first)
	}
	if first.BundleSeparatePriceCents == nil || *first.BundleSeparatePriceCents != 7548 {
		t.Fatalf("separate prices must still be based on existing products: %v", first.BundleSeparatePriceCents)
	}
	for _, entry := range []struct{ path, id string }{
		{"/api/brand?includeDeleted=true", managedBundleBrandID},
		{"/api/product_type?includeDeleted=true", managedBundleTypeID},
	} {
		response := newCartRequest(t, handler, http.MethodGet, entry.path, nil, nil)
		assertCartStatus(t, response, http.StatusOK)
		if strings.Contains(response.Body.String(), entry.id) {
			t.Fatalf("internal catalog entry leaked from %s", entry.path)
		}
	}
	const cartPath = "/api/checkout/cart"
	cart := parseSavedQuote(t, newCartRequest(t, handler, http.MethodGet, cartPath, nil, customer))
	items := []cartItem{{VariantID: first.Variants[0].ID.Bytes, Quantity: 1}}
	saveCart := cartRequest{CartID: cart.Order.ID, ExpectedRevision: &cart.Order.CartRevision, Items: items}
	var quote cartQuote
	readOrderHistory(t, newCartRequest(t, handler, http.MethodPut, cartPath, saveCart, customer), &quote)
	phone := "+375290000001"
	checkout := checkoutRequest{
		CartID: quote.Order.ID, ExpectedRevision: &quote.Order.CartRevision, CheckoutKey: uuid.New(),
		Items: items, ExpectedTotalCents: &quote.TotalCents,
		Details: &checkoutDetails{Phone: &phone, FirstName: "Тест", SecondName: "Покупатель",
			DeliveryMethod: "pickup", PaymentMethod: "cash", OfferConsent: true},
	}
	var placed order
	readOrderHistory(t, newCartRequest(t, handler, http.MethodPost, "/api/checkout", checkout, customer), &placed)
	if len(placed.Products) != 1 || placed.Products[0].Variant.ID != first.Variants[0].ID ||
		len(placed.Products[0].BundleItems) != 2 || !placed.Products[0].BundleItems[1].IsGift {
		t.Fatalf("bundle was not saved as one order line with composition: %+v", placed.Products)
	}

	decodeCollection(t, save(path, payload), &saved)
	decodeCollection(t, newCartRequest(t, handler, http.MethodGet, productPath, nil, nil), &second)
	if len(second.Variants) != 1 || second.Variants[0].ID != first.Variants[0].ID {
		t.Fatalf("retry changed bundle offer: %+v", second.Variants)
	}
	edit := strings.Replace(strings.Replace(payload, "3000", "2800", 1), "Утренний набор", "Вечерний набор", 1)
	decodeCollection(t, save(path, edit), &saved)
	decodeCollection(t, newCartRequest(t, handler, http.MethodGet, productPath, nil, nil), &second)
	if len(second.Variants) != 1 || second.Variants[0].ID != first.Variants[0].ID || second.Variants[0].Price != 28 ||
		second.Title != "Вечерний набор" {
		t.Fatalf("editing changed checkout identity or did not save new price: %+v", second)
	}
	assertCartStatus(t, save(path, `{"items":[]}`), http.StatusBadRequest)
	variantPath := "/api/product_variant/" + first.Variants[0].ID.String()
	for _, request := range []struct{ method, path, body string }{
		{http.MethodPatch, productPath, `{"title":"В обход редактора"}`},
		{http.MethodPatch, variantPath, `{"productId":"` + betaProduct + `"}`},
		{http.MethodPatch, "/api/product_variant/" + betaVariant, `{"productId":"` + bundleID + `"}`},
		{http.MethodPost, "/api/product_variant", `{"productId":"` + bundleID + `","volume":100,"price":10,"costPrice":5}`},
		{http.MethodDelete, variantPath, ""},
		{http.MethodDelete, productPath, ""},
	} {
		assertCartStatus(t, bannerRawRequest(t, handler, request.method, request.path, request.body, moderator, "fixture-csrf"), http.StatusConflict)
	}
	var component product
	decodeCollection(t, newCartRequest(t, handler, http.MethodGet, "/api/product/"+betaProduct, nil, nil), &component)
	if component.IsManagedBundle || component.Title != "Бета" || len(component.BundleItems) != 0 ||
		len(component.Variants) != 1 || component.Variants[0].Price != 49.99 {
		t.Fatalf("a component was altered while creating a bundle: %+v", component)
	}

	catalogPriceFixtureWrite(t, pool, "DELETE FROM product_variant WHERE id = '"+betaVariant+"'")
	hide := strings.Replace(edit, `"isActive":true`, `"isActive":false`, 1)
	decodeCollection(t, save(path, hide), &saved)
	assertCartStatus(t, newCartRequest(t, handler, http.MethodGet, productPath, nil, nil), http.StatusNotFound)
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, path, "", moderator, "fixture-csrf"), &saved)
	if saved.IsActive || saved.PriceCents != 2800 || len(saved.Items) != 2 {
		t.Fatalf("hidden bundle must remain editable: %+v", saved)
	}
	assertCartStatus(t, newCartRequest(t, handler, http.MethodGet, variantPath, nil, nil), http.StatusNotFound)
	for _, listPath := range []string{
		"/api/product?includeDeleted=true",
		"/api/product_variant?includeDeleted=true&volume=0&price=28&productId=" + bundleID,
	} {
		response := newCartRequest(t, handler, http.MethodGet, listPath, nil, nil)
		assertCartStatus(t, response, http.StatusOK)
		if strings.Contains(response.Body.String(), bundleID) {
			t.Fatalf("hidden bundle leaked from %s", listPath)
		}
	}
	activeAgain := strings.Replace(edit, betaVariant, alphaVariant, 1)
	decodeCollection(t, save(path, activeAgain), &saved)
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodDelete, path, "", customer, "fixture-csrf"), http.StatusUnauthorized)
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodDelete, path, "", moderator, ""), http.StatusUnauthorized)
	for range 2 {
		assertCartStatus(t, bannerRawRequest(t, handler, http.MethodDelete, path, "", moderator, "fixture-csrf"), http.StatusNoContent)
	}
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodGet, path, "", moderator, "fixture-csrf"), http.StatusNotFound)
	assertCartStatus(t, save(path, activeAgain), http.StatusNotFound)
	assertCartStatus(t, newCartRequest(t, handler, http.MethodGet, productPath, nil, nil), http.StatusNotFound)
	assertCartStatus(t, newCartRequest(t, handler, http.MethodGet, variantPath, nil, nil), http.StatusNotFound)
	var bundles []adminBundle
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, adminBundlePath, "", moderator, "fixture-csrf"), &bundles)
	if len(bundles) != 0 {
		t.Fatalf("deleted bundle is still listed: %+v", bundles)
	}
	var history struct{ Data order }
	readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, "/api/order/"+placed.ID.String(), nil, customer), &history)
	if len(history.Data.Products) != 1 || history.Data.Products[0].Variant.ID != first.Variants[0].ID ||
		len(history.Data.Products[0].BundleItems) != 2 || history.Data.Products[0].BundleItems[0].Name != "Бета" ||
		history.Data.Products[0].BundleItems[0].Quantity != 2 || !history.Data.Products[0].BundleItems[1].IsGift {
		t.Fatalf("deleting a bundle changed the saved order composition: %+v", history.Data.Products)
	}
}

func TestBundleCoverAndPriceVisibility(t *testing.T) {
	pool := testCartDatabase(t)
	key := []byte("bundle-card-test-only")
	auth := &accountAuth{db: pool, fullDB: pool, key: key}
	handler := newHandler(pool, nil, auth, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	const bundleID = "7e9f6848-977e-47ce-91a6-f163fbebc1c4"
	const cover = "/images/7de9a4f6-fc9e-4e31-ba48-7e8f318cd1c3.webp"
	const items = `"items":[{"variantId":"` + betaVariant + `","quantity":1,"isGift":false}]`
	const details = `"title":"Набор","priceCents":3000,"isActive":true,`
	put := func(id, body string) *httptest.ResponseRecorder {
		t.Helper()
		return bannerRawRequest(t, handler, http.MethodPut, adminBundlePath+"/"+id, body, moderator, "fixture-csrf")
	}
	assertCard := func(id string, hidden bool) {
		t.Helper()
		var entry adminBundle
		decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, adminBundlePath+"/"+id, "", moderator, "fixture-csrf"), &entry)
		var storefront product
		decodeCollection(t, newCartRequest(t, handler, http.MethodGet, "/api/product/"+id, nil, nil), &storefront)
		if entry.Image == nil || *entry.Image != cover || entry.IsPriceHidden != hidden ||
			storefront.Image == nil || *storefront.Image != cover || storefront.IsPriceHidden != hidden {
			t.Fatalf("admin and storefront photo or price visibility do not match: %+v, %+v", entry, storefront)
		}
	}
	assertCartStatus(t, put(bundleID, "{"+details+`"image":"https://example.invalid/cover.jpg",`+items+"}"), http.StatusBadRequest)
	assertCartStatus(t, put(bundleID, "{"+details+`"image":"`+cover+`","isPriceHidden":true,`+items+"}"), http.StatusOK)
	assertCard(bundleID, true)
	assertCartStatus(t, put(bundleID, "{"+strings.Replace(details, "3000", "2900", 1)+items+"}"), http.StatusOK)
	assertCard(bundleID, true)
	assertCartStatus(t, put(bundleID, "{"+details+`"isPriceHidden":false,`+items+"}"), http.StatusOK)
	assertCard(bundleID, false)
	catalogPriceFixtureWrite(t, pool, "UPDATE product_variant SET volume = 75 WHERE id = '"+betaVariant+"'")
	var refreshed adminBundle
	decodeCollection(t, put(bundleID, "{"+items+"}"), &refreshed)
	if len(refreshed.Items) != 1 || refreshed.Items[0].Volume == nil || *refreshed.Items[0].Volume != 75 {
		t.Fatalf("normal composition edits must refresh saved component metadata: %+v", refreshed.Items)
	}
	assertCard(bundleID, false)
	assertCartStatus(t, put(alphaProduct, "{"+`"image":"`+cover+`","isPriceHidden":true,`+items+"}"), http.StatusOK)
	assertCard(alphaProduct, true)

	var before, after product
	productPath := "/api/product/" + alphaProduct
	decodeCollection(t, newCartRequest(t, handler, http.MethodGet, productPath, nil, nil), &before)
	legacyPath := adminBundlePath + "/" + alphaProduct
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodDelete, legacyPath, "", moderator, "fixture-csrf"), http.StatusNoContent)
	decodeCollection(t, newCartRequest(t, handler, http.MethodGet, productPath, nil, nil), &after)
	if len(after.BundleItems) != 0 || after.Title != before.Title || after.Image == nil || *after.Image != cover ||
		!after.IsPriceHidden || len(after.Variants) != len(before.Variants) || len(before.Variants) == 0 {
		t.Fatalf("deleting legacy composition changed its regular product: before=%+v after=%+v", before, after)
	}
	for i, variant := range after.Variants {
		if variant.ID != before.Variants[i].ID || variant.Price != before.Variants[i].Price || variant.CostPrice != before.Variants[i].CostPrice {
			t.Fatalf("deleting legacy composition changed its prices: before=%+v after=%+v", before.Variants[i], variant)
		}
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
	if len(entry.BundleItems) != 2 || entry.BundleItems[0].ProductID != betaProduct ||
		entry.BundleItems[1].ProductID != alphaProduct || entry.BundleItems[1].VariantID != alphaVariant || !entry.BundleItems[1].IsGift {
		t.Fatalf("public bundle items = %+v", entry.BundleItems)
	}
	assertBundleHasNoComparison(t, legacy, productPath)
	decodeCollection(t, bannerRawRequest(t, legacy, http.MethodGet, productPath, "", nil, ""), &entry)
	if len(entry.BundleItems) != 2 || entry.BundleItems[0].ProductID != betaProduct || entry.BundleItems[1].ProductID != alphaProduct {
		t.Fatalf("links must not depend on promotion pricing: %+v", entry.BundleItems)
	}
	t.Run("hidden component price still compares", func(t *testing.T) {
		update("UPDATE product SET is_price_hidden = true WHERE id = $1", betaProduct)
		defer update("UPDATE product SET is_price_hidden = false WHERE id = $1", betaProduct)
		var result bundleTestProduct
		decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, productPath, "", nil, ""), &result)
		assertBundleComparison(t, result, 7548)
		if result.BundleItems[0].ProductID != betaProduct {
			t.Fatalf("missing link for component with hidden price: %+v", result.BundleItems)
		}
	})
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
