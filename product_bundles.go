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
	VariantID string   `json:"variantId,omitempty"`
	Name      string   `json:"name"`
	Volume    *float32 `json:"volume,omitempty"`
	Quantity  int      `json:"quantity"`
	IsGift    bool     `json:"isGift"`
}

type adminBundle struct {
	ProductID pgtype.UUID  `json:"productId"`
	Title     string       `json:"title"`
	Items     []bundleItem `json:"items"`
	IsDeleted bool         `json:"-"`
}

type bundleComponent struct {
	ID            pgtype.UUID
	ProductID     pgtype.UUID
	Title         string
	Volume        float32
	PriceCents    int64
	IsDeleted     bool
	IsPriceHidden bool
	IsBundle      bool
}

type pricedBundleComponent struct {
	Volume     float32
	FinalCents int64
}

const adminBundleColumns = "id, title, bundle_items, is_deleted IS TRUE"

const bundleComponentSelect = `SELECT v.id, v.product_id, p.title, v.volume, v.price_cents,
    p.is_deleted IS TRUE OR v.is_deleted IS TRUE, p.is_price_hidden, p.bundle_items <> '[]'::jsonb
    FROM product_variant v JOIN product p ON p.id = v.product_id WHERE v.id = ANY($1)`

type invalidBundle string

func (err invalidBundle) Error() string { return string(err) }

func (auth *accountAuth) registerAdminBundles(mux *http.ServeMux) {
	const path = "/api/admin/bundles"
	mux.HandleFunc("GET "+path, auth.requireModerator(auth.listBundles))
	mux.HandleFunc("GET "+path+"/{id}", auth.requireModerator(auth.getBundle))
	mux.HandleFunc("PUT "+path+"/{id}", auth.requireModerator(auth.saveBundle))
}

func (auth *accountAuth) listBundles(w http.ResponseWriter, r *http.Request) {
	entries, err := queryStructs[adminBundle](r.Context(), auth.db, "SELECT "+adminBundleColumns+
		" FROM product WHERE bundle_items <> '[]'::jsonb ORDER BY title, id")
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
	var entry adminBundle
	err := auth.db.QueryRow(r.Context(), "SELECT "+adminBundleColumns+" FROM product WHERE id = $1", id).
		Scan(&entry.ProductID, &entry.Title, &entry.Items, &entry.IsDeleted)
	if err != nil {
		writeBundleError(w, err)
		return
	}
	writeJSON(w, singleResponse{Status: "success", Data: entry})
}

func readBundleItems(w http.ResponseWriter, r *http.Request) ([]bundleItem, []pgtype.UUID, bool) {
	var input struct {
		Items []struct {
			VariantID *string `json:"variantId"`
			Name      string  `json:"name"`
			Quantity  int     `json:"quantity"`
			IsGift    *bool   `json:"isGift"`
		} `json:"items"`
	}
	if !readAccountInput(w, r, &input) {
		return nil, nil, false
	}
	if input.Items == nil || len(input.Items) > 30 {
		writeText(w, http.StatusBadRequest, "Укажите список из не более 30 позиций")
		return nil, nil, false
	}
	items := make([]bundleItem, 0, len(input.Items))
	ids := make([]pgtype.UUID, 0, len(input.Items))
	for _, row := range input.Items {
		if row.Quantity < 1 || row.Quantity > 99 || row.IsGift == nil {
			writeText(w, http.StatusBadRequest, "Для каждой позиции укажите количество от 1 до 99 и является ли она подарком")
			return nil, nil, false
		}
		item := bundleItem{Quantity: row.Quantity, IsGift: *row.IsGift}
		if row.VariantID == nil {
			item.Name = strings.TrimSpace(row.Name)
			if item.Name == "" || utf8.RuneCountInString(item.Name) > 160 || strings.ContainsRune(item.Name, 0) {
				writeText(w, http.StatusBadRequest, "Введите название позиции до 160 символов")
				return nil, nil, false
			}
		} else {
			id, err := parseID(*row.VariantID)
			if err != nil || !id.Valid {
				writeText(w, http.StatusBadRequest, "Выберите вариант товара из каталога")
				return nil, nil, false
			}
			ids = append(ids, id)
			item.VariantID = id.String()
		}
		items = append(items, item)
	}
	return items, ids, true
}

func (auth *accountAuth) saveBundle(w http.ResponseWriter, r *http.Request) {
	id, ok := requestID(w, r)
	if !ok {
		return
	}
	items, ids, ok := readBundleItems(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var entry adminBundle
	err := pgx.BeginTxFunc(ctx, auth.fullDB, pgx.TxOptions{AccessMode: pgx.ReadWrite, IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockBundleConfiguration(ctx, tx); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, "SELECT "+adminBundleColumns+" FROM product WHERE id = $1 FOR UPDATE", id).
			Scan(&entry.ProductID, &entry.Title, &entry.Items, &entry.IsDeleted)
		if err != nil {
			return err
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
		_, err = tx.Exec(ctx, "UPDATE product SET bundle_items = $2 WHERE id = $1", id, items)
		entry.Items = items
		return err
	})
	if err != nil {
		writeBundleError(w, err)
		return
	}
	writeJSON(w, singleResponse{Status: "success", Data: entry})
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

func loadBundleComparisonPrices(ctx context.Context, db database, entries []product) error {
	if !promotionPricingEnabled(ctx) {
		return nil
	}
	var ids []pgtype.UUID
	seen := make(map[string]bool)
	for _, entry := range entries {
		for _, item := range entry.BundleItems {
			if item.IsGift || item.VariantID == "" || seen[item.VariantID] {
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
	var promos []promotion
	if len(components) > 0 {
		promos, err = activePromotions(ctx, db)
		if err != nil {
			return err
		}
	}
	prices := make(map[string]pricedBundleComponent, len(components))
	for _, component := range components {
		if !component.IsDeleted && !component.IsPriceHidden && !component.IsBundle {
			price := bestPromotionPrice(component.PriceCents, component.ProductID, promos)
			prices[component.ID.String()] = pricedBundleComponent{Volume: component.Volume, FinalCents: price.FinalCents}
		}
	}
	for i := range entries {
		entries[i].BundleSeparatePriceCents = bundleComparisonPrice(entries[i].BundleItems, prices)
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
