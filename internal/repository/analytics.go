package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ericanthonywu/maremereso-olga/backend/internal/dto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"
)

// validOrderStatuses counts only paid/fulfilled orders (excluding unpaid
// 'pending', 'cancelled', 'rejected', and 'refunded') so order counts, revenue,
// averages, and charts always agree with each other.
const validOrderStatuses = `('accepted','preparing','ready','on_the_way','picked_up','delivered','completed')`

// activePendingStatuses represents paid orders currently awaiting action or
// fulfillment by outlet staff — matching /orders?status=active.
const activePendingStatuses = `('accepted','preparing','ready','on_the_way')`

var idShortMonths = [...]string{
	"", "Jan", "Feb", "Mar", "Apr", "Mei", "Jun",
	"Jul", "Agu", "Sep", "Okt", "Nov", "Des",
}

// NormalizeDashboardPeriod maps user input to one of the supported periods.
func NormalizeDashboardPeriod(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "yesterday":
		return "yesterday"
	case "7d":
		return "7d"
	case "30d":
		return "30d"
	case "month":
		return "month"
	default:
		return "today"
	}
}

// dayBounds returns the local-midnight boundaries for "today", tomorrow, and yesterday.
func dayBounds(loc *time.Location, now time.Time) (todayStart, tomorrowStart, yesterdayStart time.Time) {
	local := now.In(loc)
	todayStart = time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	return todayStart, todayStart.AddDate(0, 0, 1), todayStart.AddDate(0, 0, -1)
}

// periodBounds computes the active window [from, to) and the comparable previous
// window [prevFrom, prevTo) in the outlet timezone. For "today", the previous
// window is same-time-yesterday (00:00 up to the current time-of-day yesterday)
// so intraday comparisons are apples-to-apples.
func periodBounds(loc *time.Location, now time.Time, period string) (from, to, prevFrom, prevTo time.Time, granularity, comparisonLabel string) {
	local := now.In(loc)
	todayStart, tomorrowStart, yesterdayStart := dayBounds(loc, local)

	switch NormalizeDashboardPeriod(period) {
	case "yesterday":
		return yesterdayStart, todayStart, yesterdayStart.AddDate(0, 0, -1), yesterdayStart, "hourly", "vs 2 hari lalu"
	case "7d":
		from = todayStart.AddDate(0, 0, -6)
		return from, tomorrowStart, from.AddDate(0, 0, -7), from, "daily", "vs 7 hari sebelumnya"
	case "30d":
		from = todayStart.AddDate(0, 0, -29)
		return from, tomorrowStart, from.AddDate(0, 0, -30), from, "daily", "vs 30 hari sebelumnya"
	case "month":
		monthStart := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc)
		prevMonthStart := monthStart.AddDate(0, -1, 0)
		elapsed := local.Sub(monthStart)
		if elapsed < 0 {
			elapsed = 0
		}
		prevTo = prevMonthStart.Add(elapsed)
		if prevTo.After(monthStart) {
			prevTo = monthStart
		}
		return monthStart, tomorrowStart, prevMonthStart, prevTo, "daily", "vs bulan lalu"
	default: // "today"
		elapsed := local.Sub(todayStart)
		if elapsed < 0 {
			elapsed = 0
		}
		prevTo = yesterdayStart.Add(elapsed)
		if prevTo.After(todayStart) {
			prevTo = todayStart
		}
		return todayStart, tomorrowStart, yesterdayStart, prevTo, "hourly", "vs kemarin (jam sama)"
	}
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

