ALTER TABLE product
    ADD COLUMN bundle_items jsonb NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE order_product
    ADD COLUMN bundle_items jsonb NOT NULL DEFAULT '[]'::jsonb;
