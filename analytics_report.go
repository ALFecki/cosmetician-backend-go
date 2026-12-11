package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
	_ "time/tzdata"

	"github.com/jackc/pgx/v5"
)

var analyticsMinsk, _ = time.LoadLocation("Europe/Minsk")

type analyticsRange struct {
	From        time.Time
	ToExclusive time.Time
	Previous    time.Time
}

func parseAnalyticsRange(from, to string, now time.Time) (analyticsRange, error) {
	today, _ := time.ParseInLocation(time.DateOnly, now.In(analyticsMinsk).Format(time.DateOnly), analyticsMinsk)
	if from == "" && to == "" {
		return analyticsRange{From: today.AddDate(0, 0, -6), ToExclusive: today.AddDate(0, 0, 1), Previous: today.AddDate(0, 0, -13)}, nil
	}
	start, startErr := time.ParseInLocation(time.DateOnly, from, analyticsMinsk)
	end, endErr := time.ParseInLocation(time.DateOnly, to, analyticsMinsk)
	// Compare calendar dates even when the period spans a clock change.
	startDate, _ := time.Parse(time.DateOnly, from)
	endDate, _ := time.Parse(time.DateOnly, to)
	days := int(endDate.Sub(startDate)/(24*time.Hour)) + 1
	if startErr != nil || endErr != nil || days < 1 || days > 366 || start.Year() < 2000 || end.After(today) {
		return analyticsRange{}, errors.New("Выберите период до 366 дней включительно")
	}
	return analyticsRange{From: start, ToExclusive: end.AddDate(0, 0, 1), Previous: start.AddDate(0, 0, -days)}, nil
}

type analyticsReport struct {
	From          string          `json:"from"`
	To            string          `json:"to"`
	TrackingSince *string         `json:"trackingSince"`
	Current       json.RawMessage `json:"current"`
	Previous      json.RawMessage `json:"previous"`
	Daily         json.RawMessage `json:"daily"`
	Funnel        json.RawMessage `json:"funnel"`
	Tables        json.RawMessage `json:"tables"`
	Activity      activityReport  `json:"activity"`
}

func (auth *accountAuth) serveAnalytics(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	period, err := parseAnalyticsRange(query.Get("from"), query.Get("to"), time.Now())
	if err != nil {
		writeQueryError(w, err)
		return
	}
	report, err := loadAnalytics(r.Context(), auth.fullDB, period)
	if err != nil {
		databaseFailure(w, "read analytics report", err)
		return
	}
	writeJSON(w, report)
}

func loadAnalytics(ctx context.Context, db cartDatabase, period analyticsRange) (analyticsReport, error) {
	report := analyticsReport{
		From: period.From.Format(time.DateOnly), To: period.ToExclusive.AddDate(0, 0, -1).Format(time.DateOnly),
	}
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return report, err
	}
	defer tx.Rollback(ctx)
	err = tx.QueryRow(ctx, analyticsOverviewSQL, period.Previous, period.From, period.ToExclusive).Scan(
		&report.TrackingSince, &report.Previous, &report.Current, &report.Daily,
	)
	if err != nil {
		return report, err
	}
	if err = tx.QueryRow(ctx, analyticsFunnelSQL, period.From, period.ToExclusive).Scan(&report.Funnel); err != nil {
		return report, err
	}
	if err = tx.QueryRow(ctx, analyticsTablesSQL, period.From, period.ToExclusive).Scan(&report.Tables); err != nil {
		return report, err
	}
	if report.Activity, err = loadStorefrontActivity(ctx, tx, period); err != nil {
		return report, err
	}
	return report, tx.Commit(ctx)
}

