-- 000019_traffic_analytics.up.sql
-- Built-in traffic & UTM attribution analytics (e.g. QR code scans -> orders).

CREATE TABLE IF NOT EXISTS traffic_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    visitor_id VARCHAR(64) NOT NULL,
    session_id VARCHAR(64) NOT NULL,
    event_type VARCHAR(32) NOT NULL DEFAULT 'page_view',
    path VARCHAR(255) NOT NULL DEFAULT '/',
    utm_source VARCHAR(100),
    utm_medium VARCHAR(100),
    utm_campaign VARCHAR(100),
    referrer VARCHAR(500),
    branch_slug VARCHAR(100),
    user_agent VARCHAR(500),
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_traffic_events_created_at ON traffic_events(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_traffic_events_utm_source ON traffic_events(utm_source, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_traffic_events_visitor_id ON traffic_events(visitor_id);

ALTER TABLE orders
    ADD COLUMN IF NOT EXISTS utm_source VARCHAR(100),
    ADD COLUMN IF NOT EXISTS utm_medium VARCHAR(100),
    ADD COLUMN IF NOT EXISTS utm_campaign VARCHAR(100);

CREATE INDEX IF NOT EXISTS idx_orders_utm_source ON orders(utm_source, created_at DESC) WHERE utm_source IS NOT NULL;
