package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ericanthonywu/maremereso-olga/backend/internal/apperror"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/dto"
)

// The geocoder is proxied through the backend rather than called from the
// browser: Nominatim forbids anonymous browser traffic, and routing it here
// lets us cache, rate-limit and swap providers without shipping a new PWA.
const (
	geocodeTimeout    = 8 * time.Second
	geocodeCacheTTL   = 24 * time.Hour
	geocodeMinSpacing = 1100 * time.Millisecond // Nominatim fair-use: max 1 req/s
	geocodeMaxResults = 6
)

// Surakarta (Solo) city bounding box based on official administrative boundaries (relation 9687063).
// Coordinates: min_lon: 110.7690, max_lat: -7.5232, max_lon: 110.8690, min_lat: -7.5953.
// Viewbox format for Nominatim is <left>,<top>,<right>,<bottom> (<min_lon>,<max_lat>,<max_lon>,<min_lat>).
const (
	surakartaViewbox = "110.7680,-7.5220,110.8700,-7.5960"
	surakartaMinLon  = 110.7680
	surakartaMaxLon  = 110.8700
	surakartaMinLat  = -7.5960
	surakartaMaxLat  = -7.5220

	// Greater Surakarta (Solo Raya) viewport.
	soloViewbox = "110.6500,-7.4200,110.9500,-7.7200"
)

type geocodeCacheEntry struct {
	body      []byte
	expiresAt time.Time
}

type geocoder struct {
	baseURL string
	email   string
	client  *http.Client

	mu    sync.Mutex
	cache map[string]geocodeCacheEntry
	last  time.Time
}

func newGeocoder(baseURL, email string) *geocoder {
	return &geocoder{
		baseURL: strings.TrimRight(baseURL, "/"),
		email:   email,
		client:  &http.Client{Timeout: geocodeTimeout},
		cache:   make(map[string]geocodeCacheEntry),
	}
}

func (g *geocoder) fetch(ctx context.Context, path string, params url.Values) ([]byte, error) {
	params.Set("format", "jsonv2")
	if g.email != "" {
		params.Set("email", g.email)
	}
	cacheKey := path + "?" + params.Encode()

	g.mu.Lock()
	if entry, ok := g.cache[cacheKey]; ok && time.Now().Before(entry.expiresAt) {
		g.mu.Unlock()
		return entry.body, nil
	}
	// Serialise outbound calls and space them out to stay inside the
	// provider's fair-use policy.
	if wait := geocodeMinSpacing - time.Since(g.last); wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			g.mu.Unlock()
			return nil, ctx.Err()
		}
	}
	g.last = time.Now()
	g.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.baseURL+path+"?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "MaremeresoOlga/1.0 (+cafe ordering PWA)")
	req.Header.Set("Accept", "application/json")

	resp, err := g.client.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, context.Canceled
		}
		slog.ErrorContext(ctx, "geocoder upstream request failed", "path", path, "err", err)
		return nil, fmt.Errorf("%w: %v", apperror.ErrGeocoderUnavailable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		slog.ErrorContext(ctx, "geocoder upstream returned non-200", "path", path, "status", resp.StatusCode)
		return nil, fmt.Errorf("%w: upstream status %d", apperror.ErrGeocoderUnavailable, resp.StatusCode)
	}

	body := make([]byte, 0, 8192)
	buf := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(buf)
		body = append(body, buf[:n]...)
		if readErr != nil {
			break
		}
		if len(body) > 1<<20 {
			break
		}
	}

	g.mu.Lock()
	g.cache[cacheKey] = geocodeCacheEntry{body: body, expiresAt: time.Now().Add(geocodeCacheTTL)}
	// Keep the cache from growing without bound on a long-lived process.
	if len(g.cache) > 2000 {
		now := time.Now()
		for k, v := range g.cache {
			if now.After(v.expiresAt) {
				delete(g.cache, k)
			}
		}
	}
	g.mu.Unlock()

	return body, nil
}

type nominatimPlace struct {
	DisplayName string `json:"display_name"`
	Lat         string `json:"lat"`
	Lon         string `json:"lon"`
	Type        string `json:"type"`
	Address     struct {
		Road         string `json:"road"`
		Suburb       string `json:"suburb"`
		Village      string `json:"village"`
		CityDistrict string `json:"city_district"`
		City         string `json:"city"`
		Town         string `json:"town"`
		County       string `json:"county"`
		State        string `json:"state"`
		Postcode     string `json:"postcode"`
	} `json:"address"`
}

