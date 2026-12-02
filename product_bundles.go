package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type bundleItem struct {
	ProductID string   `json:"productId,omitempty"`
	VariantID string   `json:"variantId,omitempty"`
	Name      string   `json:"name"`
	Volume    *float32 `json:"volume,omitempty"`
	Quantity  int      `json:"quantity"`
	IsGift    bool     `json:"isGift"`
}

type adminBundle struct {
	ProductID     pgtype.UUID  `json:"productId"`
	Title         string       `json:"title"`
	Items         []bundleItem `json:"items"`
	IsDeleted     bool         `json:"-"`
	IsActive      *bool        `json:"isActive,omitempty"`
	PriceCents    *int64       `json:"priceCents,omitempty"`
	Image         *string      `json:"image,omitempty"`
	IsPriceHidden bool         `json:"isPriceHidden"`
}

func (bundle adminBundle) isRemoved() bool {
	return bundle.IsActive != nil && bundle.IsDeleted && len(bundle.Items) == 0
}

type bundleComponent struct {
	ID         pgtype.UUID
	ProductID  pgtype.UUID
	Title      string
	Volume     float32
	PriceCents int64
	IsDeleted  bool
	IsBundle   bool
	CostCents  int64
	Image      *string
}

type pricedBundleComponent struct {
	ProductID  string
	Volume     float32
	FinalCents int64
}

const adminBundleSelect = `SELECT p.id, p.title, p.bundle_items, p.is_deleted IS TRUE,
	CASE WHEN p.product_type_id = '` + managedBundleTypeID + `' THEN p.is_deleted IS NOT TRUE END,
	CASE WHEN p.product_type_id = '` + managedBundleTypeID + `' THEN (
		SELECT v.price_cents FROM product_variant v WHERE v.product_id = p.id AND v.is_default
		ORDER BY v.id LIMIT 1
	) END, p.image, COALESCE(p.is_price_hidden, false) FROM product p`

const bundleComponentSelect = `SELECT v.id, v.product_id, p.title, v.volume, v.price_cents,
    p.is_deleted IS TRUE OR v.is_deleted IS TRUE, p.bundle_items <> '[]'::jsonb,
    v.cost_price_cents, p.image
    FROM product_variant v JOIN product p ON p.id = v.product_id WHERE v.id = ANY($1)`

type invalidBundle string

func (err invalidBundle) Error() string { return string(err) }

func (auth *accountAuth) registerAdminBundles(mux *http.ServeMux) {
	const path = "/api/admin/bundles"
	mux.HandleFunc("GET "+path, auth.requireModerator(auth.listBundles))
	mux.HandleFunc("GET "+path+"/{id}", auth.requireModerator(auth.getBundle))
	mux.HandleFunc("PUT "+path+"/{id}", auth.requireModerator(auth.saveBundle))
	mux.HandleFunc("DELETE "+path+"/{id}", auth.requireModerator(auth.deleteBundle))
}

func (auth *accountAuth) listBundles(w http.ResponseWriter, r *http.Request) {
	entries, err := queryStructs[adminBundle](r.Context(), auth.db, adminBundleSelect+
		" WHERE p.bundle_items <> '[]'::jsonb ORDER BY p.title, p.id")
	if err != nil {
		writeBundleError(w, err)
		return
	}
	writeJSON(w, paginated(entries, listFilter{}))
}

func (auth *accountAuth) getBundle(w http.ResponseWriter, r *http.Request) {
	id, ok := requestID(w, r)
	if !ok {
		return
	}
	entry, err := readAdminBundle(r.Context(), auth.db, id, false)
	if err == nil && entry.isRemoved() {
		err = pgx.ErrNoRows
	}
	if err != nil {
		writeBundleError(w, err)
		return
	}
	writeJSON(w, singleResponse{Status: "success", Data: entry})
}

