CREATE TABLE events (id UInt64, message String)
ENGINE = MergeTree ORDER BY id;
