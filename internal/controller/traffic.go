package controller

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/ericanthonywu/maremereso-olga/backend/internal/apperror"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/dto"
)

func (c *Controller) RecordVisit(w http.ResponseWriter, r *http.Request) {
	var req dto.RecordVisitRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	req.VisitorID = dto.SanitizeOptionalString(req.VisitorID, 64)
	req.SessionID = dto.SanitizeOptionalString(req.SessionID, 64)
	if req.VisitorID == "" || req.SessionID == "" {
		writeError(w, apperror.Invalid("visitor_id dan session_id wajib diisi"))
		return
	}
	req.EventType = dto.SanitizeOptionalString(strings.ToLower(req.EventType), 32)
	req.Path = dto.SanitizeOptionalString(req.Path, 255)
	req.UTMSource = dto.SanitizeOptionalString(strings.ToLower(req.UTMSource), 100)
	req.UTMMedium = dto.SanitizeOptionalString(strings.ToLower(req.UTMMedium), 100)
	req.UTMCampaign = dto.SanitizeOptionalString(strings.ToLower(req.UTMCampaign), 100)
	req.Referrer = dto.SanitizeOptionalString(req.Referrer, 500)
	req.BranchSlug = dto.SanitizeOptionalString(strings.ToLower(req.BranchSlug), 100)
	ua := dto.SanitizeOptionalString(r.UserAgent(), 500)

	if err := c.analyticsRepo.RecordVisit(ctxOrBg(r), req, ua); err != nil {
		writeError(w, apperror.Internal("gagal mencatat kunjungan"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *Controller) TrafficAnalytics(w http.ResponseWriter, r *http.Request) {
	days := 30
	if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && d > 0 && d <= 365 {
		days = d
	}
	res, err := c.analyticsRepo.GetTrafficAnalytics(ctxOrBg(r), days)
	if err != nil {
		writeError(w, apperror.Internal("gagal memuat analitik traffic"))
		return
	}
	writeJSON(w, http.StatusOK, res)
}