// GetDashboardStats computes period figures for one branch, or for the whole
// network when branchID is nil.
func (r *Repository) GetDashboardStats(ctx context.Context, branchID *uuid.UUID, period string, loc *time.Location) (*dto.DashboardStats, error) {
	normPeriod := NormalizeDashboardPeriod(period)
	now := time.Now().In(loc)
	todayStart, tomorrowStart, _ := dayBounds(loc, now)
	from, to, prevFrom, prevTo, granularity, comparisonLabel := periodBounds(loc, now, normPeriod)

	summary := fmt.Sprintf(`
		SELECT
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s)::int,
			COALESCE(SUM(grand_total) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s), 0)::int,
			COALESCE(SUM(GREATEST(subtotal - discount, 0)) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s), 0)::int,
			COALESCE(SUM(delivery_fee) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s), 0)::int,
			COALESCE(SUM(service_fee) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s), 0)::int,
			COALESCE(SUM(discount) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s), 0)::int,
			COUNT(*) FILTER (WHERE status IN %[2]s)::int,
			COUNT(*) FILTER (WHERE status = 'accepted')::int,
			COUNT(*) FILTER (WHERE status = 'preparing')::int,
			COUNT(*) FILTER (WHERE status = 'ready')::int,
			COUNT(*) FILTER (WHERE status = 'on_the_way')::int,
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status = 'pending')::int,
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status = 'completed')::int,
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN ('cancelled','rejected'))::int,
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status = 'refunded')::int,
			COUNT(*) FILTER (WHERE created_at >= $4 AND created_at < $5 AND status IN %[1]s)::int,
			COALESCE(SUM(grand_total) FILTER (WHERE created_at >= $4 AND created_at < $5 AND status IN %[1]s), 0)::int,
			COALESCE(SUM(GREATEST(subtotal - discount, 0)) FILTER (WHERE created_at >= $4 AND created_at < $5 AND status IN %[1]s), 0)::int
		FROM orders
		WHERE ($1::uuid IS NULL OR branch_id = $1)
	`, validOrderStatuses, activePendingStatuses)

	stats := dto.DashboardStats{
		Period:          normPeriod,
		Granularity:     granularity,
		ComparisonLabel: comparisonLabel,
		From:            from.Format("2006-01-02"),
		To:              to.Add(-time.Second).Format("2006-01-02"),
		Hourly:          []dto.HourlySalesPoint{},
		Series:          []dto.SalesSeriesPoint{},
		TopItems:        []dto.TopMenuItemStat{},
		RecentOrders:    []dto.DashboardRecentOrder{},
	}

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		var prevOrders, prevRevenue, prevNetSales int
		err := r.db.QueryRow(gctx, summary, branchID, from, to, prevFrom, prevTo).Scan(
			&stats.TotalOrders, &stats.TotalRevenue, &stats.NetSales,
			&stats.DeliveryFeeTotal, &stats.ServiceFeeTotal, &stats.DiscountTotal,
			&stats.PendingOrders,
			&stats.ActiveQueue.Accepted, &stats.ActiveQueue.Preparing,
			&stats.ActiveQueue.Ready, &stats.ActiveQueue.OnTheWay,
			&stats.UnpaidOrders,
			&stats.CompletedOrders, &stats.CancelledOrders, &stats.RefundedOrders,
			&prevOrders, &prevRevenue, &prevNetSales,
		)
		if err != nil {
			return err
		}
		if stats.TotalOrders > 0 {
			stats.AvgOrder = stats.TotalRevenue / stats.TotalOrders
			stats.AvgNetOrder = stats.NetSales / stats.TotalOrders
		}
		prevAvgOrder := 0
		if prevOrders > 0 {
			prevAvgOrder = prevRevenue / prevOrders
		}
		stats.OrdersDeltaPct = pctDelta(stats.TotalOrders, prevOrders)
		stats.RevenueDeltaPct = pctDelta(stats.TotalRevenue, prevRevenue)
		stats.NetSalesDeltaPct = pctDelta(stats.NetSales, prevNetSales)
		stats.AvgOrderDeltaPct = pctDelta(stats.AvgOrder, prevAvgOrder)
		return nil
	})

	// Unavailable menu count for operational visibility.
	g.Go(func() error {
		return r.db.QueryRow(gctx, `
			SELECT COUNT(*)::int
			FROM menu_items
			WHERE is_available = false
			  AND ($1::uuid IS NULL OR branch_id = $1)
		`, branchID).Scan(&stats.UnavailableMenuCount)
	})

	// Order type breakdown + live scheduled pre-order counts.
	g.Go(func() error {
		ot, err := r.orderTypeBreakdown(gctx, branchID, from, to, todayStart, tomorrowStart)
		if err != nil {
			return err
		}
		stats.OrderTypes = ot
		return nil
	})

	// Trend series: hourly for single-day periods, daily for multi-day periods.
	g.Go(func() error {
		if granularity == "hourly" {
			hourly, err := r.hourlySales(gctx, branchID, from, to, loc, normPeriod == "today")
			if err != nil {
				return err
			}
			stats.Hourly = hourly
			series := make([]dto.SalesSeriesPoint, 0, len(hourly))
			for _, h := range hourly {
				series = append(series, dto.SalesSeriesPoint{
					Label:    h.Hour,
					Key:      h.Hour,
					Orders:   h.Orders,
					Revenue:  h.Revenue,
					NetSales: h.NetSales,
				})
			}
			stats.Series = series
			return nil
		}
		series, err := r.dailySales(gctx, branchID, from, to, loc)
		if err != nil {
			return err
		}
		stats.Series = series
		return nil
	})

	// Top selling menu items in the active period.
	g.Go(func() error {
		topItems, err := r.topMenuItems(gctx, branchID, from, to, 8)
		if err != nil {
			return err
		}
		stats.TopItems = topItems
		return nil
	})

	// Recent valid orders (waiting orders prioritized first).
	g.Go(func() error {
		recentOrders, err := r.recentDashboardOrders(gctx, branchID, 6)
		if err != nil {
			return err
		}
		stats.RecentOrders = recentOrders
		return nil
	})

	if branchID == nil {
		g.Go(func() error {
			branches, err := r.branchBreakdown(gctx, from, to)
			if err != nil {
				return err
			}
			stats.Branches = branches
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	return &stats, nil
}

func (r *Repository) orderTypeBreakdown(ctx context.Context, branchID *uuid.UUID, from, to, todayStart, tomorrowStart time.Time) (dto.OrderTypeBreakdown, error) {
	dayAfterTomorrow := tomorrowStart.AddDate(0, 0, 1)
	query := fmt.Sprintf(`
		SELECT
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s AND order_type = 'delivery')::int,
			COALESCE(SUM(grand_total) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s AND order_type = 'delivery'), 0)::int,
			COALESCE(SUM(GREATEST(subtotal - discount, 0)) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s AND order_type = 'delivery'), 0)::int,
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s AND order_type = 'pickup')::int,
			COALESCE(SUM(grand_total) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s AND order_type = 'pickup'), 0)::int,
			COALESCE(SUM(GREATEST(subtotal - discount, 0)) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s AND order_type = 'pickup'), 0)::int,
			COUNT(*) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s AND order_type = 'scheduled')::int,
			COALESCE(SUM(grand_total) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s AND order_type = 'scheduled'), 0)::int,
			COALESCE(SUM(GREATEST(subtotal - discount, 0)) FILTER (WHERE created_at >= $2 AND created_at < $3 AND status IN %[1]s AND order_type = 'scheduled'), 0)::int,
			COUNT(*) FILTER (WHERE order_type = 'scheduled' AND scheduled_at >= $4 AND scheduled_at < $5 AND status IN %[1]s)::int,
			COUNT(*) FILTER (WHERE order_type = 'scheduled' AND scheduled_at >= $5 AND scheduled_at < $6 AND status IN %[1]s)::int,
			COUNT(*) FILTER (WHERE order_type = 'scheduled' AND scheduled_at >= $4 AND status IN %[2]s)::int
		FROM orders
		WHERE ($1::uuid IS NULL OR branch_id = $1)
	`, validOrderStatuses, activePendingStatuses)

	var out dto.OrderTypeBreakdown
	err := r.db.QueryRow(ctx, query, branchID, from, to, todayStart, tomorrowStart, dayAfterTomorrow).Scan(
		&out.Delivery.Orders, &out.Delivery.Revenue, &out.Delivery.NetSales,
		&out.Pickup.Orders, &out.Pickup.Revenue, &out.Pickup.NetSales,
		&out.Scheduled.Orders, &out.Scheduled.Revenue, &out.Scheduled.NetSales,
		&out.ScheduledToday, &out.ScheduledTomorrow, &out.ScheduledUpcoming,
	)
	return out, err
}

// hourlySales returns one point per trading hour for a single day (valid orders only).
func (r *Repository) hourlySales(ctx context.Context, branchID *uuid.UUID, from, to time.Time, loc *time.Location, isToday bool) ([]dto.HourlySalesPoint, error) {
	query := fmt.Sprintf(`
		SELECT EXTRACT(HOUR FROM created_at AT TIME ZONE $4)::int AS hour_of_day,
		       COUNT(*)::int,
		       COALESCE(SUM(grand_total), 0)::int,
		       COALESCE(SUM(GREATEST(subtotal - discount, 0)), 0)::int
		FROM orders
		WHERE created_at >= $2 AND created_at < $3
		  AND status IN %s
		  AND ($1::uuid IS NULL OR branch_id = $1)
		GROUP BY hour_of_day
	`, validOrderStatuses)

	rows, err := r.db.Query(ctx, query, branchID, from, to, loc.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type bucket struct{ orders, revenue, netSales int }
	byHour := make(map[int]bucket, 24)
	minHour, maxHour := 23, 0

	for rows.Next() {
		var h, orders, revenue, netSales int
		if err := rows.Scan(&h, &orders, &revenue, &netSales); err != nil {
			return nil, err
		}
		byHour[h] = bucket{orders: orders, revenue: revenue, netSales: netSales}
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

	// Always span at least the typical trading window so the chart is never a
	// single lonely bar.
	if minHour > 8 {
		minHour = 8
	}
	if isToday {
		nowHour := time.Now().In(loc).Hour()
		if maxHour < nowHour {
			maxHour = nowHour
		}
	} else if maxHour < 22 {
		maxHour = 22
	}
	if maxHour < minHour {
		maxHour = minHour
	}

	points := make([]dto.HourlySalesPoint, 0, maxHour-minHour+1)
	for h := minHour; h <= maxHour; h++ {
		b := byHour[h]
		points = append(points, dto.HourlySalesPoint{
			Hour:     fmt.Sprintf("%02d:00", h),
			Orders:   b.orders,
			Revenue:  b.revenue,
			NetSales: b.netSales,
		})
	}
	return points, nil
}

// dailySales returns one continuous point per calendar day in [from, to).
func (r *Repository) dailySales(ctx context.Context, branchID *uuid.UUID, from, to time.Time, loc *time.Location) ([]dto.SalesSeriesPoint, error) {
	query := fmt.Sprintf(`
		SELECT to_char((created_at AT TIME ZONE $4)::date, 'YYYY-MM-DD') AS day_key,
		       COUNT(*)::int,
		       COALESCE(SUM(grand_total), 0)::int,
		       COALESCE(SUM(GREATEST(subtotal - discount, 0)), 0)::int
		FROM orders
		WHERE created_at >= $2 AND created_at < $3
		  AND status IN %s
		  AND ($1::uuid IS NULL OR branch_id = $1)
		GROUP BY day_key
	`, validOrderStatuses)

	rows, err := r.db.Query(ctx, query, branchID, from, to, loc.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type bucket struct{ orders, revenue, netSales int }
	byDay := make(map[string]bucket)
	for rows.Next() {
		var k string
		var orders, revenue, netSales int
		if err := rows.Scan(&k, &orders, &revenue, &netSales); err != nil {
			return nil, err
		}
		byDay[k] = bucket{orders: orders, revenue: revenue, netSales: netSales}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	points := make([]dto.SalesSeriesPoint, 0, 32)
	for cur := from.In(loc); cur.Before(to.In(loc)); cur = cur.AddDate(0, 0, 1) {
		key := cur.Format("2006-01-02")
		b := byDay[key]
		label := fmt.Sprintf("%02d %s", cur.Day(), idShortMonths[cur.Month()])
		points = append(points, dto.SalesSeriesPoint{
			Label:    label,
			Key:      key,
			Orders:   b.orders,
			Revenue:  b.revenue,
			NetSales: b.netSales,
		})
	}
	return points, nil
}

func (r *Repository) topMenuItems(ctx context.Context, branchID *uuid.UUID, from, to time.Time, limit int) ([]dto.TopMenuItemStat, error) {
	query := fmt.Sprintf(`
		SELECT oi.item_name,
		       COALESCE(SUM(oi.quantity), 0)::int AS qty,
		       COALESCE(SUM(oi.line_total), 0)::int AS rev,
		       COUNT(DISTINCT oi.order_id)::int AS orders_cnt
		FROM order_items oi
		JOIN orders o ON o.id = oi.order_id
		WHERE o.created_at >= $2 AND o.created_at < $3
		  AND o.status IN %s
		  AND ($1::uuid IS NULL OR o.branch_id = $1)
		GROUP BY oi.item_name
		ORDER BY qty DESC, rev DESC, oi.item_name ASC
		LIMIT $4
	`, validOrderStatuses)

	rows, err := r.db.Query(ctx, query, branchID, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]dto.TopMenuItemStat, 0, limit)
	for rows.Next() {
		var item dto.TopMenuItemStat
		if err := rows.Scan(&item.ItemName, &item.Quantity, &item.Revenue, &item.OrdersCount); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (r *Repository) recentDashboardOrders(ctx context.Context, branchID *uuid.UUID, limit int) ([]dto.DashboardRecentOrder, error) {
	query := fmt.Sprintf(`
		SELECT o.id, o.order_number, o.branch_id, b.name, o.customer_name,
		       o.order_type, o.status, o.grand_total, o.scheduled_at, o.created_at
		FROM orders o
		JOIN branches b ON b.id = o.branch_id
		WHERE o.status IN %[1]s
		  AND ($1::uuid IS NULL OR o.branch_id = $1)
		ORDER BY CASE WHEN o.status IN %[2]s THEN 0 ELSE 1 END, o.created_at DESC
		LIMIT $2
	`, validOrderStatuses, activePendingStatuses)

	rows, err := r.db.Query(ctx, query, branchID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]dto.DashboardRecentOrder, 0, limit)
	for rows.Next() {
		var o dto.DashboardRecentOrder
		if err := rows.Scan(
			&o.ID, &o.OrderNumber, &o.BranchID, &o.BranchName, &o.CustomerName,
			&o.OrderType, &o.Status, &o.GrandTotal, &o.ScheduledAt, &o.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// branchBreakdown gives the owner a rich per-outlet split for the active period.
func (r *Repository) branchBreakdown(ctx context.Context, from, to time.Time) ([]dto.BranchSalesPoint, error) {
	query := fmt.Sprintf(`
		WITH period_orders AS (
			SELECT branch_id,
			       COUNT(*) FILTER (WHERE status IN %[1]s)::int AS orders,
			       COALESCE(SUM(grand_total) FILTER (WHERE status IN %[1]s), 0)::int AS revenue,
			       COALESCE(SUM(GREATEST(subtotal - discount, 0)) FILTER (WHERE status IN %[1]s), 0)::int AS net_sales,
			       COUNT(*) FILTER (WHERE status IN ('cancelled','rejected'))::int AS cancelled_orders
			FROM orders
			WHERE created_at >= $1 AND created_at < $2
			GROUP BY branch_id
		),
		live_pending AS (
			SELECT branch_id, COUNT(*)::int AS pending_orders
			FROM orders
			WHERE status IN %[2]s
			GROUP BY branch_id
		),
		unavail_menu AS (
			SELECT branch_id, COUNT(*)::int AS unavailable_count
			FROM menu_items
			WHERE is_available = false
			GROUP BY branch_id
		)
		SELECT b.id, b.name, b.slug, b.is_open,
		       COALESCE(po.orders, 0)::int,
		       COALESCE(po.revenue, 0)::int,
		       COALESCE(po.net_sales, 0)::int,
		       COALESCE(lp.pending_orders, 0)::int,
		       COALESCE(po.cancelled_orders, 0)::int,
		       COALESCE(um.unavailable_count, 0)::int
		FROM branches b
		LEFT JOIN period_orders po ON po.branch_id = b.id
		LEFT JOIN live_pending lp ON lp.branch_id = b.id
		LEFT JOIN unavail_menu um ON um.branch_id = b.id
		ORDER BY COALESCE(po.revenue, 0) DESC, COALESCE(po.orders, 0) DESC, b.name ASC
	`, validOrderStatuses, activePendingStatuses)

	rows, err := r.db.Query(ctx, query, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]dto.BranchSalesPoint, 0)
	for rows.Next() {
		var p dto.BranchSalesPoint
		if err := rows.Scan(
			&p.BranchID, &p.BranchName, &p.BranchSlug, &p.IsOpen,
			&p.Orders, &p.Revenue, &p.NetSales,
			&p.PendingOrders, &p.CancelledOrders, &p.UnavailableMenuCount,
		); err != nil {
			return nil, err
		}
		p.IsOpenNow = p.IsOpen
		if p.Orders > 0 {
			p.AvgOrder = p.Revenue / p.Orders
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

func (r *Repository) GetTrafficAnalytics(ctx context.Context, days int, branchID *uuid.UUID, loc *time.Location) (*dto.TrafficAnalyticsResponse, error) {
	if days <= 0 || days > 365 {
		days = 30
	}
	if loc == nil {
		wib, err := time.LoadLocation("Asia/Jakarta")
		if err != nil {
			wib = time.FixedZone("WIB", 7*3600)
		}
		loc = wib
	}

	todayStart, _, _ := dayBounds(loc, time.Now().In(loc))
	since := todayStart.AddDate(0, 0, -(days - 1))

	out := &dto.TrafficAnalyticsResponse{
		Days:    days,
		Sources: []dto.TrafficSourceStat{},
		Daily:   []dto.TrafficDailyPoint{},
	}

	var branchSlug *string
	if branchID != nil {
		var name, slug string
		err := r.db.QueryRow(ctx, `SELECT name, slug FROM branches WHERE id = $1`, *branchID).Scan(&name, &slug)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("traffic branch lookup: %w", err)
		}
		out.BranchScoped = true
		out.BranchName = name
		out.BranchSlug = slug
		if slug != "" {
			branchSlug = &slug
		} else {
			// Unknown branch: force empty match instead of leaking global traffic.
			empty := "__no_branch__"
			branchSlug = &empty
		}
	}

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		err := r.db.QueryRow(gctx, `
			SELECT
				COUNT(*)::int,
				COUNT(DISTINCT visitor_id)::int,
				COUNT(*) FILTER (WHERE utm_source = 'qr')::int,
				COUNT(DISTINCT visitor_id) FILTER (WHERE utm_source = 'qr')::int
			FROM traffic_events
			WHERE created_at >= $1
			  AND ($2::text IS NULL OR branch_slug = $2)
		`, since, branchSlug).Scan(&out.TotalVisits, &out.UniqueVisitors, &out.QRVisits, &out.QRUniqueVisitors)
		if err != nil {
			return fmt.Errorf("traffic summary: %w", err)
		}
		return nil
	})

	g.Go(func() error {
		orderSummaryQuery := fmt.Sprintf(`
			SELECT
				COUNT(*)::int,
				COUNT(*) FILTER (WHERE utm_source = 'qr')::int,
				COALESCE(SUM(grand_total) FILTER (WHERE utm_source = 'qr'), 0)::bigint
			FROM orders
			WHERE created_at >= $1
			  AND status IN %s
			  AND ($2::uuid IS NULL OR branch_id = $2)
		`, validOrderStatuses)
		if err := r.db.QueryRow(gctx, orderSummaryQuery, since, branchID).Scan(&out.TotalOrders, &out.QROrders, &out.QRRevenue); err != nil {
			return fmt.Errorf("traffic order summary: %w", err)
		}
		return nil
	})

	g.Go(func() error {
		sourcesQuery := fmt.Sprintf(`
			WITH visit_agg AS (
				SELECT
					COALESCE(NULLIF(utm_source, ''), 'direct') AS source,
					COALESCE(NULLIF(utm_medium, ''), '-') AS medium,
					COUNT(*)::int AS visits,
					COUNT(DISTINCT visitor_id)::int AS unique_visitors
				FROM traffic_events
				WHERE created_at >= $1
				  AND ($2::text IS NULL OR branch_slug = $2)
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
				  AND status IN %s
				  AND ($3::uuid IS NULL OR branch_id = $3)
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
		`, validOrderStatuses)
		rows, err := r.db.Query(gctx, sourcesQuery, since, branchSlug, branchID)
		if err != nil {
			return fmt.Errorf("traffic sources: %w", err)
		}
		defer rows.Close()
		sources := []dto.TrafficSourceStat{}
		for rows.Next() {
			var s dto.TrafficSourceStat
			if err := rows.Scan(&s.Source, &s.Medium, &s.Visits, &s.UniqueVisitors, &s.Orders, &s.Revenue); err != nil {
				return fmt.Errorf("scan traffic source: %w", err)
			}
			sources = append(sources, s)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("traffic sources rows: %w", err)
		}
		out.Sources = sources
		return nil
	})

	g.Go(func() error {
		dailyQuery := fmt.Sprintf(`
			WITH days AS (
				SELECT generate_series(
					($1::timestamptz AT TIME ZONE 'Asia/Jakarta')::date,
					(NOW() AT TIME ZONE 'Asia/Jakarta')::date,
					interval '1 day'
				)::date AS d
			),
			v AS (
				SELECT (created_at AT TIME ZONE 'Asia/Jakarta')::date AS d,
				       COUNT(*)::int AS visits,
				       COUNT(*) FILTER (WHERE utm_source = 'qr')::int AS qr_visits
				FROM traffic_events
				WHERE created_at >= $1
				  AND ($2::text IS NULL OR branch_slug = $2)
				GROUP BY 1
			),
			o AS (
				SELECT (created_at AT TIME ZONE 'Asia/Jakarta')::date AS d,
				       COUNT(*)::int AS orders
				FROM orders
				WHERE created_at >= $1
				  AND status IN %s
				  AND ($3::uuid IS NULL OR branch_id = $3)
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
		`, validOrderStatuses)
		dailyRows, err := r.db.Query(gctx, dailyQuery, since, branchSlug, branchID)
		if err != nil {
			return fmt.Errorf("traffic daily: %w", err)
		}
		defer dailyRows.Close()
		daily := []dto.TrafficDailyPoint{}
		for dailyRows.Next() {
			var p dto.TrafficDailyPoint
			if err := dailyRows.Scan(&p.Date, &p.Visits, &p.QRVisits, &p.Orders); err != nil {
				return fmt.Errorf("scan traffic daily: %w", err)
			}
			daily = append(daily, p)
		}
		if err := dailyRows.Err(); err != nil {
			return fmt.Errorf("traffic daily rows: %w", err)
		}
		out.Daily = daily
		return nil
	})

	if err := g.Wait(); err != nil {
		return nil, err
	}

	return out, nil
}
