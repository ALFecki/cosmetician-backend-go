package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const storefrontOrigin = "https://skviderm.by"
const storefrontDefaultImage = storefrontOrigin + "/assets/images/logo-og.png"

type storefrontMetadata struct {
	Name, Title, Description, Summary, URL, Image, ImageAlt, Kind, Robots string
	Price, Size, Composition, MethodOfUse                                 string
	Structured                                                            map[string]any
	Breadcrumbs, Categories, Products                                     []storefrontLink
	Bundles                                                               []productBundleLink
}

type storefrontLink struct {
	Path, Name string
}

var storefrontFragment = template.Must(template.New("storefront").Parse(`
{{define "head"}}<title>{{.Title}} — SkViDerm</title>
<meta name="robots" content="{{.Robots}}">
{{if .URL}}<meta name="description" content="{{.Description}}">
<link rel="canonical" href="{{.URL}}">
<meta property="og:locale" content="ru_BY">
<meta property="og:site_name" content="SkViDerm">
<meta property="og:type" content="{{.Kind}}">
<meta property="og:title" content="{{.Title}} — SkViDerm">
<meta property="og:description" content="{{.Description}}">
<meta property="og:url" content="{{.URL}}">
<meta property="og:image" content="{{.Image}}">
<meta property="og:image:alt" content="{{.ImageAlt}}">
<meta name="twitter:card" content="summary_large_image">
<meta name="twitter:title" content="{{.Title}} — SkViDerm">
<meta name="twitter:description" content="{{.Description}}">
<meta name="twitter:image" content="{{.Image}}">
<meta name="twitter:image:alt" content="{{.ImageAlt}}">
{{if .Structured}}<script type="application/ld+json">{{.Structured}}</script>{{end}}
<script type="application/ld+json">{{.BreadcrumbData}}</script>
{{end}}{{end}}
{{define "body"}}<main class="sf-container sf-page-header">
{{if .Breadcrumbs}}<nav aria-label="Навигационная цепочка"><ol class="breadcrumb">
{{range .Breadcrumbs}}<li class="breadcrumb-item"><a href="{{.Path}}">{{.Name}}</a></li>{{end}}
<li class="breadcrumb-item active" aria-current="page">{{.Name}}</li>
</ol></nav>{{else}}<a href="/products">Каталог SkViDerm</a>{{end}}
<h1>{{.Name}}</h1>
{{if and .Image (ne .Image "` + storefrontDefaultImage + `")}}{{if eq .Kind "product"}}<noscript>{{end}}<img src="{{.Image}}" alt="{{.ImageAlt}}" style="max-width:min(100%,360px);height:auto">{{if eq .Kind "product"}}</noscript>{{end}}{{end}}
{{if .Summary}}<p>{{.Summary}}</p>{{end}}
{{if or .Categories .Size}}<dl>
{{if .Categories}}<dt>Категории</dt>{{range .Categories}}<dd><a href="{{.Path}}">{{.Name}}</a></dd>{{end}}{{end}}
{{if .Size}}<dt>Объём</dt><dd>{{.Size}}</dd>{{end}}
</dl>{{end}}
{{if .Price}}<p>{{.Price}} BYN</p>{{end}}
{{if .Composition}}<h2>Состав</h2><p>{{.Composition}}</p>{{end}}
{{if .MethodOfUse}}<h2>Применение</h2><p>{{.MethodOfUse}}</p>{{end}}
{{if .Products}}<h2>Товары</h2><ul>{{range .Products}}<li><a href="{{.Path}}">{{.Name}}</a></li>{{end}}</ul>{{end}}
{{if .Bundles}}<h2>Входит в набор</h2><ul>{{range .Bundles}}<li><a href="/product/{{.ID}}">{{.Title}}</a></li>{{end}}</ul>{{end}}
</main>{{end}}`))

func registerStorefrontSEO(mux *http.ServeMux, db database) {
	mux.HandleFunc("GET /api/storefront/seo", storefrontMetadataHandler(db))
	mux.HandleFunc("GET /api/storefront/sitemap.xml", storefrontSitemap(db))
}

