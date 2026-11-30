package apperror

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestFromErrorContextCanceled(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantCode int
	}{
		{name: "raw context canceled", err: context.Canceled, wantCode: StatusClientClosedRequest},
		{name: "wrapped context canceled", err: fmt.Errorf("query failed: %w", context.Canceled), wantCode: StatusClientClosedRequest},
		{name: "deadline exceeded stays 500", err: context.DeadlineExceeded, wantCode: http.StatusInternalServerError},
		{name: "unexpected error stays 500", err: errors.New("boom"), wantCode: http.StatusInternalServerError},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := FromError(tc.err)
			if got.Code != tc.wantCode {
				t.Fatalf("FromError(%v).Code = %d, want %d", tc.err, got.Code, tc.wantCode)
			}
		})
	}
}