const analyticsOverviewSQL = `
WITH periods AS (
	SELECT 'previous' label, $1::timestamptz start_at, $2::timestamptz end_at
	UNION ALL SELECT 'current', $2, $3
	UNION ALL SELECT day::date::text, day AT TIME ZONE 'Europe/Minsk',
		(day + interval '1 day') AT TIME ZONE 'Europe/Minsk'
	FROM generate_series($2 AT TIME ZONE 'Europe/Minsk',
		$3 AT TIME ZONE 'Europe/Minsk' - interval '1 day', interval '1 day') day
), orders AS MATERIALIZED (
	SELECT id, person_id, status, created_at,
		GREATEST(0, round(total_price::double precision * 100)::bigint - COALESCE(delivery_cost, 0)::bigint * 100) sales_cents,
		COALESCE(delivery_cost, 0)::bigint * 100 delivery_cents
	FROM "order" WHERE is_deleted IS NOT TRUE AND status <> 'NotChecked'
		AND created_at >= $1 AND created_at < $3
), converted_visits AS MATERIALIZED (
	SELECT DISTINCT e.id FROM analytics_event e JOIN "order" o ON o.analytics_visit_id = e.id
	WHERE e.kind = 'visit' AND e.occurred_at >= $1 AND e.occurred_at < $3
		AND o.status <> 'NotChecked' AND o.is_deleted IS NOT TRUE
		AND o.created_at >= $1 - interval '5 minutes' AND o.created_at < $3 + interval '24 hours'
		AND o.created_at >= e.occurred_at - interval '5 minutes' AND o.created_at < e.occurred_at + interval '24 hours'
), visits AS MATERIALIZED (
	SELECT id, occurred_at,
		id IN (SELECT id FROM converted_visits) converted
	FROM analytics_event e WHERE kind = 'visit' AND occurred_at >= $1 AND occurred_at < $3
), metrics AS (
	SELECT p.label, jsonb_build_object(
		'orders', count(o.id),
		'completed', count(o.id) FILTER (WHERE o.status = 'Completed'),
		'cancelled', count(o.id) FILTER (WHERE o.status = 'Cancelled'),
		'salesCents', COALESCE(sum(o.sales_cents) FILTER (WHERE o.status = 'Completed'), 0),
		'deliveryCents', COALESCE(sum(o.delivery_cents) FILTER (WHERE o.status = 'Completed'), 0),
		'averageCents', COALESCE(round(avg(o.sales_cents) FILTER (WHERE o.status = 'Completed')), 0),
		'visits', (SELECT count(*) FROM visits v WHERE v.occurred_at >= p.start_at AND v.occurred_at < p.end_at),
		'converted', (SELECT count(*) FROM visits v WHERE v.occurred_at >= p.start_at AND v.occurred_at < p.end_at AND v.converted),
		'customers', count(DISTINCT o.person_id) FILTER (WHERE o.status = 'Completed'),
		'repeatCustomers', count(DISTINCT o.person_id) FILTER (WHERE o.status = 'Completed' AND EXISTS (
			SELECT 1 FROM "order" older WHERE older.person_id = o.person_id AND older.status = 'Completed'
				AND older.is_deleted IS NOT TRUE AND older.created_at < p.start_at))
	) data
	FROM periods p LEFT JOIN orders o ON o.created_at >= p.start_at AND o.created_at < p.end_at
	GROUP BY p.label, p.start_at, p.end_at
)
SELECT (SELECT (min(occurred_at) AT TIME ZONE 'Europe/Minsk')::date::text FROM analytics_event WHERE kind = 'visit'),
	(SELECT data FROM metrics WHERE label = 'previous'),
	(SELECT data FROM metrics WHERE label = 'current'),
	(SELECT jsonb_agg(data || jsonb_build_object('date', label) ORDER BY label)
	FROM metrics WHERE label NOT IN ('current', 'previous'))`