func readAdminBundle(ctx context.Context, db database, id pgtype.UUID, lock bool) (adminBundle, error) {
	query := adminBundleSelect + " WHERE p.id = $1"
	if lock {
		query += " FOR UPDATE OF p"
	}
	rows, err := db.Query(ctx, query, id)
	if err != nil {
		return adminBundle{}, err
	}
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[adminBundle])
}

type bundleInput struct {
	Title         *string `json:"title"`
	PriceCents    *int64  `json:"priceCents"`
	IsActive      *bool   `json:"isActive"`
	Image         *string `json:"image"`
	IsPriceHidden *bool   `json:"isPriceHidden"`
	Items         []struct {
		VariantID *string `json:"variantId"`
		Name      string  `json:"name"`
		Quantity  int     `json:"quantity"`
		IsGift    *bool   `json:"isGift"`
	} `json:"items"`
}

func parseBundleItems(input bundleInput) ([]bundleItem, []pgtype.UUID, error) {
	if input.Items == nil || len(input.Items) > 30 {
		return nil, nil, invalidBundle("Укажите список из не более 30 позиций")
	}
	items := make([]bundleItem, 0, len(input.Items))
	ids := make([]pgtype.UUID, 0, len(input.Items))
	for _, row := range input.Items {
		if row.Quantity < 1 || row.Quantity > 99 || row.IsGift == nil {
			return nil, nil, invalidBundle("Для каждой позиции укажите количество от 1 до 99 и является ли она подарком")
		}
		item := bundleItem{Quantity: row.Quantity, IsGift: *row.IsGift}
		if row.VariantID == nil {
			item.Name = strings.TrimSpace(row.Name)
			if item.Name == "" || utf8.RuneCountInString(item.Name) > 160 || strings.ContainsRune(item.Name, 0) {
				return nil, nil, invalidBundle("Введите название позиции до 160 символов")
			}
		} else {
			id, err := parseID(*row.VariantID)
			if err != nil || !id.Valid {
				return nil, nil, invalidBundle("Выберите вариант товара из каталога")
			}
			ids = append(ids, id)
			item.VariantID = id.String()
		}
		items = append(items, item)
	}
	return items, ids, nil
}

func (auth *accountAuth) saveBundle(w http.ResponseWriter, r *http.Request) {
	id, ok := requestID(w, r)
	if !ok {
		return
	}
	var input bundleInput
	if !readAccountInput(w, r, &input) {
		return
	}
	if input.Image != nil && !validUploadedImagePath(*input.Image) {
		writeBundleError(w, invalidBundle("Выберите загруженное изображение набора"))
		return
	}
	items, ids, err := parseBundleItems(input)
	if err != nil {
		writeBundleError(w, err)
		return
	}
	hasDetails := input.Title != nil || input.PriceCents != nil || input.IsActive != nil
	if hasDetails {
		if err := validateBundleDetails(&input); err != nil {
			writeBundleError(w, err)
			return
		}
	}
	ctx := r.Context()
	var entry adminBundle
	err = pgx.BeginTxFunc(ctx, auth.fullDB, pgx.TxOptions{AccessMode: pgx.ReadWrite, IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		current, err := lockAdminBundle(ctx, tx, id)
		create := errors.Is(err, pgx.ErrNoRows) && hasDetails
		if err != nil && !create {
			return err
		}
		if current.isRemoved() {
			return pgx.ErrNoRows
		}
		if create || current.IsActive != nil {
			if !hasDetails {
				input.Title, input.PriceCents, input.IsActive = &current.Title, current.PriceCents, current.IsActive
			}
			if err := saveManagedBundle(ctx, tx, id, input, items, ids, current, create); err != nil {
				return err
			}
			entry, err = readAdminBundle(ctx, tx, id, false)
			return err
		}
		if hasDetails {
			return invalidBundle("Эта карточка уже используется отдельным товаром. Создайте новый набор.")
		}
		entry = current
		if len(entry.Items) == 0 && len(items) == 0 && (input.Image != nil || input.IsPriceHidden != nil) {
			return invalidBundle("Добавьте состав набора перед изменением его карточки")
		}
		if len(items) > 0 {
			if entry.IsDeleted && len(entry.Items) == 0 {
				return invalidBundle("Нельзя создать набор из архивного товара")
			}
			var referenced bool
			err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM product_variant v JOIN product p
				ON p.bundle_items @> jsonb_build_array(jsonb_build_object('variantId', v.id)) WHERE v.product_id = $1)`, id).
				Scan(&referenced)
			if err != nil {
				return err
			}
			if referenced {
				return invalidBundle("Этот товар уже входит в состав другого набора")
			}
		}
		if len(ids) > 0 {
			components, err := queryStructs[bundleComponent](ctx, tx, bundleComponentSelect, ids)
			if err != nil {
				return err
			}
			if err := nameBundleItems(id, items, entry.Items, components); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE product SET bundle_items = $2, image = COALESCE($3, image),
			is_price_hidden = COALESCE($4, is_price_hidden) WHERE id = $1`, id, items, input.Image, input.IsPriceHidden)
		if err != nil {
			return err
		}
		entry, err = readAdminBundle(ctx, tx, id, false)
		return err
	})
	if err != nil {
		writeBundleError(w, err)
		return
	}
	writeJSON(w, singleResponse{Status: "success", Data: entry})
}

