package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/ericanthonywu/maremereso-olga/backend/internal/dto"
	"github.com/google/uuid"
)

// Revenue only counts orders that were actually fulfilled or are on their way
// to being fulfilled. Counting cancelled and rejected orders as revenue — as
// the previous SUM(grand_total) over every row did — overstates takings.
const revenueStatuses = `('accepted','completed')`

// dayBounds returns the local-midnight boundaries for "today" and the
// equivalent window yesterday, used for the day-over-day comparison.
func dayBounds(loc *time.Location, now time.Time) (todayStart, tomorrowStart, yesterdayStart time.Time) {
	local := now.In(loc)
	todayStart = time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	return todayStart, todayStart.AddDate(0, 0, 1), todayStart.AddDate(0, 0, -1)
}

func pctDelta(current, previous int) *float64 {
	if previous == 0 {
		// No baseline to compare against: report "no data" rather than a
		// meaningless +100%.
		return nil
	}
	d := (float64(current) - float64(previous)) / float64(previous) * 100.0
	return &d
}

// GetDashboardStats computes today's figures for one branch, or for the whole
// network when branchID is nil.
func (r *Repository) GetDashboardStats(ctx context.Context, branchID *uuid.UUID, loc *time.Location) (*dto.DashboardStats, error) {
	now := time.Now()
	todayStart, tomorrowStart, yesterdayStart := dayBounds(loc, now)

	summary := fmt.Sprintf(`
		SELECT
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3),
			COALESCE(SUM(grand_total) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s), 0),
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status = 'pending'),
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status = 'completed'),
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN ('cancelled','rejected')),
			COUNT(*) FILTER (WHERE created_at >= $4 AND created_at < $2),
			COALESCE(SUM(grand_total) FILTER (WHERE created_at >= $4 AND created_at < $2 AND status IN %[1]s), 0)
		FROM orders
		WHERE ($1::uuid IS NULL OR branch_id = $1)
	`, revenueStatuses)

	var stats dto.DashboardStats
	var prevOrders, prevRevenue int
	err := r.db.QueryRow(ctx, summary, branchID, todayStart, tomorrowStart, yesterdayStart).Scan(
		&stats.TotalOrders, &stats.TotalRevenue, &stats.PendingOrders,
		&stats.CompletedOrders, &stats.CancelledOrders,
		&prevOrders, &prevRevenue,
	)
	if err != nil {
		return nil, err
	}

	if stats.TotalOrders > 0 {
		stats.AvgOrder = stats.TotalRevenue / stats.TotalOrders
	}
	stats.OrdersDeltaPct = pctDelta(stats.TotalOrders, prevOrders)
	stats.RevenueDeltaPct = pctDelta(stats.TotalRevenue, prevRevenue)

	hourly, err := r.hourlySales(ctx, branchID, todayStart, tomorrowStart, loc)
	if err != nil {
		return nil, err
	}
	stats.Hourly = hourly

	if branchID == nil {
		branches, err := r.branchBreakdown(ctx, todayStart, tomorrowStart)
		if err != nil {
			return nil, err
		}
		stats.Branches = branches
	}

	return &stats, nil
}

