CREATE TABLE analytics_event (
    id uuid PRIMARY KEY,
    visit_id uuid NOT NULL,
    occurred_at timestamptz NOT NULL DEFAULT now(),
    kind text NOT NULL,
    entity_id uuid,
    context text NOT NULL DEFAULT '',
    source text NOT NULL DEFAULT '',
    campaign text NOT NULL DEFAULT '',
    device text NOT NULL DEFAULT ''
);

CREATE INDEX analytics_event_occurred_at_idx ON analytics_event (occurred_at);
CREATE INDEX analytics_event_visit_idx ON analytics_event (visit_id, occurred_at);
CREATE INDEX analytics_event_visit_time_idx ON analytics_event (occurred_at) WHERE kind = 'visit';

ALTER TABLE "order" ADD COLUMN analytics_visit_id uuid;

ALTER TABLE order_product
    ADD COLUMN analytics_promotion_id uuid,
    ADD COLUMN analytics_promotion_discount_cents bigint;
