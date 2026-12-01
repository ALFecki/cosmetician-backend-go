package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const testCollections = "/api/collections/zimniy-uhod"
const testAdminCollections = "/api/admin/collections"

func TestProductCollectionsPublication(t *testing.T) {
	pool := testCartDatabase(t, "migrations/0006_product_collections.sql")
	key := []byte("collection-test-only")
	handler := newHandler(pool, nil, &accountAuth{db: pool, fullDB: pool, promotionDB: pool, key: key}, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	customer := profileCookie(t, key, testAccountID, false, false, false)
	productIDs := []string{
		"00000000-0000-4000-8000-000000000502",
		"00000000-0000-4000-8000-000000000504",
		"00000000-0000-4000-8000-000000000501",
	}
	var entry struct {
		ID, Slug, Title, Description string
		IsPublished                  bool
		ProductIDs                   []string
	}
	var page struct {
		Slug, Title, Description string
		Products                 []product
	}

	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodGet, testAdminCollections, "", customer, "fixture-csrf"), http.StatusUnauthorized)
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPost, testAdminCollections, "{}", moderator, ""), http.StatusUnauthorized)
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodGet, testCollections, "", nil, ""), http.StatusNotFound)
	draft := collectionPayload(t, "zimniy-uhod", "Зимний уход", false, productIDs)
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodPost, testAdminCollections, draft, moderator, "fixture-csrf"), &entry)
	if entry.ID == "" || entry.IsPublished || !slices.Equal(entry.ProductIDs, productIDs) {
		t.Fatalf("draft = %+v", entry)
	}
	adminPath := testAdminCollections + "/" + entry.ID
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPost, testAdminCollections, draft, moderator, "fixture-csrf"), http.StatusConflict)
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodGet, testCollections, "", nil, ""), http.StatusNotFound)

	var list struct {
		Data []struct{ ID string }
	}
	response := bannerRawRequest(t, handler, http.MethodGet, testAdminCollections, "", moderator, "fixture-csrf")
	assertCartStatus(t, response, http.StatusOK)
	if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil || len(list.Data) != 1 || list.Data[0].ID != entry.ID {
		t.Fatalf("admin collection list = %s", response.Body)
	}
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPut, adminPath,
		collectionPayload(t, "changed-link", "Зимний уход", true, productIDs), moderator, "fixture-csrf"), http.StatusConflict)
	published := collectionPayload(t, "zimniy-uhod", "Уход зимой", true, productIDs)
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodPut, adminPath, published, moderator, "fixture-csrf"), &entry)
	if !entry.IsPublished || entry.Title != "Уход зимой" || entry.Slug != "zimniy-uhod" {
		t.Fatalf("published collection = %+v", entry)
	}
	public := bannerRawRequest(t, handler, http.MethodGet, testCollections, "", nil, "")
	decodeCollection(t, public, &page)
	if public.Header().Get("Cache-Control") != "no-store" || page.Title != entry.Title || page.Description != entry.Description ||
		len(page.Products) != 2 || page.Products[0].ID.String() != productIDs[0] || page.Products[1].ID.String() != productIDs[2] {
		t.Fatalf("public view = %+v", page)
	}
	if variants := page.Products[0].Variants; len(variants) != 1 || variants[0].Price != 49.99 || variants[0].PromotionPrice == nil {
		t.Fatalf("collection does not use catalog pricing: %+v", variants)
	}
	updated := collectionPayload(t, "zimniy-uhod", "Уход зимой", true, []string{productIDs[2], productIDs[0]})
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodPut, adminPath, updated, moderator, "fixture-csrf"), &entry)
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, testCollections, "", nil, ""), &page)
	if len(page.Products) != 2 || page.Products[0].ID.String() != productIDs[2] || page.Products[1].ID.String() != productIDs[0] {
		t.Fatalf("updated public order = %+v", page.Products)
	}

	ctx := t.Context()
	if err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{AccessMode: pgx.ReadWrite}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE product SET is_deleted = true")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodGet, testCollections, "", nil, ""), &page)
	if page.Products == nil || len(page.Products) != 0 {
		t.Fatalf("archived public collection has products: %+v", page.Products)
	}

	decodeCollection(t, bannerRawRequest(t, handler, http.MethodPut, adminPath, draft, moderator, "fixture-csrf"), &entry)
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodGet, testCollections, "", nil, ""), http.StatusNotFound)
}

func TestProductCollectionsRejectInvalidInput(t *testing.T) {
	pool := testCartDatabase(t, "migrations/0006_product_collections.sql")
	key := []byte("collection-test-only")
	handler := newHandler(pool, nil, &accountAuth{db: pool, fullDB: pool, key: key}, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	productID := "00000000-0000-4000-8000-000000000501"
	for _, test := range []struct{ name, payload string }{
		{"empty title", collectionPayload(t, "ok", "  ", false, []string{})},
		{"long title", collectionPayload(t, "ok", strings.Repeat("а", 161), false, []string{})},
		{"unsafe slug", collectionPayload(t, "winter/look", "Подборка", false, []string{})},
		{"missing publication", `{"slug":"ok","title":"Title","description":"","productIds":[]}`},
		{"empty published", collectionPayload(t, "ok", "Подборка", true, []string{})},
		{"duplicates", collectionPayload(t, "ok", "Подборка", false, []string{productID, productID})},
		{"unknown product", collectionPayload(t, "ok", "Подборка", false, []string{uuid.NewString()})},
		{"archived only", collectionPayload(t, "ok", "Подборка", true, []string{"00000000-0000-4000-8000-000000000504"})},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPost, testAdminCollections, test.payload, moderator, "fixture-csrf"), http.StatusBadRequest)
		})
	}
}

func TestProductCollectionsCanHideAfterProductRemoval(t *testing.T) {
	pool := testCartDatabase(t, "migrations/0006_product_collections.sql")
	key := []byte("collection-test-only")
	handler := newHandler(pool, nil, &accountAuth{db: pool, fullDB: pool, key: key}, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	productID := "00000000-0000-4000-8000-000000000503"
	var entry struct{ ID string }
	published := collectionPayload(t, "zimniy-uhod", "Зимний уход", true, []string{productID})
	decodeCollection(t, bannerRawRequest(t, handler, http.MethodPost, testAdminCollections, published, moderator, "fixture-csrf"), &entry)
	ctx := t.Context()
	if err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{AccessMode: pgx.ReadWrite}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "DELETE FROM product WHERE id = $1", productID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	hidden := collectionPayload(t, "zimniy-uhod", "Зимний уход", false, []string{productID})
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPut, testAdminCollections+"/"+entry.ID, hidden, moderator, "fixture-csrf"), http.StatusOK)
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodGet, testCollections, "", nil, ""), http.StatusNotFound)
}

func collectionPayload(t *testing.T, slug, title string, published bool, ids []string) string {
	t.Helper()
	result, err := json.Marshal(map[string]any{
		"slug": slug, "title": title, "description": "Очищение и увлажнение", "isPublished": published, "productIds": ids,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(result)
}

func decodeCollection(t *testing.T, response *httptest.ResponseRecorder, data any) {
	t.Helper()
	assertCartStatus(t, response, http.StatusOK)
	if err := json.Unmarshal(response.Body.Bytes(), &struct{ Data any }{Data: data}); err != nil {
		t.Fatal(err)
	}
}
