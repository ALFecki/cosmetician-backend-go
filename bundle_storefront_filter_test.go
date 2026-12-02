package main

import (
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestBundleFilterParsesBoolean(t *testing.T) {
	for _, value := range []string{"true", "false"} {
		_, args, err := productListSQL(url.Values{"hasBundle": {value}}, listFilter{})
		if err != nil || len(args) != 1 || args[0] != (value == "true") {
			t.Errorf("hasBundle=%s returned args %v, error %v", value, args, err)
		}
	}
	if _, _, err := productListSQL(url.Values{"hasBundle": {"invalid"}}, listFilter{}); err == nil {
		t.Error("invalid hasBundle value was accepted")
	}
}

func TestPublicProductListBundleFilter(t *testing.T) {
	pool := testCartDatabase(t)
	err := pgx.BeginTxFunc(t.Context(), pool, pgx.TxOptions{AccessMode: pgx.ReadWrite}, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `UPDATE product SET bundle_items = '[{"name":"Пробник","quantity":1,"isGift":true}]'::jsonb
			WHERE id IN ($1, $2)`, alphaProduct, archivedProduct)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := newHandler(pool, nil, nil, false)
	for _, tc := range []struct {
		query string
		ids   []string
	}{
		{"hasBundle=true", []string{alphaProduct}},
		{"hasBundle=false", []string{betaProduct, gammaProduct}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			response := newCartRequest(t, handler, http.MethodGet, "/api/product?sort=title&"+tc.query, nil, nil)
			var page struct{ Data []struct{ ID string } }
			decodeCollection(t, response, &page.Data)
			var ids []string
			for _, entry := range page.Data {
				ids = append(ids, entry.ID)
			}
			if !slices.Equal(ids, tc.ids) {
				t.Fatalf("products = %v, want %v", ids, tc.ids)
			}
		})
	}
	for _, query := range []string{"hasBundle=invalid", "hasBundle=true&hasBundle=false"} {
		response := newCartRequest(t, handler, http.MethodGet, "/api/product?"+query, nil, nil)
		assertCartStatus(t, response, http.StatusBadRequest)
	}
}

func TestPublicProductDetailListsPublishedBundles(t *testing.T) {
	pool := testCartDatabase(t)
	catalogPriceFixtureWrite(t, pool, `UPDATE product SET bundle_items = '[{"variantId":"`+betaVariant+`","name":"Бета","volume":50,"quantity":1,"isGift":false}]'::jsonb
		WHERE id IN ('`+alphaProduct+`', '`+archivedProduct+`')`)
	handler := newHandler(pool, nil, nil, false)

	var entry struct {
		Bundles []struct{ ID, Title string }
	}
	path := "/api/product/" + betaProduct
	decodeCollection(t, newCartRequest(t, handler, http.MethodGet, path, nil, nil), &entry)
	if len(entry.Bundles) != 1 || entry.Bundles[0].ID != alphaProduct || entry.Bundles[0].Title != "Альфа" {
		t.Fatalf("unexpected bundle links: %+v", entry.Bundles)
	}

	catalogPriceFixtureWrite(t, pool, "UPDATE product_variant SET is_deleted = true WHERE id = '"+betaVariant+"'")
	entry.Bundles = nil
	decodeCollection(t, newCartRequest(t, handler, http.MethodGet, path, nil, nil), &entry)
	if len(entry.Bundles) != 0 {
		t.Fatalf("bundle links remain for archived variant: %+v", entry.Bundles)
	}
}
