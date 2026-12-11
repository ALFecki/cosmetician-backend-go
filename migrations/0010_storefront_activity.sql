CREATE TABLE analytics_activity (
    day date NOT NULL,
    metric text NOT NULL,
    total bigint NOT NULL CHECK (total > 0),
    PRIMARY KEY (day, metric)
);
