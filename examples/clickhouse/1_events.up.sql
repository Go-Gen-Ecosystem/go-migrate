CREATE TABLE events ON CLUSTER analytics (id UInt64, message String)
ENGINE = MergeTree ORDER BY id;