const analyticsVisitCohort = `
WITH visits AS MATERIALIZED (
	SELECT id, device, source, campaign, occurred_at
	FROM analytics_event WHERE kind = 'visit' AND occurred_at >= $1::timestamptz AND occurred_at < $2::timestamptz
), events AS MATERIALIZED (
	SELECT e.* FROM visits v JOIN analytics_event e ON e.visit_id = v.id AND e.kind <> 'visit'
	WHERE e.occurred_at >= v.occurred_at AND e.occurred_at < v.occurred_at + interval '24 hours'
), visit_orders AS MATERIALIZED (
	SELECT o.id, o.analytics_visit_id visit_id, o.created_at, o.payment_method, o.payment_status
	FROM visits v JOIN "order" o ON o.analytics_visit_id = v.id
	WHERE o.status <> 'NotChecked' AND o.is_deleted IS NOT TRUE
		AND o.created_at >= $1 - interval '5 minutes' AND o.created_at < $2 + interval '24 hours'
		AND o.created_at >= v.occurred_at - interval '5 minutes'
		AND o.created_at < v.occurred_at + interval '24 hours'
)`

const analyticsFunnelSQL = analyticsVisitCohort + `, steps AS (
	SELECT v.id, v.device,
		min(e.occurred_at) FILTER (WHERE e.kind = 'product_view') viewed,
		min(e.occurred_at) FILTER (WHERE e.kind = 'cart_add') added,
		max(e.occurred_at) FILTER (WHERE e.kind = 'cart_add') last_add,
		min(e.occurred_at) FILTER (WHERE e.kind = 'checkout_start') started,
		max(e.occurred_at) FILTER (WHERE e.kind = 'checkout_start') last_start,
		bool_or(e.kind = 'sms_requested') sms_requested, bool_or(e.kind = 'sms_verified') sms_verified,
		bool_or(e.kind = 'sms_resent') sms_resent, bool_or(e.kind = 'sms_already_verified') sms_already_verified,
		bool_or(e.kind = 'delivery_outside') delivery_outside,
		min(e.occurred_at) FILTER (WHERE e.kind = 'delivery_outside') outside_at,
		max(e.occurred_at) FILTER (WHERE e.kind = 'delivery_recovered') recovered_at,
		bool_or(e.kind = 'payment_redirect') payment_redirect
	FROM visits v LEFT JOIN events e ON e.visit_id = v.id GROUP BY v.id, v.device
), order_flags AS (
	SELECT visit_id, max(created_at) last_order, bool_or(payment_method = 'online' AND payment_status = 'Completed') paid,
		bool_or(payment_method = 'online' AND payment_status = 'Failed') failed
	FROM visit_orders GROUP BY visit_id
), segments AS (
	SELECT segment.device, segment.position, jsonb_build_object(
		'device', segment.device, 'visits', count(s.id),
		'productViews', count(s.viewed),
		'cartAdds', count(s.added),
		'checkoutStarts', count(s.started),
		'orders', count(o.visit_id),
		'productToCart', count(s.id) FILTER (WHERE s.last_add >= s.viewed),
		'cartToCheckout', count(s.id) FILTER (WHERE s.last_start >= s.added),
		'checkoutToOrder', count(s.id) FILTER (WHERE o.last_order >= s.started),
		'smsRequested', count(s.id) FILTER (WHERE s.sms_requested),
		'smsVerified', count(s.id) FILTER (WHERE s.sms_verified),
		'smsResent', count(s.id) FILTER (WHERE s.sms_resent),
		'smsAlreadyVerified', count(s.id) FILTER (WHERE s.sms_already_verified),
		'deliveryOutside', count(s.id) FILTER (WHERE s.delivery_outside),
		'deliveryRecovered', count(s.id) FILTER (WHERE s.recovered_at >= s.outside_at),
		'paymentRedirect', count(s.id) FILTER (WHERE s.payment_redirect),
		'paymentPaid', count(s.id) FILTER (WHERE o.paid),
		'paymentFailed', count(s.id) FILTER (WHERE o.failed)
	) data
	FROM (VALUES ('all', 0), ('mobile', 1), ('desktop', 2)) segment(device, position)
	LEFT JOIN steps s ON segment.device = 'all' OR segment.device = s.device
	LEFT JOIN order_flags o ON o.visit_id = s.id
	GROUP BY segment.device, segment.position
)
SELECT jsonb_agg(data ORDER BY position) FROM segments`