func storefrontMetadataHandler(db database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		part := r.URL.Query().Get("part")
		if part != "head" && part != "body" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		page, err := loadStorefrontMetadata(ctx, db, r.URL.Query().Get("path"), part == "head")
		if errors.Is(err, pgx.ErrNoRows) {
			page = storefrontMetadata{Name: "Страница недоступна", Title: "Страница недоступна", Robots: "noindex,follow"}
		} else if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var html bytes.Buffer
		if err := storefrontFragment.ExecuteTemplate(&html, part, page); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Robots-Tag", "noindex")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(html.Bytes())
	}
}

func loadStorefrontMetadata(ctx context.Context, db database, path string, head bool) (storefrontMetadata, error) {
	kind, key, found := strings.Cut(strings.TrimPrefix(strings.TrimSuffix(path, "/"), "/"), "/")
	if !found || len(key) > 80 {
		return storefrontMetadata{}, pgx.ErrNoRows
	}

	var page storefrontMetadata
	page.Kind = "website"
	var rawImage, productFilter string
	var productFilterKey any
	var err error
	if kind == "collections" {
		if !validCollectionSlug(key) {
			return page, pgx.ErrNoRows
		}
		err = db.QueryRow(ctx, `SELECT title, description, COALESCE((
			SELECT p.image FROM unnest(c.product_ids) WITH ORDINALITY AS item(id, position)
			JOIN product p ON p.id = item.id AND p.is_deleted IS NOT TRUE
			WHERE NULLIF(p.image, '') IS NOT NULL ORDER BY item.position LIMIT 1
		), '') FROM product_collection c WHERE c.slug = $1 AND c.is_published`, key).
			Scan(&page.Name, &page.Summary, &rawImage)
		productFilter = `JOIN product_collection c ON p.id = ANY(c.product_ids)
			WHERE c.slug = $1 AND c.is_published AND p.is_deleted IS NOT TRUE ORDER BY array_position(c.product_ids, p.id)`
		productFilterKey = key
	} else {
		id, parseErr := parseID(key)
		if parseErr != nil || !id.Valid {
			return page, pgx.ErrNoRows
		}
		key = id.String()
		productFilterKey = id
		switch kind {
		case "product":
			return storefrontProductMetadata(ctx, db, id, head)
		case "brand":
			err = db.QueryRow(ctx, `SELECT title, COALESCE(description, ''), COALESCE(image, '') FROM brand
				WHERE id = $1 AND is_deleted IS NOT TRUE AND id <> $2`, id, managedBundleBrandID).
				Scan(&page.Name, &page.Summary, &rawImage)
			productFilter = "WHERE p.brand_id = $1 AND p.is_deleted IS NOT TRUE ORDER BY p.title, p.id"
		case "category":
			err = db.QueryRow(ctx, "SELECT title, COALESCE(description, '') FROM category WHERE id = $1 AND is_deleted IS NOT TRUE", id).
				Scan(&page.Name, &page.Summary)
			productFilter = `WHERE p.is_deleted IS NOT TRUE AND EXISTS (
				SELECT 1 FROM product_category WHERE category_id = $1 AND product_id = p.id
			) ORDER BY p.title, p.id`
		case "articles":
			page.Kind = "article"
			err = db.QueryRow(ctx, `SELECT title, summary, COALESCE(cover_image->>'image', ''), COALESCE(cover_image->>'alt', '')
				FROM article WHERE id = $1 AND published_at IS NOT NULL`, id).
				Scan(&page.Name, &page.Summary, &rawImage, &page.ImageAlt)
		default:
			return page, pgx.ErrNoRows
		}
	}
	if err != nil {
		return page, err
	}
	page.Title = page.Name
	page.setPublicDetails("/"+kind+"/"+key, rawImage)
	if !head && productFilter != "" {
		page.Products, err = queryStructs[storefrontLink](ctx, db,
			"SELECT '/product/' || p.id, COALESCE(NULLIF(BTRIM(p.full_title), ''), p.title) FROM product p "+productFilter, productFilterKey)
	}
	return page, err
}