// hourlySales returns one point per trading hour of today. Hours with no
// orders are emitted as zeroes so the chart has a continuous x-axis instead of
// collapsing gaps.
func (r *Repository) hourlySales(ctx context.Context, branchID *uuid.UUID, from, to time.Time, loc *time.Location) ([]dto.HourlySalesPoint, error) {
	query := fmt.Sprintf(`
		SELECT EXTRACT(HOUR FROM created_at AT TIME ZONE $4)::int AS hour_of_day,
		       COUNT(*)::int,
		       COALESCE(SUM(grand_total) FILTER (WHERE status IN %s), 0)::int
		FROM orders
		WHERE created_at >= $2 AND created_at < $3
		  AND ($1::uuid IS NULL OR branch_id = $1)
		GROUP BY hour_of_day
	`, revenueStatuses)

	rows, err := r.db.Query(ctx, query, branchID, from, to, loc.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type bucket struct{ orders, revenue int }
	byHour := make(map[int]bucket, 24)
	minHour, maxHour := 23, 0

	for rows.Next() {
		var h, orders, revenue int
		if err := rows.Scan(&h, &orders, &revenue); err != nil {
			return nil, err
		}
		byHour[h] = bucket{orders: orders, revenue: revenue}
		if h < minHour {
			minHour = h
		}
		if h > maxHour {
			maxHour = h
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Always span at least the typical trading window so an early-morning
	// dashboard is not a single lonely bar.
	if minHour > 8 {
		minHour = 8
	}
	nowHour := time.Now().In(loc).Hour()
	if maxHour < nowHour {
		maxHour = nowHour
	}
	if maxHour < minHour {
		maxHour = minHour
	}

	points := make([]dto.HourlySalesPoint, 0, maxHour-minHour+1)
	for h := minHour; h <= maxHour; h++ {
		b := byHour[h]
		points = append(points, dto.HourlySalesPoint{
			Hour:    fmt.Sprintf("%02d:00", h),
			Orders:  b.orders,
			Revenue: b.revenue,
		})
	}
	return points, nil
}

// branchBreakdown gives the owner a per-outlet split for today.
func (r *Repository) branchBreakdown(ctx context.Context, from, to time.Time) ([]dto.BranchSalesPoint, error) {
	query := fmt.Sprintf(`
		SELECT b.id, b.name,
		       COUNT(o.id)::int,
		       COALESCE(SUM(o.grand_total) FILTER (WHERE o.status IN %s), 0)::int
		FROM branches b
		LEFT JOIN orders o ON o.branch_id = b.id AND o.created_at >= $1 AND o.created_at < $2
		GROUP BY b.id, b.name
		ORDER BY b.name ASC
	`, revenueStatuses)

	rows, err := r.db.Query(ctx, query, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]dto.BranchSalesPoint, 0)
	for rows.Next() {
		var p dto.BranchSalesPoint
		if err := rows.Scan(&p.BranchID, &p.BranchName, &p.Orders, &p.Revenue); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (r *Repository) RecordVisit(ctx context.Context, req dto.RecordVisitRequest, userAgent string) error {
	eventType := req.EventType
	if eventType == "" {
		eventType = "page_view"
	}
	path := req.Path
	if path == "" {
		path = "/"
	}
	_, err := r.db.Exec(ctx, `
		INSERT INTO traffic_events (
			visitor_id, session_id, event_type, path,
			utm_source, utm_medium, utm_campaign, referrer, branch_slug, user_agent
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`,
		req.VisitorID,
		req.SessionID,
		eventType,
		path,
		nullIfEmpty(req.UTMSource),
		nullIfEmpty(req.UTMMedium),
		nullIfEmpty(req.UTMCampaign),
		nullIfEmpty(req.Referrer),
		nullIfEmpty(req.BranchSlug),
		nullIfEmpty(userAgent),
	)
	if err != nil {
		return fmt.Errorf("record visit: %w", err)
	}
	return nil
}

func (r *Repository) GetTrafficAnalytics(ctx context.Context, days int) (*dto.TrafficAnalyticsResponse, error) {
	if days <= 0 || days > 365 {
		days = 30
	}
	since := time.Now().AddDate(0, 0, -days)

	out := &dto.TrafficAnalyticsResponse{
		Days:    days,
		Sources: []dto.TrafficSourceStat{},
		Daily:   []dto.TrafficDailyPoint{},
	}

	err := r.db.QueryRow(ctx, `
		SELECT
			COUNT(*)::int,
			COUNT(DISTINCT visitor_id)::int,
			COUNT(*) FILTER (WHERE utm_source = 'qr')::int,
			COUNT(DISTINCT visitor_id) FILTER (WHERE utm_source = 'qr')::int
		FROM traffic_events
		WHERE created_at >= $1
	`, since).Scan(&out.TotalVisits, &out.UniqueVisitors, &out.QRVisits, &out.QRUniqueVisitors)
	if err != nil {
		return nil, fmt.Errorf("traffic summary: %w", err)
	}

	err = r.db.QueryRow(ctx, `
		SELECT
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE utm_source = 'qr')::int,
			COALESCE(SUM(grand_total) FILTER (WHERE utm_source = 'qr'), 0)::bigint
		FROM orders
		WHERE created_at >= $1
		  AND status NOT IN ('cancelled', 'rejected')
	`, since).Scan(&out.TotalOrders, &out.QROrders, &out.QRRevenue)
	if err != nil {
		return nil, fmt.Errorf("traffic order summary: %w", err)
	}

	rows, err := r.db.Query(ctx, `
		WITH visit_agg AS (
			SELECT
				COALESCE(NULLIF(utm_source, ''), 'direct') AS source,
				COALESCE(NULLIF(utm_medium, ''), '-') AS medium,
				COUNT(*)::int AS visits,
				COUNT(DISTINCT visitor_id)::int AS unique_visitors
			FROM traffic_events
			WHERE created_at >= $1
			GROUP BY 1, 2
		),
		order_agg AS (
			SELECT
				COALESCE(NULLIF(utm_source, ''), 'direct') AS source,
				COALESCE(NULLIF(utm_medium, ''), '-') AS medium,
				COUNT(*)::int AS orders,
				COALESCE(SUM(grand_total), 0)::bigint AS revenue
			FROM orders
			WHERE created_at >= $1
			  AND status NOT IN ('cancelled', 'rejected')
			GROUP BY 1, 2
		)
		SELECT
			COALESCE(v.source, o.source) AS source,
			COALESCE(v.medium, o.medium) AS medium,
			COALESCE(v.visits, 0)::int AS visits,
			COALESCE(v.unique_visitors, 0)::int AS unique_visitors,
			COALESCE(o.orders, 0)::int AS orders,
			COALESCE(o.revenue, 0)::bigint AS revenue
		FROM visit_agg v
		FULL OUTER JOIN order_agg o ON v.source = o.source AND v.medium = o.medium
		ORDER BY visits DESC, orders DESC
		LIMIT 20
	`, since)
	if err != nil {
		return nil, fmt.Errorf("traffic sources: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s dto.TrafficSourceStat
		if err := rows.Scan(&s.Source, &s.Medium, &s.Visits, &s.UniqueVisitors, &s.Orders, &s.Revenue); err != nil {
			return nil, fmt.Errorf("scan traffic source: %w", err)
		}
		out.Sources = append(out.Sources, s)
	}

	dailyRows, err := r.db.Query(ctx, `
		WITH days AS (
			SELECT generate_series(date_trunc('day', $1::timestamptz), date_trunc('day', NOW()), interval '1 day')::date AS d
		),
		v AS (
			SELECT (created_at AT TIME ZONE 'Asia/Jakarta')::date AS d,
			       COUNT(*)::int AS visits,
			       COUNT(*) FILTER (WHERE utm_source = 'qr')::int AS qr_visits
			FROM traffic_events
			WHERE created_at >= $1
			GROUP BY 1
		),
		o AS (
			SELECT (created_at AT TIME ZONE 'Asia/Jakarta')::date AS d,
			       COUNT(*)::int AS orders
			FROM orders
			WHERE created_at >= $1
			  AND status NOT IN ('cancelled', 'rejected')
			GROUP BY 1
		)
		SELECT to_char(days.d, 'YYYY-MM-DD'),
		       COALESCE(v.visits, 0)::int,
		       COALESCE(v.qr_visits, 0)::int,
		       COALESCE(o.orders, 0)::int
		FROM days
		LEFT JOIN v ON v.d = days.d
		LEFT JOIN o ON o.d = days.d
		ORDER BY days.d ASC
	`, since)
	if err != nil {
		return nil, fmt.Errorf("traffic daily: %w", err)
	}
	defer dailyRows.Close()
	for dailyRows.Next() {
		var p dto.TrafficDailyPoint
		if err := dailyRows.Scan(&p.Date, &p.Visits, &p.QRVisits, &p.Orders); err != nil {
			return nil, fmt.Errorf("scan traffic daily: %w", err)
		}
		out.Daily = append(out.Daily, p)
	}

	return out, nil
}
