-- 000019_traffic_analytics.down.sql
DROP INDEX IF EXISTS idx_orders_utm_source;
ALTER TABLE orders
    DROP COLUMN IF EXISTS utm_campaign,
    DROP COLUMN IF EXISTS utm_medium,
    DROP COLUMN IF EXISTS utm_source;

DROP TABLE IF EXISTS traffic_events;
