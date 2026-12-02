ALTER TABLE banner
    ADD COLUMN typography jsonb NOT NULL DEFAULT '{}'::jsonb;
