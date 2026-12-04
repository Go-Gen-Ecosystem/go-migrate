CREATE TABLE events (
    tenant uuid,
    occurred_at timestamp,
    body text,
    PRIMARY KEY (tenant, occurred_at)
);
