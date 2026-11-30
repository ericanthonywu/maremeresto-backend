package database

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestQueryTracerTraceQueryEnd(t *testing.T) {
	var buf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(orig) })

	tracer := queryTracer{}

	t.Run("context canceled logs debug not error", func(t *testing.T) {
		buf.Reset()
		ctx, cancel := context.WithCancel(context.Background())
		ctx = tracer.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
		cancel()
		tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: context.Canceled})

		out := buf.String()
		if strings.Contains(out, "level=ERROR") {
			t.Fatalf("expected no ERROR log on context.Canceled, got: %s", out)
		}
		if !strings.Contains(out, "level=DEBUG") || !strings.Contains(out, "Database query canceled") {
			t.Fatalf("expected DEBUG query canceled log, got: %s", out)
		}
	})

	t.Run("deadline exceeded logs error", func(t *testing.T) {
		buf.Reset()
		ctx := tracer.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
		tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: context.DeadlineExceeded})

		out := buf.String()
		if !strings.Contains(out, "level=ERROR") {
			t.Fatalf("expected ERROR log on DeadlineExceeded, got: %s", out)
		}
	})

	t.Run("db error logs error", func(t *testing.T) {
		buf.Reset()
		ctx := tracer.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
		tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: errors.New("connection refused")})

		out := buf.String()
		if !strings.Contains(out, "level=ERROR") {
			t.Fatalf("expected ERROR log on db error, got: %s", out)
		}
	})
}
