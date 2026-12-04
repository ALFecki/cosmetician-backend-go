package main

import (
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const adminOrdersQuery = `
	WITH contacts AS (
		SELECT o.id, o.order_id AS "orderId", o.person_id AS "personId", o.status::text AS status,
			o.payment_status::text AS "paymentStatus", o.total_price AS "totalPrice",
			o.created_at AS "createdAt", o.updated_at AS "updatedAt",
			CASE WHEN o.contact_snapshot IS NULL THEN p.first_name ELSE o.contact_snapshot->>'firstName' END AS "firstName",
			CASE WHEN o.contact_snapshot IS NULL THEN p.second_name ELSE o.contact_snapshot->>'secondName' END AS "secondName",
			CASE WHEN o.contact_snapshot IS NULL THEN p.phone ELSE o.contact_snapshot->>'phone' END AS phone,
			CASE WHEN o.contact_snapshot IS NULL THEN COALESCE(p.contact_email, p.email) ELSE o.contact_snapshot->>'email' END AS email
		FROM "order" o
		LEFT JOIN person p ON p.id = o.person_id AND p.is_deleted IS NOT TRUE
		WHERE o.is_deleted IS NOT TRUE AND o.status <> 'NotChecked'
			AND ($1 = '' OR o.status::text = $1)
			AND ($6::date IS NULL OR o.created_at >= ($6::date::timestamp AT TIME ZONE 'Europe/Minsk'))
			AND ($7::date IS NULL OR o.created_at < (($7::date + 1)::timestamp AT TIME ZONE 'Europe/Minsk'))
	), matching AS (
		SELECT * FROM contacts
		WHERE $2 = '' OR strpos(lower(concat_ws(' ', id, "orderId", "firstName", "secondName", email)), lower($2)) > 0
			OR ($3 <> '' AND strpos(regexp_replace(phone, '[^0-9]', '', 'g'), $3) > 0)
	), page AS (
		SELECT * FROM matching ORDER BY %s LIMIT $4 OFFSET $5
	)
	SELECT (SELECT count(*) FROM matching), COALESCE(jsonb_agg(to_jsonb(page) ORDER BY %s), '[]'::jsonb)
	FROM page`

var adminOrderPhoneQuery = regexp.MustCompile(`^[0-9+() .-]+$`)
var adminOrderNonDigits = regexp.MustCompile(`[^0-9]`)

func (auth *accountAuth) listAdminOrders(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Page   *int32 `json:"page"`
		Limit  *int32 `json:"limit"`
		Status string `json:"status"`
		Query  string `json:"q"`
		Sort   string `json:"sort"`
		From   string `json:"from"`
		To     string `json:"to"`
	}
	if !decodeCommerceJSON(w, r, &input) {
		return
	}
	page, limit := int32(1), int32(20)
	if input.Page != nil {
		page = *input.Page
	}
	if input.Limit != nil {
		limit = *input.Limit
	}
	if limit < 1 || limit > 100 || page < 1 {
		writeCheckoutError(w, http.StatusBadRequest, "Проверьте параметры страницы")
		return
	}
	status := input.Status
	if status != "" && !slices.Contains([]string{"Checked", "Processing", "InDelivery", "Delivered", "Completed", "Cancelled"}, status) {
		writeCheckoutError(w, http.StatusBadRequest, "Неизвестный статус заказа")
		return
	}
	from, validFrom := adminOrderDate(input.From)
	to, validTo := adminOrderDate(input.To)
	if !validFrom || !validTo || (from.Valid && to.Valid && to.Time.Before(from.Time)) {
		writeCheckoutError(w, http.StatusBadRequest, "Проверьте даты оформления заказа")
		return
	}
	search := strings.TrimSpace(input.Query)
	if !validCheckoutText(search, 120) {
		writeCheckoutError(w, http.StatusBadRequest, "Уточните поисковый запрос")
		return
	}
	phone := ""
	if adminOrderPhoneQuery.MatchString(search) {
		phone = adminOrderNonDigits.ReplaceAllString(search, "")
	}
	if len(phone) < 4 {
		phone = ""
	}
	search = strings.TrimPrefix(search, "#")
	orderBy := `"createdAt" DESC, id DESC`
	switch input.Sort {
	case "", "newest":
	case "updated":
		orderBy = `"updatedAt" DESC NULLS LAST, "createdAt" DESC, id DESC`
	case "number":
		orderBy = `COALESCE("orderId", id::text) ASC, id ASC`
	case "customer":
		orderBy = `lower(concat_ws(' ', "firstName", "secondName")) ASC, "createdAt" DESC, id DESC`
	case "status":
		orderBy = `status ASC, "createdAt" DESC, id DESC`
	case "oldest":
		orderBy = `"createdAt" ASC, id ASC`
	case "amount_high":
		orderBy = `"totalPrice" DESC, "createdAt" DESC, id DESC`
	case "amount_low":
		orderBy = `"totalPrice" ASC, "createdAt" DESC, id DESC`
	default:
		writeCheckoutError(w, http.StatusBadRequest, "Неизвестный порядок сортировки")
		return
	}

	result := struct {
		Data  json.RawMessage `json:"data"`
		Total int64           `json:"total"`
	}{}
	query := strings.ReplaceAll(adminOrdersQuery, "%s", orderBy)
	if err := auth.db.QueryRow(r.Context(), query, status, search, phone, limit, int64(page-1)*int64(limit), from, to).
		Scan(&result.Total, &result.Data); err != nil {
		orderReadFailure(w)
		return
	}
	writeJSON(w, result)
}

func adminOrderDate(value string) (pgtype.Date, bool) {
	if value == "" {
		return pgtype.Date{}, true
	}
	date, err := time.Parse(time.DateOnly, value)
	return pgtype.Date{Time: date, Valid: true}, err == nil && date.Year() >= 1
}
