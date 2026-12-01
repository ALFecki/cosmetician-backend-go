CREATE TABLE product_collection (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    slug text NOT NULL UNIQUE CHECK (char_length(slug) <= 80 AND slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$'),
    title text NOT NULL CHECK (char_length(title) BETWEEN 1 AND 160),
    description text NOT NULL CHECK (char_length(description) <= 600),
    is_published boolean NOT NULL,
    product_ids uuid[] NOT NULL CHECK (cardinality(product_ids) <= 50),
    CHECK (NOT is_published OR cardinality(product_ids) > 0)
);
