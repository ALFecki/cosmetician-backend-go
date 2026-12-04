package main

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

const collectionColumns = "id, slug, title, description, is_published, product_ids"
const collectionProductLimit = 50

var collectionSlugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

var errCollectionSlug = errors.New("Адрес существующей подборки изменить нельзя")
var errCollectionProduct = errors.New("Некоторые выбранные товары не найдены")
var errCollectionPublish = errors.New("Для публикации нужен хотя бы один товар из каталога")

type productCollection struct {
	ID          pgtype.UUID   `json:"id"`
	Slug        string        `json:"slug"`
	Title       string        `json:"title"`
	Description string        `json:"description"`
	IsPublished bool          `json:"isPublished"`
	ProductIDs  []pgtype.UUID `json:"productIds"`
}

func validCollectionSlug(slug string) bool {
	return len(slug) <= 80 && collectionSlugPattern.MatchString(slug)
}

func (auth *accountAuth) registerAdminCollections(mux *http.ServeMux) {
	const path = "/api/admin/collections"
	mux.HandleFunc("GET "+path, auth.requireModerator(auth.listCollections))
	mux.HandleFunc("POST "+path, auth.requireModerator(auth.saveCollection))
	mux.HandleFunc("PUT "+path+"/{id}", auth.requireModerator(auth.saveCollection))
}

func (auth *accountAuth) listCollections(w http.ResponseWriter, r *http.Request) {
	entries, err := queryStructs[productCollection](r.Context(), auth.db, "SELECT "+collectionColumns+" FROM product_collection ORDER BY title, id")
	if err != nil {
		writeCollectionError(w, err)
		return
	}
	writeJSON(w, paginated(entries, listFilter{}))
}

func publicCollection(db database) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		slug := r.PathValue("slug")
		if !validCollectionSlug(slug) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ctx := r.Context()
		var result struct {
			ID          pgtype.UUID `json:"id"`
			Slug        string      `json:"slug"`
			Title       string      `json:"title"`
			Description string      `json:"description"`
			Products    []product   `json:"products"`
		}
		var ids []pgtype.UUID
		err := db.QueryRow(ctx, `SELECT id, slug, title, description, product_ids FROM product_collection
			WHERE slug = $1 AND is_published`, slug).Scan(&result.ID, &result.Slug, &result.Title, &result.Description, &ids)
		if err != nil {
			writeCollectionError(w, err)
			return
		}
		rows, err := db.Query(ctx, productSelect+` WHERE p.id = ANY($1::uuid[]) AND p.is_deleted IS NOT TRUE
			ORDER BY array_position($1::uuid[], p.id)`, ids)
		if err != nil {
			writeCollectionError(w, err)
			return
		}
		result.Products, err = pgx.CollectRows(rows, scanProduct)
		if err == nil {
			err = loadProductRelations(ctx, db, result.Products)
		}
		if err == nil {
			err = loadListPromotions(ctx, db, result.Products)
		}
		if err != nil {
			writeCollectionError(w, err)
			return
		}
		if promotionPricingEnabled(ctx) {
			applyProductPromotionPrices(result.Products)
		}
		if err := loadBundleDetails(ctx, db, result.Products); err != nil {
			writeCollectionError(w, err)
			return
		}
		writeJSON(w, singleResponse{Status: "success", Data: result})
	}
}

