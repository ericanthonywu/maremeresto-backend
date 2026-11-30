package controller

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ericanthonywu/maremereso-olga/backend/internal/apperror"
)

func TestHandleBiteshipWebhook(t *testing.T) {
	ctrl := NewController(nil, nil, nil)

	tests := []struct {
		name       string
		method     string
		body       string
		wantStatus int
	}{
		{name: "GET ping", method: http.MethodGet, wantStatus: http.StatusOK},
		{name: "HEAD ping", method: http.MethodHead, wantStatus: http.StatusOK},
		{name: "POST empty body", method: http.MethodPost, body: "", wantStatus: http.StatusOK},
		{name: "POST empty json", method: http.MethodPost, body: "{}", wantStatus: http.StatusOK},
		{
			name:       "POST order.status payload",
			method:     http.MethodPost,
			body:       `{"event":"order.status","order_id":"b123","status":"confirmed","courier_waybill_id":"GK-123"}`,
			wantStatus: http.StatusOK,
		},
		{name: "POST invalid json", method: http.MethodPost, body: "{bad", wantStatus: http.StatusBadRequest},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/api/v1/webhooks/biteship", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			ctrl.HandleBiteshipWebhook(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("got status %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestPostClientLog(t *testing.T) {
	ctrl := NewController(nil, nil, nil)

	tests := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{
			name:       "valid customer error",
			body:       `{"app":"customer","level":"error","category":"api_error","message":"HTTP 500","trace_id":"fe-abc-123","http_status":500}`,
			wantStatus: http.StatusNoContent,
		},
		{
			name:       "valid admin warn",
			body:       `{"app":"admin","level":"warn","category":"ws_error","message":"reconnecting"}`,
			wantStatus: http.StatusNoContent,
		},
		{
			name:       "invalid app",
			body:       `{"app":"unknown","message":"oops"}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid json",
			body:       `{bad`,
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/client-logs", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			ctrl.PostClientLog(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("got status %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestWriteErrorContextCanceled(t *testing.T) {
	var buf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(orig) })

	t.Run("context.Canceled maps to 499 without ERROR log", func(t *testing.T) {
		buf.Reset()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/dashboard", nil)
		rec := httptest.NewRecorder()

		writeError(rec, req, context.Canceled)

		if rec.Code != apperror.StatusClientClosedRequest {
			t.Fatalf("got status %d, want %d", rec.Code, apperror.StatusClientClosedRequest)
		}
		if strings.Contains(buf.String(), "level=ERROR") {
			t.Fatalf("expected no ERROR log, got: %s", buf.String())
		}
	})

	t.Run("canceled request context downgrades unmapped error to 499", func(t *testing.T) {
		buf.Reset()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/dashboard", nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		writeError(rec, req, errors.New("connection reset"))

		if rec.Code != apperror.StatusClientClosedRequest {
			t.Fatalf("got status %d, want %d", rec.Code, apperror.StatusClientClosedRequest)
		}
		if strings.Contains(buf.String(), "level=ERROR") {
			t.Fatalf("expected no ERROR log, got: %s", buf.String())
		}
	})
}
