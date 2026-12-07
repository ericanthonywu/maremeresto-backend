package repository

import (
	"testing"
	"time"
)

func TestNormalizeDashboardPeriod(t *testing.T) {
	cases := map[string]string{
		"":          "today",
		"today":     "today",
		"YESTERDAY": "yesterday",
		"7d":        "7d",
		" 30D ":     "30d",
		"month":     "month",
		"invalid":   "today",
	}
	for in, want := range cases {
		if got := NormalizeDashboardPeriod(in); got != want {
			t.Errorf("NormalizeDashboardPeriod(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPeriodBoundsSameTimeYesterday(t *testing.T) {
	wib := time.FixedZone("WIB", 7*3600)
	now := time.Date(2026, 12, 7, 14, 30, 0, 0, wib)

	from, to, prevFrom, prevTo, gran, label := periodBounds(wib, now, "today")
	if gran != "hourly" {
		t.Fatalf("granularity = %q, want hourly", gran)
	}
	if label != "vs kemarin (jam sama)" {
		t.Fatalf("label = %q, want vs kemarin (jam sama)", label)
	}
	wantFrom := time.Date(2026, 12, 7, 0, 0, 0, 0, wib)
	wantTo := time.Date(2026, 12, 8, 0, 0, 0, 0, wib)
	wantPrevFrom := time.Date(2026, 12, 6, 0, 0, 0, 0, wib)
	wantPrevTo := time.Date(2026, 12, 6, 14, 30, 0, 0, wib)

	if !from.Equal(wantFrom) || !to.Equal(wantTo) {
		t.Fatalf("current window = [%v, %v), want [%v, %v)", from, to, wantFrom, wantTo)
	}
	if !prevFrom.Equal(wantPrevFrom) || !prevTo.Equal(wantPrevTo) {
		t.Fatalf("prev window = [%v, %v), want [%v, %v)", prevFrom, prevTo, wantPrevFrom, wantPrevTo)
	}
}

func TestPeriodBoundsMultiDay(t *testing.T) {
	wib := time.FixedZone("WIB", 7*3600)
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, wib)

	from, to, prevFrom, prevTo, gran, _ := periodBounds(wib, now, "7d")
	if gran != "daily" {
		t.Fatalf("7d granularity = %q, want daily", gran)
	}
	if from.Format("2006-01-02") != "2026-12-01" || to.Format("2006-01-02") != "2026-12-08" {
		t.Fatalf("7d window = [%s, %s), want [2026-12-01, 2026-12-08)", from.Format("2006-01-02"), to.Format("2006-01-02"))
	}
	if prevFrom.Format("2006-01-02") != "2026-11-24" || prevTo.Format("2006-01-02") != "2026-12-01" {
		t.Fatalf("7d prev window = [%s, %s), want [2026-11-24, 2026-12-01)", prevFrom.Format("2006-01-02"), prevTo.Format("2006-01-02"))
	}

	mFrom, mTo, mPrevFrom, mPrevTo, mGran, _ := periodBounds(wib, now, "month")
	if mGran != "daily" {
		t.Fatalf("month granularity = %q, want daily", mGran)
	}
	if mFrom.Format("2006-01-02") != "2026-12-01" || mTo.Format("2006-01-02") != "2026-12-08" {
		t.Fatalf("month window = [%s, %s)", mFrom.Format("2006-01-02"), mTo.Format("2006-01-02"))
	}
	if mPrevFrom.Format("2006-01-02") != "2026-11-01" || mPrevTo.Format("2006-01-02 15:04") != "2026-11-07 10:00" {
		t.Fatalf("month prev window = [%s, %s)", mPrevFrom.Format("2006-01-02"), mPrevTo.Format("2006-01-02 15:04"))
	}
}

func TestPctDelta(t *testing.T) {
	if got := pctDelta(10, 0); got != nil {
		t.Fatalf("pctDelta(10, 0) = %v, want nil", *got)
	}
	got := pctDelta(150, 100)
	if got == nil || *got != 50.0 {
		t.Fatalf("pctDelta(150, 100) = %v, want 50.0", got)
	}
}
