package controller

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/ericanthonywu/maremereso-olga/backend/internal/apperror"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/dto"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/service"
)

func trimLimit(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) > maxLen {
		return s[:maxLen]
	}
	return s
}

func (c *Controller) RecordVisit(w http.ResponseWriter, r *http.Request) {
	var req dto.RecordVisitRequest
	if err := decode(w, r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	req.VisitorID = trimLimit(req.VisitorID, 64)
	req.SessionID = trimLimit(req.SessionID, 64)
	if req.VisitorID == "" || req.SessionID == "" {
		writeError(w, r, apperror.Invalid("visitor_id dan session_id wajib diisi"))
		return
	}
	req.EventType = trimLimit(strings.ToLower(req.EventType), 32)
	req.Path = trimLimit(req.Path, 255)
	req.UTMSource = trimLimit(strings.ToLower(req.UTMSource), 100)
	req.UTMMedium = trimLimit(strings.ToLower(req.UTMMedium), 100)
	req.UTMCampaign = trimLimit(strings.ToLower(req.UTMCampaign), 100)
	req.Referrer = trimLimit(req.Referrer, 500)
	req.BranchSlug = trimLimit(strings.ToLower(req.BranchSlug), 100)
	ua := trimLimit(r.UserAgent(), 500)

	if err := c.svc.RecordVisit(r.Context(), req, ua); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *Controller) TrafficAnalytics(w http.ResponseWriter, r *http.Request) {
	days := 30
	if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && d > 0 && d <= 365 {
		days = d
	}
	requested, err := queryUUID(r, "branch_id")
	if err != nil {
		writeError(w, r, err)
		return
	}
	branchID, err := service.ResolveBranchScope(actor(r), requested)
	if err != nil {
		writeError(w, r, err)
		return
	}
	res, err := c.svc.GetTrafficAnalytics(r.Context(), days, branchID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": res})
}
