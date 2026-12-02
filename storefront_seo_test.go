package main

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestStorefrontMetadataAndSitemap(t *testing.T) {
	pool := testCartDatabase(t, "migrations/0004_articles.sql", "migrations/0005_article_media.sql", "migrations/0006_product_collections.sql")
	catalogPriceFixtureWrite(t, pool, `UPDATE product SET
		full_title = 'Бета "Уход"', description = 'Сыворотка & крем </script><script>unexpected()</script>',
		image = '/images/8b13f482-2323-4ea6-9fed-f3c315b106ac.jpg' WHERE id = '`+betaProduct+`'`)
	catalogPriceFixtureWrite(t, pool, `INSERT INTO article (id,title,summary,body,published_at)
		VALUES ('00000000-0000-4000-8000-000000000311','Статья об уходе','Описание статьи','Текст',now()),
		       ('00000000-0000-4000-8000-000000000312','Черновик','Скрыто','Черновик статьи',NULL);
		INSERT INTO product_collection (slug,title,description,is_published,product_ids)
		VALUES ('skin-care','Подборка','Подборка ухода',true,ARRAY['`+betaProduct+`'::uuid]),
		       ('unpublished','Черновик подборки','Описание',false,ARRAY[]::uuid[])`)
	handler := newHandler(pool, nil, &accountAuth{db: pool, promotionDB: pool}, false)
	get := func(part, path string) string {
		t.Helper()
		query := url.Values{"part": {part}, "path": {path}}.Encode()
		response := newCartRequest(t, handler, http.MethodGet, "/api/storefront/seo?"+query, nil, nil)
		assertCartStatus(t, response, http.StatusOK)
		return response.Body.String()
	}

	path := "/product/" + betaProduct
	head := get("head", path+"/")
	for _, expected := range []string{
		`property="og:title"`, "Бета", `Сыворотка &amp; крем`,
		`rel="canonical" href="https://skviderm.by` + path + `"`,
		"https://skviderm.by/api/images/8b13f482-2323-4ea6-9fed-f3c315b106ac.jpg",
	} {
		if !strings.Contains(head, expected) {
			t.Fatalf("head omitted %q: %s", expected, head)
		}
	}
	_, structured, found := strings.Cut(head, `<script type="application/ld+json">`)
	var data struct {
		Type   string `json:"@type"`
		Offers struct {
			Price, PriceCurrency string
		}
	}
	if !found || json.Unmarshal([]byte(strings.SplitN(structured, "</script>", 2)[0]), &data) != nil ||
		data.Type != "Product" || data.Offers.Price != "37.74" || data.Offers.PriceCurrency != "BYN" {
		t.Fatalf("unexpected structured data: %s", structured)
	}
	body := get("body", path)
	if !strings.Contains(body, "<h1>Бета") || strings.Contains(body, "<script>unexpected") {
		t.Fatalf("product must be available as safely escaped initial HTML: %s", body)
	}
	catalogPriceFixtureWrite(t, pool, "UPDATE product SET is_price_hidden = true WHERE id = '"+betaProduct+"'")
	if head := get("head", path); strings.Contains(head, `"offers"`) {
		t.Fatalf("hidden amount leaked to structured data: %s", head)
	}

	for _, page := range []struct{ path, title string }{
		{"/articles/00000000-0000-4000-8000-000000000311", "Статья об уходе"},
		{"/collections/skin-care", "Подборка"},
		{"/brand/00000000-0000-4000-8000-000000000101", "Тёплый уход"},
		{"/category/00000000-0000-4000-8000-000000000201", "Очищение"},
	} {
		if head := get("head", page.path); !strings.Contains(head, page.title) || !strings.Contains(head, page.path) {
			t.Fatalf("wrong page metadata for %s: %s", page.path, head)
		}
	}
	private := []string{
		"/articles/00000000-0000-4000-8000-000000000312", "/collections/unpublished",
		"/product/" + archivedProduct, "/admin/order/00000000-0000-4000-8000-000000000113",
	}
	for _, path := range private {
		if head := get("head", path); !strings.Contains(head, "noindex") || strings.Contains(head, "og:url") {
			t.Fatalf("missing or private page should use noindex: %s, %s", path, head)
		}
	}

	response := newCartRequest(t, handler, http.MethodGet, "/api/storefront/sitemap.xml", nil, nil)
	assertCartStatus(t, response, http.StatusOK)
	if !strings.HasPrefix(response.Header().Get("Content-Type"), "application/xml") {
		t.Fatalf("sitemap Content-Type is %q", response.Header().Get("Content-Type"))
	}
	var sitemap struct {
		URLs []struct {
			Locations []string `xml:"loc"`
		} `xml:"url"`
	}
	if err := xml.Unmarshal(response.Body.Bytes(), &sitemap); err != nil {
		t.Fatal(err)
	}
	var links []string
	for _, entry := range sitemap.URLs {
		if len(entry.Locations) != 1 {
			t.Fatalf("entry must have one loc: %v", entry.Locations)
		}
		links = append(links, entry.Locations[0])
	}
	for _, path := range append([]string{path, "/products", "/collections/skin-care"}, private...) {
		want := path == "/products" || path == "/collections/skin-care" || path == "/product/"+betaProduct
		if slices.Contains(links, "https://skviderm.by"+path) != want {
			t.Errorf("unexpected sitemap visibility for %s", path)
		}
	}
}