func (p nominatimPlace) toResult() (dto.GeocodeResult, bool) {
	lat, err1 := strconv.ParseFloat(p.Lat, 64)
	lon, err2 := strconv.ParseFloat(p.Lon, 64)
	if err1 != nil || err2 != nil {
		return dto.GeocodeResult{}, false
	}

	// A short label is far more usable in a one-line address chip than
	// Nominatim's full comma-separated display name.
	parts := make([]string, 0, 4)
	for _, v := range []string{
		p.Address.Road,
		firstNonEmpty(p.Address.Suburb, p.Address.Village),
		firstNonEmpty(p.Address.CityDistrict, p.Address.City, p.Address.Town, p.Address.County),
	} {
		if v != "" {
			parts = append(parts, v)
		}
	}
	short := strings.Join(parts, ", ")
	if short == "" {
		short = p.DisplayName
	}

	return dto.GeocodeResult{
		Label:       short,
		FullAddress: p.DisplayName,
		Latitude:    lat,
		Longitude:   lon,
		Postcode:    p.Address.Postcode,
	}, true
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func isWithinSurakarta(lat, lon float64) bool {
	return lat >= surakartaMinLat && lat <= surakartaMaxLat && lon >= surakartaMinLon && lon <= surakartaMaxLon
}

func isSurakartaPlace(p nominatimPlace) bool {
	lat, err1 := strconv.ParseFloat(p.Lat, 64)
	lon, err2 := strconv.ParseFloat(p.Lon, 64)
	if err1 != nil || err2 != nil {
		return false
	}
	if !isWithinSurakarta(lat, lon) {
		return false
	}

	// Exclude neighboring regencies if Nominatim explicitly labeled the place as belonging to them.
	lowerCounty := strings.ToLower(p.Address.County)
	if lowerCounty == "sukoharjo" || lowerCounty == "karanganyar" || lowerCounty == "boyolali" || lowerCounty == "klaten" {
		return false
	}
	lowerDisplay := strings.ToLower(p.DisplayName)
	if strings.Contains(lowerDisplay, "kabupaten sukoharjo") ||
		strings.Contains(lowerDisplay, "kabupaten karanganyar") ||
		strings.Contains(lowerDisplay, "kabupaten boyolali") ||
		strings.Contains(lowerDisplay, "kabupaten klaten") {
		return false
	}
	return true
}

var (
	reDj      = regexp.MustCompile(`(?i)dj`)
	reOe      = regexp.MustCompile(`(?i)oe`)
	reTj      = regexp.MustCompile(`(?i)tj`)
	reJlDr    = regexp.MustCompile(`(?i)\b(jalan|jln|jl)\.?\s+(dr|dokter)\.?\s+`)
	reLeadJl  = regexp.MustCompile(`(?i)^(jalan|jln|jl)\.?\s+`)
	reNoNum   = regexp.MustCompile(`(?i)\b(no|nomor)\.?\s*`)
	reHouseNo = regexp.MustCompile(`(?i)\s+(no\.?\s*)?\d+[a-z]?\b`)
)

func normalizeIndonesianSpelling(s string) string {
	res := reDj.ReplaceAllStringFunc(s, func(m string) string {
		if m[0] == 'D' {
			return "J"
		}
		return "j"
	})
	res = reOe.ReplaceAllStringFunc(res, func(m string) string {
		if m[0] == 'O' {
			return "U"
		}
		return "u"
	})
	res = reTj.ReplaceAllStringFunc(res, func(m string) string {
		if m[0] == 'T' {
			return "C"
		}
		return "c"
	})
	return res
}

func generateQueryCandidates(query string) []string {
	q := strings.Join(strings.Fields(query), " ")
	seen := make(map[string]struct{})
	var candidates []string

	addCandidate := func(s string) {
		s = strings.TrimSpace(s)
		sLower := strings.ToLower(s)
		if len(sLower) < 3 {
			return
		}
		if _, exists := seen[sLower]; !exists {
			seen[sLower] = struct{}{}
			candidates = append(candidates, s)
		}
	}

	// 1. Original query
	addCandidate(q)

	// 2. Spelling normalized (e.g. Radjiman -> Rajiman, Soedirman -> Sudirman)
	spellingNorm := normalizeIndonesianSpelling(q)
	addCandidate(spellingNorm)

	// For both original and spelling-normalized forms, generate structural variations
	for _, base := range []string{q, spellingNorm} {
		// Clean chained "Jl. Dr." -> "Dr."
		if reJlDr.MatchString(base) {
			addCandidate(reJlDr.ReplaceAllString(base, "Dr. "))
			addCandidate(reJlDr.ReplaceAllString(base, "Dokter "))
		}

		// Remove leading "Jl." / "Jalan"
		if reLeadJl.MatchString(base) {
			cleaned := strings.TrimSpace(reLeadJl.ReplaceAllString(base, ""))
			addCandidate(cleaned)
		}

		// Remove "No." / "Nomor"
		if reNoNum.MatchString(base) {
			cleaned := strings.TrimSpace(reNoNum.ReplaceAllString(base, ""))
			addCandidate(cleaned)
		}

		// If a house number is present, also add the street name without house number
		// as a fallback (so an unmapped house number still resolves to the street).
		if reHouseNo.MatchString(base) {
			withoutNum := strings.TrimSpace(reHouseNo.ReplaceAllString(base, ""))
			addCandidate(withoutNum)

			if reLeadJl.MatchString(withoutNum) {
				addCandidate(strings.TrimSpace(reLeadJl.ReplaceAllString(withoutNum, "")))
			}
		}
	}

	return candidates
}

// SearchAddress resolves free-text typed by the customer into real coordinates.
// By default or when scope is "surakarta", results are strictly restricted to
// Kota Surakarta (Surakarta City) to ensure all customer address lookups remain
// within the serviceable city area.
func (s *Service) SearchAddress(ctx context.Context, query string, scope ...string) ([]dto.GeocodeResult, error) {
	query = strings.TrimSpace(query)
	if len(query) < 3 {
		return nil, apperror.Invalid("masukkan minimal 3 karakter untuk mencari alamat")
	}
	if len(query) > 200 {
		return nil, apperror.Invalid("kata kunci alamat terlalu panjang")
	}

	targetScope := "surakarta"
	if len(scope) > 0 && scope[0] != "" {
		targetScope = strings.ToLower(scope[0])
	}
	isSurakartaScope := targetScope == "surakarta" || targetScope == "solo" || targetScope == "kota_surakarta"

	searchOnce := func(q string) ([]dto.GeocodeResult, error) {
		params := url.Values{}
		params.Set("q", q)
		params.Set("limit", strconv.Itoa(geocodeMaxResults))
		params.Set("addressdetails", "1")
		params.Set("countrycodes", "id")

		if isSurakartaScope {
			params.Set("viewbox", surakartaViewbox)
			params.Set("bounded", "1")
		} else {
			params.Set("viewbox", soloViewbox)
			params.Set("bounded", "0")
		}

		body, err := s.geocoder.fetch(ctx, "/search", params)
		if err != nil {
			return nil, err
		}

		var places []nominatimPlace
		if err := json.Unmarshal(body, &places); err != nil {
			return nil, apperror.ErrGeocoderUnavailable
		}

		results := make([]dto.GeocodeResult, 0, len(places))
		for _, p := range places {
			if isSurakartaScope && !isSurakartaPlace(p) {
				continue
			}
			if r, ok := p.toResult(); ok {
				results = append(results, r)
			}
		}
		return results, nil
	}

	candidates := generateQueryCandidates(query)

	var results []dto.GeocodeResult
	for _, cand := range candidates {
		res, err := searchOnce(cand)
		if err == nil && len(res) > 0 {
			results = res
			break
		}
	}

	// If no results were found within Surakarta, and the candidate does not already
	// specify Surakarta/Solo, retry candidates with ", Surakarta" appended. This helps
	// find landmarks (e.g. "Pasar Gede", "Stadion Manahan") where Nominatim indexes
	// the feature with city context.
	if len(results) == 0 && isSurakartaScope {
		for _, cand := range candidates {
			lowerCand := strings.ToLower(cand)
			if !strings.Contains(lowerCand, "surakarta") && !strings.Contains(lowerCand, "solo") {
				res, err := searchOnce(cand + ", Surakarta")
				if err == nil && len(res) > 0 {
					results = res
					break
				}
			}
		}
	}

	return results, nil
}

// ReverseGeocode turns the GPS fix from the browser into a human-readable
// address so the customer can confirm where the courier is being sent.
func (s *Service) ReverseGeocode(ctx context.Context, lat, lon float64) (*dto.GeocodeResult, error) {
	if lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return nil, apperror.Invalid("koordinat tidak valid")
	}

	params := url.Values{}
	params.Set("lat", strconv.FormatFloat(lat, 'f', 7, 64))
	params.Set("lon", strconv.FormatFloat(lon, 'f', 7, 64))
	params.Set("zoom", "18")
	params.Set("addressdetails", "1")

	body, err := s.geocoder.fetch(ctx, "/reverse", params)
	if err != nil {
		return nil, err
	}

	var place nominatimPlace
	if err := json.Unmarshal(body, &place); err != nil {
		return nil, apperror.ErrGeocoderUnavailable
	}

	result, ok := place.toResult()
	if !ok {
		return nil, apperror.ErrNotFound
	}
	// Always answer with the caller's own fix, not the centroid of whatever
	// feature matched, so distance maths stays anchored to the real position.
	result.Latitude = lat
	result.Longitude = lon
	return &result, nil
}
