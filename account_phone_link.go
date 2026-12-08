package main

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var errPhoneLinkConflict = cartRequestError{http.StatusConflict, "Номер уже привязан к другому аккаунту или аккаунт недоступен"}

func (writes *accountWrites) linkPhoneAccount(ctx context.Context, target uuid.UUID, phone string) (account, error) {
	tx, err := writes.store.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadWrite})
	if err != nil {
		return account{}, err
	}
	defer rollbackCart(ctx, tx)

	type linkAccount struct {
		ID           uuid.UUID
		ActiveLegacy bool
		PhoneOnly    bool
	}
	rows, err := tx.Query(ctx, `SELECT id, NOT is_deleted AND email IS NOT NULL AND password IS NOT NULL,
		NOT is_deleted AND NOT is_admin AND NOT is_moderator AND email IS NULL AND password IS NULL
		FROM person WHERE id=$1 OR verified_phone=$2 ORDER BY id FOR UPDATE`, target, phone)
	if err != nil {
		return account{}, err
	}
	people, err := pgx.CollectRows(rows, pgx.RowToStructByPos[linkAccount])
	if err != nil {
		return account{}, err
	}
	var targetValid bool
	var source uuid.UUID
	for _, person := range people {
		switch {
		case person.ID == target:
			targetValid = person.ActiveLegacy
		case person.PhoneOnly:
			source = person.ID
		default:
			return account{}, errPhoneLinkConflict
		}
	}
	if !targetValid {
		return account{}, errPhoneLinkConflict
	}

	if source != uuid.Nil {
		if err := combinePhoneAccountCarts(ctx, tx, target, source); err != nil {
			return account{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE "order" SET person_id=$1 WHERE person_id=$2`, target, source); err != nil {
			return account{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE promo_code_usage SET person_id=$1 WHERE person_id=$2`, target, source); err != nil {
			return account{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE person SET verified_phone=NULL, phone_verified_at=NULL, is_deleted=true, updated_at=now()
			WHERE id=$1`, source); err != nil {
			return account{}, err
		}
	}
	user, err := scanAccount(tx.QueryRow(ctx, `UPDATE person SET
		contact_email=CASE WHEN verified_phone IS NULL THEN COALESCE(contact_email,email) ELSE contact_email END,
		checkout_details=COALESCE(checkout_details,(SELECT checkout_details FROM person WHERE id=$3)),
		verified_phone=$1,phone=$1,phone_verified_at=now(),updated_at=now()
		WHERE id=$2`+returnAccount, phone, target, source))
	if err != nil {
		var dbError *pgconn.PgError
		if errors.As(err, &dbError) && dbError.Code == "23505" && dbError.ConstraintName == "person_verified_phone_key" {
			return account{}, cartRequestError{http.StatusConflict, "Номер привязали одновременно. Повторите подтверждение"}
		}
		return account{}, err
	}
	return user, tx.Commit(ctx)
}

func combinePhoneAccountCarts(ctx context.Context, tx pgx.Tx, target, source uuid.UUID) error {
	sourceCart, err := lockDraftCart(ctx, tx, source, false)
	if errors.Is(err, errCartChanged) {
		return nil
	}
	if err != nil {
		return err
	}
	targetCart, err := lockDraftCart(ctx, tx, target, false)
	if errors.Is(err, errCartChanged) {
		return nil
	}
	if err != nil {
		return err
	}
	combined, err := queryStructs[cartItem](ctx, tx, `SELECT variant_id, sum(quantity)::integer
		FROM order_product WHERE order_id IN ($1,$2) GROUP BY variant_id`, targetCart.ID, sourceCart.ID)
	if err != nil {
		return err
	}
	items, err := normalizeCartItems(combined)
	if err != nil {
		return cartRequestError{http.StatusConflict, "Корзины слишком большие для объединения. Уменьшите одну из корзин и повторите подтверждение"}
	}
	if err := replaceCartItems(ctx, tx, targetCart.ID, items); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE "order" SET cart_revision=cart_revision+1, updated_at=now(),
		promo_code_id=COALESCE(promo_code_id,(SELECT promo_code_id FROM "order" WHERE id=$2)) WHERE id=$1`, targetCart.ID, sourceCart.ID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE "order" SET is_deleted=true, updated_at=now() WHERE id=$1`, sourceCart.ID)
	return err
}