func storefrontProductMetadata(ctx context.Context, db database, id pgtype.UUID, head bool) (storefrontMetadata, error) {
	page := storefrontMetadata{Kind: "product"}
	var rawImage, shortName string
	var brand storefrontLink
	var isPriceHidden, isManagedBundle bool
	err := db.QueryRow(ctx, `SELECT BTRIM(p.title), COALESCE(NULLIF(BTRIM(p.full_title), ''), p.title), COALESCE(p.description, ''),
		COALESCE(p.image, ''), b.title, CASE WHEN b.is_deleted IS NOT TRUE THEN '/brand/' || b.id ELSE '' END,
		COALESCE(p.is_price_hidden, false), p.product_type_id = $2, COALESCE(p.composition, ''), COALESCE(p.method_of_use, '')
		FROM product p JOIN brand b ON b.id = p.brand_id WHERE p.id = $1 AND p.is_deleted IS NOT TRUE`,
		id, managedBundleTypeID).Scan(&shortName, &page.Name, &page.Summary, &rawImage, &brand.Name, &brand.Path,
		&isPriceHidden, &isManagedBundle, &page.Composition, &page.MethodOfUse)
	if err != nil {
		return page, err
	}
	page.Title = page.Name
	if model, name, ok := strings.Cut(page.Name, "/"); ok && strings.TrimSpace(model) != "" &&
		shortName != "" && strings.EqualFold(strings.TrimSpace(name), shortName) {
		page.Title = shortName + " · " + strings.TrimSpace(model)
	}
	if !isManagedBundle && brand.Name != "" && !strings.Contains(strings.ToLower(page.Title), strings.ToLower(brand.Name)) {
		page.Title += " · " + brand.Name
	}
	page.setPublicDetails("/product/"+id.String(), rawImage)
	if !isManagedBundle && brand.Path != "" {
		page.Breadcrumbs = append(page.Breadcrumbs, brand)
	}
	page.Categories, err = queryStructs[storefrontLink](ctx, db, `SELECT '/category/' || c.id, c.title FROM category c
		WHERE c.is_deleted IS NOT TRUE AND EXISTS (SELECT 1 FROM product_category WHERE product_id = $1 AND category_id = c.id)
		ORDER BY c.title, c.id`, id)
	if err != nil {
		return page, err
	}

	variants, err := queryStructs[struct {
		PriceCents int64
		Volume     float32
	}](ctx, db, "SELECT price_cents, volume FROM product_variant WHERE product_id = $1 AND is_deleted IS NOT TRUE LIMIT 2", id)
	if err != nil {
		return page, err
	}
	if len(variants) == 1 {
		variant := variants[0]
		if !isManagedBundle && variant.Volume > 0 && variant.Volume <= math.MaxFloat32 {
			page.Size = strconv.FormatFloat(float64(variant.Volume), 'f', -1, 32) + " мл"
		}
		if !isPriceHidden && promotionPricingEnabled(ctx) && variant.PriceCents > 0 {
			promos, err := productPromotions(ctx, db, id)
			if err != nil {
				return page, err
			}
			price := bestPromotionPrice(variant.PriceCents, id, promos).FinalCents
			if price > 0 {
				page.Price = fmt.Sprintf("%d.%02d", price/100, price%100)
			}
		}
	}
	if !head {
		page.Composition = strings.TrimSpace(page.Composition)
		page.MethodOfUse = strings.TrimSpace(page.MethodOfUse)
		page.Bundles, err = publishedProductBundles(ctx, db, id)
		return page, err
	}

	data := map[string]any{
		"@context": "https://schema.org", "@type": "Product", "name": page.Name, "url": page.URL,
	}
	if page.Summary != "" {
		data["description"] = page.Summary
	}
	if page.Image != storefrontDefaultImage {
		data["image"] = page.Image
	}
	if !isManagedBundle && brand.Name != "" {
		data["brand"] = map[string]string{"@type": "Brand", "name": brand.Name}
	}
	if len(page.Categories) > 0 {
		names := make([]string, 0, len(page.Categories))
		for _, category := range page.Categories {
			names = append(names, category.Name)
		}
		data["category"] = strings.Join(names, ", ")
	}
	if page.Size != "" {
		data["size"] = page.Size
	}
	if page.Price != "" && page.Image != storefrontDefaultImage {
		data["offers"] = map[string]string{
			"@type": "Offer", "url": page.URL, "price": page.Price, "priceCurrency": "BYN",
		}
	}
	page.Structured = data
	return page, nil
}