func (auth *accountAuth) deleteBundle(w http.ResponseWriter, r *http.Request) {
	id, ok := requestID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	err := pgx.BeginTxFunc(ctx, auth.fullDB, pgx.TxOptions{AccessMode: pgx.ReadWrite, IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		current, err := lockAdminBundle(ctx, tx, id)
		if err != nil || len(current.Items) == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE product SET bundle_items = '[]'::jsonb,
			is_deleted = CASE WHEN $2 THEN true ELSE is_deleted END WHERE id = $1`, id, current.IsActive != nil)
		return err
	})
	if err != nil {
		writeBundleError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func lockAdminBundle(ctx context.Context, tx pgx.Tx, id pgtype.UUID) (adminBundle, error) {
	if err := lockBundleConfiguration(ctx, tx); err != nil {
		return adminBundle{}, err
	}
	// Checkout locks the offer variant before the product.
	if _, err := tx.Exec(ctx, "SELECT id FROM product_variant WHERE id = $1 AND product_id = $2 FOR UPDATE", managedBundleVariantID(id), id); err != nil {
		return adminBundle{}, err
	}
	return readAdminBundle(ctx, tx, id, true)
}

func lockBundleConfiguration(ctx context.Context, tx pgx.Tx) error {
	// Outgoing and incoming bundle references must both be checked before either can change.
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('skviderm:bundle-composition', 0))")
	return err
}

func checkBundleComponentMove(ctx context.Context, tx pgx.Tx, variantID, newProductID pgtype.UUID) error {
	if err := lockBundleConfiguration(ctx, tx); err != nil {
		return err
	}
	var currentProductID pgtype.UUID
	if err := tx.QueryRow(ctx, "SELECT product_id FROM product_variant WHERE id = $1 FOR UPDATE", variantID).Scan(&currentProductID); err != nil {
		return err
	}
	if currentProductID == newProductID {
		return nil
	}
	var referenced bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM product
		WHERE bundle_items @> jsonb_build_array(jsonb_build_object('variantId', $1::uuid)))`, variantID).Scan(&referenced)
	if err != nil {
		return err
	}
	if referenced {
		return errCatalogReference
	}
	return nil
}

func nameBundleItems(owner pgtype.UUID, items, saved []bundleItem, components []bundleComponent) error {
	byID := make(map[string]bundleComponent, len(components))
	for _, component := range components {
		byID[component.ID.String()] = component
	}
	savedByID := make(map[string]bundleItem, len(saved))
	for _, item := range saved {
		savedByID[item.VariantID] = item
	}
	for i := range items {
		item := &items[i]
		if item.VariantID == "" {
			continue
		}
		component, found := byID[item.VariantID]
		switch {
		case component.ProductID == owner || component.IsBundle:
			return invalidBundle("В набор нельзя добавлять этот же товар или другой набор")
		case found && !component.IsDeleted:
			item.Name, item.Volume = component.Title, &component.Volume
		default:
			previous, retained := savedByID[item.VariantID]
			if !retained {
				return invalidBundle("Выберите доступный вариант товара из каталога")
			}
			item.Name, item.Volume = previous.Name, previous.Volume
		}
	}
	return nil
}

func writeBundleError(w http.ResponseWriter, err error) {
	var invalid invalidBundle
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		w.WriteHeader(http.StatusNotFound)
	case errors.As(err, &invalid):
		writeText(w, http.StatusBadRequest, invalid.Error())
	default:
		databaseFailure(w, "product bundle", err)
	}
}

