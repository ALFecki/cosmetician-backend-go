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
	const summary = "Сыворотка & крем </script><script>unexpected()</script>. Описание средства для ежедневного домашнего ухода за кожей. Дополнительная информация о назначении и особенностях средства приведена в карточке товара."
	const brandPath = "/brand/00000000-0000-4000-8000-000000000102"
	const categoryPath = "/category/00000000-0000-4000-8000-000000000202"
	catalogPriceFixtureWrite(t, pool, `UPDATE product SET
		title = 'Ежедневный крем', full_title = 'Beta Cream/Ежедневный крем', description = '`+summary+`',
		composition = 'Масло ши', method_of_use = 'Нанести утром',
		image = '/images/8b13f482-2323-4ea6-9fed-f3c315b106ac.jpg' WHERE id = '`+betaProduct+`'`)
	catalogPriceFixtureWrite(t, pool, `UPDATE product SET brand_id = '00000000-0000-4000-8000-000000000102' WHERE id = '`+archivedProduct+`';
		INSERT INTO product_category (id,product_id,category_id)
		VALUES ('00000000-0000-4000-8000-000000000824','`+archivedProduct+`','00000000-0000-4000-8000-000000000202')`)
	catalogPriceFixtureWrite(t, pool, `INSERT INTO article (id,title,summary,body,published_at)
		VALUES ('00000000-0000-4000-8000-000000000311','Статья об уходе','Описание статьи','Текст',now()),
		       ('00000000-0000-4000-8000-000000000312','Черновик','Скрыто','Черновик статьи',NULL);
		INSERT INTO product_collection (slug,title,description,is_published,product_ids)
		VALUES ('skin-care','Подборка','Подборка ухода',true,ARRAY['`+betaProduct+`'::uuid,'`+archivedProduct+`'::uuid]),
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
		`property="og:title"`, `<title>Ежедневный крем · Beta Cream · Зимний уход — SkViDerm</title>`, `Сыворотка &amp; крем`,
		`rel="canonical" href="https://skviderm.by` + path + `"`,
		"https://skviderm.by/api/images/8b13f482-2323-4ea6-9fed-f3c315b106ac.jpg",
	} {
		if !strings.Contains(head, expected) {
			t.Fatalf("head omitted %q: %s", expected, head)
		}
	}
	structured := strings.Split(head, `<script type="application/ld+json">`)
	if len(structured) != 3 {
		t.Fatalf("expected product and breadcrumb structured data: %s", head)
	}
	var data struct {
		Type                        string `json:"@type"`
		Description, Category, Size string
		Offers                      struct {
			Price, PriceCurrency string
		}
	}
	if json.Unmarshal([]byte(strings.SplitN(structured[1], "</script>", 2)[0]), &data) != nil ||
		data.Type != "Product" || data.Description != summary || data.Category != "Увлажнение" || data.Size != "50 мл" ||
		data.Offers.Price != "37.74" || data.Offers.PriceCurrency != "BYN" {
		t.Fatalf("unexpected product structured data: %s", structured[1])
	}
	var breadcrumbs struct {
		Type            string `json:"@type"`
		ItemListElement []struct {
			Name, Item string
			Position   int
		}
	}
	if json.Unmarshal([]byte(strings.SplitN(structured[2], "</script>", 2)[0]), &breadcrumbs) != nil ||
		breadcrumbs.Type != "BreadcrumbList" || len(breadcrumbs.ItemListElement) != 4 ||
		breadcrumbs.ItemListElement[2].Item != "https://skviderm.by"+brandPath ||
		breadcrumbs.ItemListElement[3].Item != "https://skviderm.by"+path || breadcrumbs.ItemListElement[3].Position != 4 {
		t.Fatalf("unexpected breadcrumb structured data: %s", structured[2])
	}
	body := get("body", path)
	if strings.Contains(body, "<script>unexpected") {
		t.Fatalf("initial product HTML did not escape the description: %s", body)
	}
	for _, expected := range []string{
		"<h1>Beta Cream/Ежедневный крем</h1>", "Масло ши", "Нанести утром", "50 мл",
		`href="` + brandPath + `"`, `href="` + categoryPath + `"`,
	} {
		if !strings.Contains(body, expected) {
			t.Fatalf("product initial HTML missing %q: %s", expected, body)
		}
	}
	for _, listing := range []string{brandPath, categoryPath, "/collections/skin-care"} {
		if html := get("body", listing); !strings.Contains(html, `href="`+path+`"`) || strings.Contains(html, archivedProduct) {
			t.Errorf("%s should link to the public product only: %s", listing, html)
		}
	}
	catalogPriceFixtureWrite(t, pool, "UPDATE product SET is_price_hidden = true WHERE id = '"+betaProduct+"'")
	if head := get("head", path); strings.Contains(head, `"offers"`) {
		t.Fatalf("hidden amount leaked to structured data: %s", head)
	}
	if body := get("body", path); strings.Contains(body, "37.74 BYN") || !strings.Contains(body, "50 мл") {
		t.Fatalf("initial HTML should hide the price but show the size: %s", body)
	}
	catalogPriceFixtureWrite(t, pool, "UPDATE product SET is_price_hidden = false WHERE id = '"+alphaProduct+"'")
	if head := get("head", "/product/"+alphaProduct); strings.Contains(head, `"size"`) || strings.Contains(head, `"offers"`) {
		t.Fatalf("product with multiple volumes has single-variant metadata: %s", head)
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
