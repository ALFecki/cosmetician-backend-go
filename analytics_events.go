package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

const analyticsRetentionDays = 90

type analyticsEvent struct {
	ID       uuid.UUID  `json:"id"`
	Kind     string     `json:"kind"`
	EntityID *uuid.UUID `json:"entityId,omitempty"`
	Context  string     `json:"context,omitempty"`
	Source   string     `json:"source,omitempty"`
	Campaign string     `json:"campaign,omitempty"`
	Device   string     `json:"device,omitempty"`
}

type analyticsBatch struct {
	VisitID uuid.UUID        `json:"visitId"`
	Events  []analyticsEvent `json:"events"`
}

var analyticsCampaign = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,47}$`)
var analyticsCounter = redis.NewScript(`
	local batchSize = tonumber(ARGV[1])
	for i, key in ipairs(KEYS) do
		local count = tonumber(redis.call('GET', key) or '0')
		if count + batchSize > tonumber(ARGV[i + 1]) then return 0 end
	end
	for _, key in ipairs(KEYS) do
		if redis.call('INCRBY', key, batchSize) == batchSize then redis.call('EXPIRE', key, 60) end
	end
	return 1
`)

func validAnalyticsEvent(visitID uuid.UUID, event analyticsEvent) bool {
	if event.ID == uuid.Nil || (event.EntityID != nil && *event.EntityID == uuid.Nil) {
		return false
	}
	if event.Kind == "visit" {
		return event.ID == visitID && event.EntityID == nil && event.Context == "" &&
			slices.Contains([]string{"mobile", "desktop"}, event.Device) &&
			slices.Contains([]string{"direct", "instagram", "search", "referral", "campaign", "telegram", "other"}, event.Source) &&
			(event.Campaign == "" || analyticsCampaign.MatchString(event.Campaign))
	}
	if event.ID == visitID || event.Source != "" || event.Campaign != "" || event.Device != "" {
		return false
	}
	switch event.Kind {
	case "product_view", "price_reveal", "cart_add":
		return event.EntityID != nil && slices.Contains([]string{"product", "bundle"}, event.Context)
	case "content_view", "content_click":
		if event.Context == "bundle_tab" {
			return event.EntityID == nil
		}
		return event.EntityID != nil && slices.Contains([]string{"banner", "article", "collection", "bundle_product"}, event.Context)
	case "delivery_selected":
		return event.EntityID == nil && slices.Contains([]string{"store_courier", "europost", "europost_courier", "pickup"}, event.Context)
	case "search_results":
		return event.EntityID == nil && slices.Contains([]string{"empty", "found"}, event.Context)
	case "filter_used":
		return event.EntityID == nil && slices.Contains([]string{"brand", "category", "price", "other"}, event.Context)
	case "checkout_start", "sms_requested", "sms_verified", "sms_resent", "sms_already_verified",
		"delivery_outside", "delivery_recovered", "payment_redirect":
		return event.EntityID == nil && event.Context == ""
	default:
		return false
	}
}

func (auth *accountAuth) allowedAnalyticsOrigin(origin string) bool {
	return origin != "" && (origin == auth.guestOrigin || slices.Contains(corsOrigins, origin))
}

func (auth *accountAuth) receiveAnalytics(w http.ResponseWriter, r *http.Request) {
	if !auth.allowedAnalyticsOrigin(r.Header.Get("Origin")) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !isJSONRequest(r) {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	var batch analyticsBatch
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&batch); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF || batch.VisitID == uuid.Nil || len(batch.Events) == 0 || len(batch.Events) > 24 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for i, event := range batch.Events {
		if !validAnalyticsEvent(batch.VisitID, event) || (i != 0 && event.Kind == "visit") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if auth.operationsRedis != nil {
		keys := []string{"{site-analytics}:events", "{site-analytics}:visit:" + batch.VisitID.String()}
		allowed, err := analyticsCounter.Run(ctx, auth.operationsRedis, keys, len(batch.Events), 1200, 120).Int64()
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if allowed == 0 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
	}
	accepted, err := recordAnalytics(ctx, auth.fullDB, batch)
	if err != nil {
		databaseFailure(w, "record analytics batch", err)
		return
	}
	if !accepted {
		w.WriteHeader(http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func recordAnalytics(ctx context.Context, db cartDatabase, batch analyticsBatch) (bool, error) {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadWrite})
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	if visit := batch.Events[0]; visit.Kind == "visit" {
		_, err = tx.Exec(ctx, `
			INSERT INTO analytics_event (id, visit_id, kind, source, campaign, device)
			VALUES ($1, $1, 'visit', $2, $3, $4) ON CONFLICT (id) DO NOTHING`,
			visit.ID, visit.Source, visit.Campaign, visit.Device)
		if err != nil {
			return false, err
		}
		batch.Events = batch.Events[1:]
	}

	var recent bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analytics_event
		WHERE id = $1 AND kind = 'visit' AND occurred_at >= now() - interval '24 hours')`, batch.VisitID).Scan(&recent)
	if err != nil || !recent {
		return false, err
	}
	if len(batch.Events) > 0 {
		payload, err := json.Marshal(batch.Events)
		if err != nil {
			return false, err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO analytics_event (id, visit_id, kind, entity_id, context, occurred_at)
			SELECT (item.payload->>'id')::uuid, $1, item.payload->>'kind', (item.payload->>'entityId')::uuid,
				COALESCE(item.payload->>'context', ''), statement_timestamp() + item.position * interval '1 microsecond'
			FROM jsonb_array_elements($2::jsonb) WITH ORDINALITY AS item(payload, position)
			ON CONFLICT (id) DO NOTHING`, batch.VisitID, payload)
		if err != nil {
			return false, err
		}
	}
	return true, tx.Commit(ctx)
}

func pruneAnalytics(ctx context.Context, db cartDatabase) error {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadWrite})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `DELETE FROM analytics_event WHERE id IN (
		SELECT id FROM analytics_event WHERE occurred_at < now() - $1 * interval '1 day'
		ORDER BY occurred_at LIMIT 25000
	)`, analyticsRetentionDays)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func runAnalyticsRetention(ctx context.Context, db cartDatabase) {
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	for {
		cleanupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := pruneAnalytics(cleanupCtx, db)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Error("prune expired analytics events", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
