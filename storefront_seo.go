package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const storefrontOrigin = "https://skviderm.by"
const storefrontDefaultImage = storefrontOrigin + "/assets/images/logo-og.png"

type storefrontMetadata struct {
	Name, Title, Description, Summary, URL, Image, ImageAlt, Kind, Robots string
	Price                                                                 string
	Structured                                                            template.JS
	Bundles                                                               []productBundleLink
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
{{end}}{{if .Structured}}<script type="application/ld+json">{{.Structured}}</script>{{end}}{{end}}
{{define "body"}}<main class="sf-container sf-page-header">
<a href="/products">Каталог SkViDerm</a>
<h1>{{.Name}}</h1>
{{if and .Image (ne .Image "` + storefrontDefaultImage + `")}}<img src="{{.Image}}" alt="{{.ImageAlt}}" style="max-width:min(100%,360px);height:auto">{{end}}
{{if .Summary}}<p>{{.Summary}}</p>{{end}}
{{if .Price}}<p>{{.Price}} BYN</p>{{end}}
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
	var rawImage string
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
	} else {
		id, parseErr := parseID(key)
		if parseErr != nil || !id.Valid {
			return page, pgx.ErrNoRows
		}
		key = id.String()
		switch kind {
		case "product":
			return storefrontProductMetadata(ctx, db, id, head)
		case "brand":
			err = db.QueryRow(ctx, `SELECT title, COALESCE(description, ''), COALESCE(image, '') FROM brand
				WHERE id = $1 AND is_deleted IS NOT TRUE AND id <> $2`, id, managedBundleBrandID).
				Scan(&page.Name, &page.Summary, &rawImage)
		case "category":
			err = db.QueryRow(ctx, "SELECT title, COALESCE(description, '') FROM category WHERE id = $1 AND is_deleted IS NOT TRUE", id).
				Scan(&page.Name, &page.Summary)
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
	return page, nil
}

func storefrontProductMetadata(ctx context.Context, db database, id pgtype.UUID, head bool) (storefrontMetadata, error) {
	page := storefrontMetadata{Kind: "product"}
	var rawImage, brandName string
	var isPriceHidden bool
	err := db.QueryRow(ctx, `SELECT COALESCE(NULLIF(BTRIM(p.full_title), ''), p.title), COALESCE(p.description, ''),
		COALESCE(p.image, ''), CASE WHEN p.product_type_id = $2 THEN '' ELSE b.title END, COALESCE(p.is_price_hidden, false)
		FROM product p JOIN brand b ON b.id = p.brand_id WHERE p.id = $1 AND p.is_deleted IS NOT TRUE`,
		id, managedBundleTypeID).Scan(&page.Name, &page.Summary, &rawImage, &brandName, &isPriceHidden)
	if err != nil {
		return page, err
	}
	page.Title = page.Name
	if brandName != "" && !strings.Contains(strings.ToLower(page.Title), strings.ToLower(brandName)) {
		page.Title += " · " + brandName
	}
	page.setPublicDetails("/product/"+id.String(), rawImage)

	if !isPriceHidden && promotionPricingEnabled(ctx) {
		var variants []struct{ PriceCents int64 }
		variants, err = queryStructs[struct{ PriceCents int64 }](ctx, db,
			"SELECT price_cents FROM product_variant WHERE product_id = $1 AND is_deleted IS NOT TRUE LIMIT 2", id)
		if err != nil {
			return page, err
		}
		if len(variants) == 1 && variants[0].PriceCents > 0 {
			promos, err := productPromotions(ctx, db, id)
			if err != nil {
				return page, err
			}
			price := bestPromotionPrice(variants[0].PriceCents, id, promos).FinalCents
			if price > 0 {
				page.Price = fmt.Sprintf("%d.%02d", price/100, price%100)
			}
		}
	}
	if !head {
		page.Bundles, err = publishedProductBundles(ctx, db, id)
		return page, err
	}

	data := map[string]any{
		"@context": "https://schema.org", "@type": "Product", "name": page.Name, "url": page.URL, "description": page.Description,
	}
	if page.Image != storefrontDefaultImage {
		data["image"] = page.Image
	}
	if brandName != "" {
		data["brand"] = map[string]string{"@type": "Brand", "name": brandName}
	}
	if page.Price != "" && page.Image != storefrontDefaultImage {
		data["offers"] = map[string]string{
			"@type": "Offer", "url": page.URL, "price": page.Price, "priceCurrency": "BYN",
		}
	}
	payload, err := json.Marshal(data)
	// Marshal escapes HTML-sensitive characters before the JSON enters a script element.
	page.Structured = template.JS(payload)
	return page, err
}

func (page *storefrontMetadata) setPublicDetails(path, rawImage string) {
	page.URL = storefrontOrigin + path
	page.Robots = "index,follow"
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