func readCollection(w http.ResponseWriter, r *http.Request) (productCollection, bool) {
	var input struct {
		Slug        string   `json:"slug"`
		Title       string   `json:"title"`
		Description string   `json:"description"`
		IsPublished *bool    `json:"isPublished"`
		ProductIDs  []string `json:"productIds"`
	}
	if !readAccountInput(w, r, &input) {
		return productCollection{}, false
	}
	entry := productCollection{
		Slug: strings.TrimSpace(input.Slug), Title: strings.TrimSpace(input.Title), Description: strings.TrimSpace(input.Description),
	}
	switch {
	case !validCollectionSlug(entry.Slug):
		writeText(w, http.StatusBadRequest, "Укажите адрес до 80 символов из латинских букв, цифр и дефисов")
	case entry.Title == "" || utf8.RuneCountInString(entry.Title) > 160 || strings.ContainsRune(entry.Title, 0):
		writeText(w, http.StatusBadRequest, "Введите название до 160 символов")
	case utf8.RuneCountInString(entry.Description) > 600 || strings.ContainsRune(entry.Description, 0):
		writeText(w, http.StatusBadRequest, "Описание должно содержать не более 600 символов")
	case input.IsPublished == nil || input.ProductIDs == nil:
		writeText(w, http.StatusBadRequest, "Укажите список товаров и статус публикации")
	case len(input.ProductIDs) > collectionProductLimit:
		writeText(w, http.StatusBadRequest, "Выберите не больше 50 товаров")
	default:
		entry.IsPublished = *input.IsPublished
		entry.ProductIDs = make([]pgtype.UUID, 0, len(input.ProductIDs))
		selected := make(map[pgtype.UUID]bool, len(input.ProductIDs))
		for _, value := range input.ProductIDs {
			id, err := parseID(value)
			if err != nil || selected[id] {
				writeText(w, http.StatusBadRequest, "Выберите товары без повторов")
				return productCollection{}, false
			}
			entry.ProductIDs = append(entry.ProductIDs, id)
			selected[id] = true
		}
		return entry, true
	}
	return productCollection{}, false
}

func (auth *accountAuth) saveCollection(w http.ResponseWriter, r *http.Request) {
	entry, ok := readCollection(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodPut {
		entry.ID, ok = requestID(w, r)
		if !ok {
			return
		}
	}
	ctx := r.Context()
	err := pgx.BeginTxFunc(ctx, auth.fullDB, pgx.TxOptions{AccessMode: pgx.ReadWrite}, func(tx pgx.Tx) error {
		var savedIDs []pgtype.UUID
		if entry.ID.Valid {
			var slug string
			if err := tx.QueryRow(ctx, "SELECT slug, product_ids FROM product_collection WHERE id = $1 FOR UPDATE", entry.ID).Scan(&slug, &savedIDs); err != nil {
				return err
			}
			if slug != entry.Slug {
				return errCollectionSlug
			}
		}
		if entry.IsPublished || !slices.Equal(savedIDs, entry.ProductIDs) {
			var found, active int
			if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE is_deleted IS NOT TRUE)
				FROM product WHERE id = ANY($1::uuid[])`, entry.ProductIDs).Scan(&found, &active); err != nil {
				return err
			}
			if found != len(entry.ProductIDs) {
				return errCollectionProduct
			}
			if entry.IsPublished && active == 0 {
				return errCollectionPublish
			}
		}
		if !entry.ID.Valid {
			return tx.QueryRow(ctx, `INSERT INTO product_collection (slug, title, description, is_published, product_ids)
				VALUES ($1, $2, $3, $4, $5) RETURNING id`, entry.Slug, entry.Title, entry.Description, entry.IsPublished, entry.ProductIDs).Scan(&entry.ID)
		}
		_, err := tx.Exec(ctx, `UPDATE product_collection SET title = $1, description = $2, is_published = $3, product_ids = $4
			WHERE id = $5`, entry.Title, entry.Description, entry.IsPublished, entry.ProductIDs, entry.ID)
		return err
	})
	if err != nil {
		writeCollectionError(w, err)
		return
	}
	writeJSON(w, singleResponse{Status: "success", Data: entry})
}

func writeCollectionError(w http.ResponseWriter, err error) {
	var postgresError *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		w.WriteHeader(http.StatusNotFound)
	case errors.Is(err, errCollectionProduct), errors.Is(err, errCollectionPublish):
		writeText(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, errCollectionSlug):
		writeText(w, http.StatusConflict, err.Error())
	case errors.As(err, &postgresError) && postgresError.Code == "23505" && postgresError.ConstraintName == "product_collection_slug_key":
		writeText(w, http.StatusConflict, "Подборка с таким адресом уже существует")
	default:
		databaseFailure(w, "product collection", err)
	}
}