func (page *storefrontMetadata) setPublicDetails(path, rawImage string) {
	page.URL = storefrontOrigin + path
	page.Robots = "index,follow"
	section := storefrontLink{Path: "/products", Name: "Каталог"}
	if page.Kind == "article" {
		section = storefrontLink{Path: "/articles", Name: "Статьи"}
	}
	page.Breadcrumbs = []storefrontLink{{Path: "/", Name: "Главная"}, section}
	page.Image = storefrontImageURL(rawImage)
	if page.Image == storefrontDefaultImage {
		page.ImageAlt = "SkViDerm"
	} else if page.ImageAlt == "" {
		page.ImageAlt = page.Name
	}
	page.Summary = strings.Join(strings.Fields(page.Summary), " ")
	if page.Summary == "" {
		page.Description = page.Title + " — профессиональная косметика и уход за кожей в SkViDerm. Доставка по Беларуси."
	} else {
		page.Description = page.Summary
	}
	characters := []rune(page.Description)
	if len(characters) > 160 {
		description := string(characters[:159])
		if end := strings.LastIndexByte(description, ' '); end > 100 {
			description = description[:end]
		}
		page.Description = strings.TrimSpace(description) + "…"
	}
}

func (page storefrontMetadata) BreadcrumbData() map[string]any {
	items := make([]map[string]any, 0, len(page.Breadcrumbs)+1)
	for i, crumb := range page.Breadcrumbs {
		items = append(items, map[string]any{
			"@type": "ListItem", "position": i + 1, "name": crumb.Name, "item": storefrontOrigin + crumb.Path,
		})
	}
	items = append(items, map[string]any{
		"@type": "ListItem", "position": len(items) + 1, "name": page.Name, "item": page.URL,
	})
	return map[string]any{"@context": "https://schema.org", "@type": "BreadcrumbList", "itemListElement": items}
}

func storefrontImageURL(image string) string {
	address, err := url.Parse(strings.TrimSpace(image))
	if err != nil || address.Path == "" || address.User != nil {
		return storefrontDefaultImage
	}
	if address.Scheme == "https" && address.Hostname() != "" {
		address.Fragment = ""
		return address.String()
	}
	if address.Scheme != "" || address.Host != "" || strings.HasPrefix(address.Path, "//") {
		return storefrontDefaultImage
	}
	path := strings.TrimPrefix(address.EscapedPath(), "/")
	if path == "" {
		return storefrontDefaultImage
	}
	if strings.HasPrefix(path, "assets/") {
		return storefrontOrigin + "/" + path
	}
	return storefrontOrigin + "/api/" + path
}

func storefrontSitemap(db database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		paths, err := queryStructs[struct{ Path string }](ctx, db, `SELECT path FROM (
			VALUES ('/'),('/about'),('/products'),('/bundles'),('/delivery'),('/contacts'),('/policy')
		) AS pages(path)
		UNION SELECT '/articles' WHERE EXISTS (SELECT 1 FROM article WHERE published_at IS NOT NULL)
		UNION SELECT '/product/' || id FROM product WHERE is_deleted IS NOT TRUE
		UNION SELECT '/brand/' || id FROM brand WHERE is_deleted IS NOT TRUE AND id <> $1
		UNION SELECT '/category/' || id FROM category WHERE is_deleted IS NOT TRUE
		UNION SELECT '/articles/' || id FROM article WHERE published_at IS NOT NULL
		UNION SELECT '/collections/' || slug FROM product_collection WHERE is_published
		ORDER BY path`, managedBundleBrandID)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		type sitemapURL struct {
			Location string `xml:"loc"`
		}
		sitemap := struct {
			XMLName xml.Name     `xml:"urlset"`
			XMLNS   string       `xml:"xmlns,attr"`
			URLs    []sitemapURL `xml:"url"`
		}{XMLNS: "http://www.sitemaps.org/schemas/sitemap/0.9"}
		for _, path := range paths {
			sitemap.URLs = append(sitemap.URLs, sitemapURL{Location: storefrontOrigin + path.Path})
		}
		content, err := xml.Marshal(sitemap)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = w.Write(append([]byte(xml.Header), content...))
	}
}