func loadBundleDetails(ctx context.Context, db database, entries []product) error {
	var ids []pgtype.UUID
	seen := make(map[string]bool)
	for _, entry := range entries {
		for _, item := range entry.BundleItems {
			if item.VariantID == "" || seen[item.VariantID] {
				continue
			}
			var id pgtype.UUID
			if id.Scan(item.VariantID) == nil {
				ids = append(ids, id)
				seen[item.VariantID] = true
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	components, err := queryStructs[bundleComponent](ctx, db, bundleComponentSelect, ids)
	if err != nil {
		return err
	}
	pricingEnabled := promotionPricingEnabled(ctx)
	var promos []promotion
	if len(components) > 0 && pricingEnabled {
		promos, err = activePromotions(ctx, db)
		if err != nil {
			return err
		}
	}
	prices := make(map[string]pricedBundleComponent, len(components))
	for _, component := range components {
		if !component.IsDeleted && !component.IsBundle {
			price := bestPromotionPrice(component.PriceCents, component.ProductID, promos)
			prices[component.ID.String()] = pricedBundleComponent{
				ProductID: component.ProductID.String(), Volume: component.Volume, FinalCents: price.FinalCents,
			}
		}
	}
	for i := range entries {
		entry := &entries[i]
		for j := range entry.BundleItems {
			item := &entry.BundleItems[j]
			item.ProductID = prices[item.VariantID].ProductID
		}
		if pricingEnabled {
			entry.BundleSeparatePriceCents = bundleComparisonPrice(entry.BundleItems, prices)
		}
	}
	return nil
}

func bundleComparisonPrice(items []bundleItem, prices map[string]pricedBundleComponent) *int64 {
	var total int64
	var hasPaidItem bool
	for _, item := range items {
		if item.IsGift {
			continue
		}
		price, available := prices[item.VariantID]
		if !available || item.Volume == nil || *item.Volume != price.Volume {
			return nil
		}
		total += price.FinalCents * int64(item.Quantity)
		hasPaidItem = true
	}
	if !hasPaidItem {
		return nil
	}
	return &total
}

type productBundleLink struct {
	ID    pgtype.UUID `json:"id"`
	Title string      `json:"title"`
}

func publishedProductBundles(ctx context.Context, db database, id pgtype.UUID) ([]productBundleLink, error) {
	return queryStructs[productBundleLink](ctx, db, `SELECT b.id, b.title FROM product b
		WHERE b.id <> $1 AND b.is_deleted IS NOT TRUE AND b.bundle_items <> '[]'::jsonb
		AND EXISTS (
			SELECT 1 FROM product_variant v WHERE v.product_id = $1 AND v.is_deleted IS NOT TRUE
			AND b.bundle_items @> jsonb_build_array(jsonb_build_object('variantId', v.id))
		)
		ORDER BY b.title, b.id`, id)
}
