package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var storefrontActivityLabels = map[string]string{
	"page.home":            "Главная",
	"page.products":        "Каталог",
	"page.product":         "Карточки товаров и наборов",
	"page.bundles":         "Наборы",
	"page.brand":           "Бренды",
	"page.category":        "Задачи ухода",
	"page.collections":     "Подборки",
	"page.articles":        "Список статей",
	"page.article":         "Статьи",
	"page.about":           "О SkViDerm",
	"page.delivery":        "Доставка и оплата",
	"page.contacts":        "Контакты",
	"click.price":          "Открытие цены",
	"click.cart_add":       "Добавление в корзину",
	"click.banner":         "Переход по баннеру",
	"click.article":        "Переход к статье",
	"click.collection":     "Переход к товару из подборки",
	"click.bundle_tab":     "Открытие вкладки наборов",
	"click.bundle_product": "Переход между набором и товаром",
}

type activityCount struct {
	Label string `json:"label"`
	Count int64  `json:"count"`
}

type activityDay struct {
	Date   string `json:"date"`
	Views  int64  `json:"views"`
	Clicks int64  `json:"clicks"`
}

type activityReport struct {
	Pages         []activityCount `json:"pages"`
	Clicks        []activityCount `json:"clicks"`
	Daily         []activityDay   `json:"daily"`
	RecordedSince *string         `json:"recordedSince"`
}

func (auth *accountAuth) receiveStorefrontActivity(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin != "https://www.skviderm.by" && !auth.allowedAnalyticsOrigin(origin) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !isJSONRequest(r) {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	var counts map[string]int
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	if err := decoder.Decode(&counts); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if len(counts) == 0 || decoder.Decode(new(json.RawMessage)) != io.EOF {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var total int
	for metric, count := range counts {
		if storefrontActivityLabels[metric] == "" || count < 1 || count > 100 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		total += count
	}
	if total > 100 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if auth.operationsRedis != nil {
		allowed, err := analyticsCounter.Run(ctx, auth.operationsRedis, []string{"{storefront-activity}:events"}, total, 1200).Int64()
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if allowed == 0 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
	}
	if err := recordStorefrontActivity(ctx, auth.fullDB, counts); err != nil {
		databaseFailure(w, "update storefront activity", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func recordStorefrontActivity(ctx context.Context, db cartDatabase, counts map[string]int) error {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadWrite})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `
		INSERT INTO analytics_activity (day, metric, total)
		SELECT (statement_timestamp() AT TIME ZONE 'Europe/Minsk')::date, key, value::bigint
		FROM jsonb_each_text($1::jsonb) ORDER BY key
		ON CONFLICT (day, metric) DO UPDATE SET total = analytics_activity.total + EXCLUDED.total`, counts)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func loadStorefrontActivity(ctx context.Context, tx pgx.Tx, period analyticsRange) (activityReport, error) {
	report := activityReport{Pages: []activityCount{}, Clicks: []activityCount{}}
	if err := tx.QueryRow(ctx, `SELECT to_char(min(day), 'YYYY-MM-DD') FROM analytics_activity`).Scan(&report.RecordedSince); err != nil {
		return report, err
	}
	rows, err := tx.Query(ctx, `
		SELECT metric, sum(total)::bigint FROM analytics_activity
		WHERE day >= ($1::timestamptz AT TIME ZONE 'Europe/Minsk')::date
			AND day < ($2::timestamptz AT TIME ZONE 'Europe/Minsk')::date
		GROUP BY metric ORDER BY sum(total) DESC, metric`, period.From, period.ToExclusive)
	if err != nil {
		return report, err
	}
	defer rows.Close()
	for rows.Next() {
		var metric string
		var row activityCount
		if err := rows.Scan(&metric, &row.Count); err != nil {
			return report, err
		}
		row.Label = storefrontActivityLabels[metric]
		if row.Label == "" {
			continue
		}
		if strings.HasPrefix(metric, "page.") {
			report.Pages = append(report.Pages, row)
		} else {
			report.Clicks = append(report.Clicks, row)
		}
	}
	if err := rows.Err(); err != nil {
		return report, err
	}
	daily, err := tx.Query(ctx, `
		SELECT to_char(calendar.day, 'YYYY-MM-DD'),
			COALESCE(sum(activity.total) FILTER (WHERE activity.metric LIKE 'page.%'), 0)::bigint,
			COALESCE(sum(activity.total) FILTER (WHERE activity.metric LIKE 'click.%'), 0)::bigint
		FROM generate_series($1::timestamptz AT TIME ZONE 'Europe/Minsk',
			$2::timestamptz AT TIME ZONE 'Europe/Minsk' - interval '1 day', interval '1 day') AS calendar(day)
		LEFT JOIN analytics_activity AS activity ON activity.day = calendar.day::date
		GROUP BY calendar.day ORDER BY calendar.day`, period.From, period.ToExclusive)
	if err != nil {
		return report, err
	}
	report.Daily, err = pgx.CollectRows(daily, pgx.RowToStructByPos[activityDay])
	return report, err
}
