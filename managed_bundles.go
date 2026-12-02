package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	managedBundleTypeID  = "dbe96df6-c88e-4798-b218-a5107af6e507"
	managedBundleBrandID = "8b13f482-2323-4ea6-9fed-f3c315b106ac"
)

func bundleDictionaryEntry(table, id string) bool {
	return table == "brand" && id == managedBundleBrandID || table == "product_type" && id == managedBundleTypeID
}

var errManagedBundleMutation = errors.New("Редактируйте этот набор в разделе «Наборы»")

func managedBundleVariantID(id pgtype.UUID) uuid.UUID {
	return uuid.NewSHA1(id.Bytes, []byte("skviderm-bundle-offer"))
}

func checkCatalogBundleMutation(ctx context.Context, tx pgx.Tx, productID, variantID *pgtype.UUID) error {
	if err := lockBundleConfiguration(ctx, tx); err != nil {
		return err
	}
	var managed bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM product p WHERE p.product_type_id = $3
		AND (p.id = $1 OR p.id = (SELECT product_id FROM product_variant WHERE id = $2)))`,
		productID, variantID, managedBundleTypeID).Scan(&managed)
	if err == nil && managed {
		return errManagedBundleMutation
	}
	return err
}

func sameBundleItemInput(input, saved bundleItem) bool {
	return input.Quantity == saved.Quantity && input.IsGift == saved.IsGift && input.VariantID == saved.VariantID &&
		(input.VariantID != "" || input.Name == saved.Name)
}

func validateBundleDetails(input *bundleInput) error {
	if input.Title == nil || input.PriceCents == nil || input.IsActive == nil {
		return invalidBundle("Укажите название, цену и видимость набора")
	}
	title := strings.TrimSpace(*input.Title)
	if title == "" || utf8.RuneCountInString(title) > 160 || strings.ContainsRune(title, 0) {
		return invalidBundle("Введите название набора до 160 символов")
	}
	input.Title = &title
	if *input.PriceCents < 1 || *input.PriceCents > maxCatalogPriceCents {
		return invalidBundle("Укажите цену набора от 0,01 до 1 000 000 BYN")
	}
	return nil
}

func saveManagedBundle(ctx context.Context, tx pgx.Tx, id pgtype.UUID, input bundleInput, items []bundleItem, ids []pgtype.UUID, previous adminBundle, create bool) error {
	if input.PriceCents == nil {
		return invalidBundle("Укажите цену набора")
	}
	photoChanged := input.Image != nil && (previous.Image == nil || *input.Image != *previous.Image)
	priceVisibilityChanged := input.IsPriceHidden != nil && *input.IsPriceHidden != previous.IsPriceHidden
	if !create && (!*input.IsActive || !previous.IsDeleted && (photoChanged || priceVisibilityChanged)) &&
		*input.Title == previous.Title && previous.PriceCents != nil && *input.PriceCents == *previous.PriceCents &&
		slices.EqualFunc(items, previous.Items, sameBundleItemInput) {
		_, err := tx.Exec(ctx, `UPDATE product SET is_deleted = NOT $2, image = COALESCE($3, image),
			is_price_hidden = COALESCE($4, is_price_hidden), updated_at = now() WHERE id = $1
			AND (is_deleted, image, is_price_hidden) IS DISTINCT FROM
				(NOT $2, COALESCE($3, image), COALESCE($4, is_price_hidden))`, id, input.IsActive, input.Image, input.IsPriceHidden)
		return err
	}
	components, err := queryStructs[bundleComponent](ctx, tx, bundleComponentSelect, ids)
	if err != nil {
		return err
	}
	if err := nameBundleItems(id, items, previous.Items, components); err != nil {
		return err
	}

	byID := make(map[string]bundleComponent, len(components))
	for _, component := range components {
		byID[component.ID.String()] = component
	}
	image := input.Image
	if image == nil {
		image = previous.Image
	}
	var costCents int64
	var productIDs []pgtype.UUID
	for _, item := range items {
		component, found := byID[item.VariantID]
		if !found {
			continue
		}
		costCents += component.CostCents * int64(item.Quantity)
		if !item.IsGift {
			productIDs = append(productIDs, component.ProductID)
			if image == nil && component.Image != nil && *component.Image != "" {
				image = component.Image
			}
		}
	}
	if len(productIDs) == 0 {
		return invalidBundle("Добавьте в набор хотя бы один товар из каталога без отметки «Подарок»")
	}
	if costCents > maxCatalogPriceCents {
		return invalidBundle("Суммарная себестоимость набора превышает 1 000 000 BYN")
	}

	if create {
		_, err = tx.Exec(ctx, `WITH bundle_brand AS (
			INSERT INTO brand (id, title, created_at, is_deleted)
			VALUES ($1, 'SkViDerm', now(), true) ON CONFLICT (id) DO NOTHING
		)
		INSERT INTO product_type (id, title, created_at, is_deleted)
		VALUES ($2, 'Набор', now(), true) ON CONFLICT (id) DO NOTHING`, managedBundleBrandID, managedBundleTypeID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO product (id, title, full_title, description, image, brand_id,
			product_type_id, is_price_hidden, is_deleted, bundle_items, created_at)
			VALUES ($1, $2, $2, '', $3, $4, $5, COALESCE($6, false), NOT $7, $8, now())`,
			id, input.Title, image, managedBundleBrandID, managedBundleTypeID, input.IsPriceHidden, input.IsActive, items)
	} else {
		_, err = tx.Exec(ctx, `UPDATE product SET title = $2, full_title = $2,
			is_deleted = NOT $3, bundle_items = $4, image = $5,
			is_price_hidden = COALESCE($6, is_price_hidden), updated_at = now() WHERE id = $1
			AND (title, is_deleted, bundle_items, image, is_price_hidden) IS DISTINCT FROM
				($2, NOT $3, $4, $5, COALESCE($6, is_price_hidden))`,
			id, input.Title, input.IsActive, items, image, input.IsPriceHidden)
	}
	if err != nil {
		return err
	}

	// The catalog, cart and order history share this stable sale variant.
	variantID := managedBundleVariantID(id)
	_, err = tx.Exec(ctx, `INSERT INTO product_variant (id, product_id, volume, price_cents, cost_price_cents,
		is_default, is_deleted, created_at) VALUES ($1, $2, 0, $3, $4, true, false, now())
		ON CONFLICT (id) DO UPDATE SET price_cents = EXCLUDED.price_cents, cost_price_cents = EXCLUDED.cost_price_cents,
		updated_at = now() WHERE product_variant.product_id = EXCLUDED.product_id
		AND (product_variant.price_cents, product_variant.cost_price_cents) IS DISTINCT FROM (EXCLUDED.price_cents, EXCLUDED.cost_price_cents)`, variantID, id, input.PriceCents, costCents)
	if err != nil {
		var dbErr *pgconn.PgError
		if errors.As(err, &dbErr) && dbErr.ConstraintName == "catalog_prices_match_legacy" {
			return invalidBundle("Цена или себестоимость набора слишком велика для указанной точности")
		}
		return err
	}
	_, err = tx.Exec(ctx, `WITH wanted AS (
		SELECT DISTINCT category_id FROM product_category WHERE product_id = ANY($2)
	), removed AS (
		DELETE FROM product_category c WHERE c.product_id = $1
		AND NOT EXISTS (SELECT 1 FROM wanted WHERE category_id = c.category_id)
	)
	INSERT INTO product_category (id, product_id, category_id)
	SELECT gen_random_uuid(), $1, wanted.category_id FROM wanted
	WHERE NOT EXISTS (SELECT 1 FROM product_category c WHERE c.product_id = $1 AND c.category_id = wanted.category_id)`, id, productIDs)
	return err
}
