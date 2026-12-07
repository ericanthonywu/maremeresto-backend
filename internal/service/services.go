package service

import (
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"log/slog"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/disintegration/imaging"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/apperror"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/config"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/dto"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/middleware"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/model"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/repository"
	ws "github.com/ericanthonywu/maremereso-olga/backend/internal/websocket"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/midtrans/midtrans-go"
	"github.com/midtrans/midtrans-go/snap"
	"golang.org/x/crypto/bcrypt"
)

type Service struct {
	repo        *repository.Repository
	cfg         *config.Config
	hub         *ws.Hub
	snapClient  snap.Client
	geocoder    *geocoder
	gemini      *GeminiClient
	biteship    *BiteshipClient
	alertMu     sync.Mutex
	lastAlertAt map[string]time.Time
}

func NewService(repo *repository.Repository, cfg *config.Config, hub *ws.Hub) *Service {
	biteshipAPIKey := ""
	if cfg.BiteshipEnabled {
		biteshipAPIKey = cfg.BiteshipAPIKey
	}
	s := &Service{
		repo:        repo,
		cfg:         cfg,
		hub:         hub,
		geocoder:    newGeocoder(cfg.GeocoderURL, cfg.GeocoderEmail),
		gemini:      NewGeminiClient(cfg.GeminiAPIKey, cfg.GeminiModel),
		biteship:    NewBiteshipClient(biteshipAPIKey, cfg.BiteshipBaseURL),
		lastAlertAt: make(map[string]time.Time),
	}

	env := midtrans.Sandbox
	if cfg.MidtransIsProd {
		env = midtrans.Production
	}
	s.snapClient.New(cfg.MidtransServerKey, env)

	hub.SetAuthorizer(s.authorizeRoom)

	return s
}

// BiteshipEnabled reports whether Biteship courier integration is active.
func (s *Service) BiteshipEnabled() bool {
	return s.biteship.Enabled()
}

// authorizeRoom is the websocket access policy. Order payloads carry the
// customer's name, phone and address, so every subscription is checked here.
func (s *Service) authorizeRoom(id *ws.Identity, room string) bool {
	switch {
	case room == ws.RoomOwner:
		return id != nil && id.Role == "owner"

	case strings.HasPrefix(room, ws.RoomBranchPfx):
		if id == nil {
			return false
		}
		if id.Role == "owner" {
			return true
		}
		branchID, err := uuid.Parse(strings.TrimPrefix(room, ws.RoomBranchPfx))
		if err != nil {
			return false
		}
		return id.Role == "branch_admin" && id.BranchID != nil && *id.BranchID == branchID

	case strings.HasPrefix(room, ws.RoomOrderPfx):
		orderID, err := uuid.Parse(strings.TrimPrefix(room, ws.RoomOrderPfx))
		if err != nil || id == nil {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		order, err := s.repo.FindOrderByID(ctx, orderID)
		if err != nil || order == nil {
			return false
		}
		return s.canAccessOrder(id.Role, id.UserID, id.BranchID, order)

	default:
		return false
	}
}

// canAccessOrder centralises the ownership rule: the customer who placed the
// order, staff of the branch fulfilling it, or the owner.
func (s *Service) canAccessOrder(role string, userID uuid.UUID, branchID *uuid.UUID, order *model.Order) bool {
	switch role {
	case "owner":
		return true
	case "branch_admin":
		return branchID != nil && *branchID == order.BranchID
	default:
		return order.UserID != nil && *order.UserID == userID
	}
}

// CanAccessOrder is the exported form used by HTTP handlers.
func (s *Service) CanAccessOrder(claims *middleware.JWTClaims, order *model.Order) bool {
	if claims == nil || order == nil {
		return false
	}
	return s.canAccessOrder(claims.Role, claims.UserID, claims.BranchID, order)
}

// ---------------------------------------------------------------------
// Auth Service
// ---------------------------------------------------------------------
func (s *Service) LookupCustomerByPhone(ctx context.Context, rawPhone string) (*dto.CustomerLookupResponse, error) {
	normalizedPhone, err := dto.NormalizeIndonesianPhone(rawPhone)
	if err != nil {
		return nil, err
	}
	user, err := s.repo.FindUserByPhone(ctx, normalizedPhone)
	if err != nil {
		return nil, err
	}
	if user == nil || user.Role != "customer" {
		return &dto.CustomerLookupResponse{Found: false}, nil
	}
	return &dto.CustomerLookupResponse{
		Found: true,
		Name:  user.Name,
	}, nil
}

func (s *Service) CustomerLogin(ctx context.Context, rawPhone, name string) (*dto.AuthResponse, error) {
	name = strings.TrimSpace(name)
	if len(name) < 2 || len(name) > 100 {
		return nil, apperror.Invalid("nama pemesan harus 2-100 karakter")
	}
	// Strict phone validation and canonicalization to +628...
	normalizedPhone, err := dto.NormalizeIndonesianPhone(rawPhone)
	if err != nil {
		return nil, err
	}

	user, err := s.repo.FindUserByPhone(ctx, normalizedPhone)
	if err != nil {
		return nil, err
	}

	if user == nil {
		user, err = s.repo.CreateCustomer(ctx, normalizedPhone, name)
		if err != nil {
			return nil, err
		}
	}

	// Staff accounts must authenticate with a password through the admin
	// portal; the passwordless phone flow is for customers only.
	if user.Role != "customer" {
		return nil, apperror.ErrUnauthorized
	}
	// Checkout submits the current required name. Keep an existing account in
	// sync without making the customer visit a separate profile screen first.
	if user.Name != name {
		updated, updateErr := s.repo.UpdateCustomerProfile(ctx, user.ID, name, normalizedPhone)
		if updateErr != nil {
			return nil, updateErr
		}
		if updated != nil {
			user = updated
		}
	}

	tokenStr, err := s.issueToken(user, 30*24*time.Hour)
	if err != nil {
		return nil, err
	}

	return &dto.AuthResponse{
		Token: tokenStr,
		User: dto.UserSummary{
			ID:       user.ID,
			Name:     user.Name,
			Phone:    user.Phone,
			Role:     user.Role,
			BranchID: user.BranchID,
		},
	}, nil
}

func (s *Service) UpdateCustomerProfile(ctx context.Context, userID uuid.UUID, req *dto.UpdateCustomerProfileRequest) (*dto.AuthResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	user, err := s.repo.UpdateCustomerProfile(ctx, userID, req.Name, req.Phone)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, apperror.ErrNotFound
	}
	token, err := s.issueToken(user, 30*24*time.Hour)
	if err != nil {
		return nil, err
	}
	return &dto.AuthResponse{Token: token, User: dto.UserSummary{
		ID: user.ID, Name: user.Name, Phone: user.Phone, Role: user.Role, BranchID: user.BranchID,
	}}, nil
}

func (s *Service) AdminLogin(ctx context.Context, identifier, password string) (*dto.AuthResponse, error) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" || password == "" {
		return nil, apperror.ErrUnauthorized
	}

	user, err := s.repo.FindStaffByIdentifier(ctx, identifier)
	if err != nil {
		return nil, err
	}

	// Compare against a dummy hash when the account is missing or has no
	// password so the response time does not reveal which accounts exist.
	storedHash := dummyBcryptHash
	if user != nil && user.PasswordHash != nil {
		storedHash = *user.PasswordHash
	}
	bcryptErr := bcrypt.CompareHashAndPassword([]byte(storedHash), []byte(password))

	if user == nil || user.PasswordHash == nil || bcryptErr != nil {
		slog.WarnContext(ctx, "failed admin login attempt", "identifier", identifier)
		return nil, apperror.ErrUnauthorized
	}
	if user.Role != "branch_admin" && user.Role != "owner" {
		return nil, apperror.ErrUnauthorized
	}
	if user.Role == "branch_admin" && user.BranchID == nil {
		slog.ErrorContext(ctx, "branch admin has no branch assigned", "user_id", user.ID)
		return nil, apperror.ErrUnauthorized
	}

	tokenStr, err := s.issueToken(user, 12*time.Hour)
	if err != nil {
		return nil, err
	}

	return &dto.AuthResponse{
		Token: tokenStr,
		User: dto.UserSummary{
			ID:       user.ID,
			Name:     user.Name,
			Phone:    user.Phone,
			Email:    user.Email,
			Username: user.Username,
			Role:     user.Role,
			BranchID: user.BranchID,
		},
	}, nil
}

// dummyBcryptHash is a valid bcrypt digest of a random value. Comparing
// against it keeps the failure path the same cost as the success path.
const dummyBcryptHash = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"

func (s *Service) issueToken(user *model.User, ttl time.Duration) (string, error) {
	claims := middleware.JWTClaims{
		UserID:   user.ID,
		Phone:    user.Phone,
		Role:     user.Role,
		BranchID: user.BranchID,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   user.ID.String(),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(ttl)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			NotBefore: jwt.NewNumericDate(time.Now()),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(s.cfg.JWTSecret))
}

// ---------------------------------------------------------------------
// Branch & Menu Service
// ---------------------------------------------------------------------
func (s *Service) ListBranches(ctx context.Context) ([]model.Branch, error) {
	branches, err := s.repo.ListBranches(ctx)
	if err != nil {
		return nil, err
	}

	// One query for every branch's settings rather than one per branch.
	settings, err := s.repo.ListSettingsByBranch(ctx)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	for i := range branches {
		set, ok := settings[branches[i].ID]
		if !ok {
			def := defaultSettings(branches[i].ID)
			branches[i].IsOpenNow = branches[i].IsOpen
			branches[i].ServiceFee = def.ServiceFee
			branches[i].MaxDeliveryRadiusKm = int(effectiveMaxRadiusKm(def))
			continue
		}
		branches[i].IsOpenNow = branches[i].IsOpen && IsWithinOperatingHours(set.OperatingHours, now)
		branches[i].TodayHours = FormatOperatingHours(set.OperatingHours, now)
		branches[i].WhatsappNumber = set.WhatsappNumber
		branches[i].HalalCertificateID = set.HalalCertificateID
		branches[i].ServiceFee = set.ServiceFee
		branches[i].MaxDeliveryRadiusKm = int(effectiveMaxRadiusKm(&set))
	}
	return branches, nil
}

func (s *Service) GetBranchBySlug(ctx context.Context, slug string) (*model.Branch, error) {
	b, err := s.repo.FindBranchBySlug(ctx, slug)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, apperror.ErrNotFound
	}

	set, err := s.settingsFor(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	b.IsOpenNow = b.IsOpen && IsWithinOperatingHours(set.OperatingHours, now)
	b.TodayHours = FormatOperatingHours(set.OperatingHours, now)
	b.WhatsappNumber = set.WhatsappNumber
	b.HalalCertificateID = set.HalalCertificateID
	b.ServiceFee = set.ServiceFee
	b.MaxDeliveryRadiusKm = int(effectiveMaxRadiusKm(set))
	return b, nil
}

func (s *Service) ListCategories(ctx context.Context) ([]model.Category, error) {
	return s.repo.ListCategories(ctx)
}

func slugify(val string) string {
	val = strings.ToLower(strings.TrimSpace(val))
	var b strings.Builder
	lastDash := false
	for _, r := range val {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteRune('-')
			lastDash = true
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		res = "kategori"
	}
	if len(res) > 40 {
		res = res[:40]
	}
	return res
}

const pgUniqueViolation = "23505" // SQLSTATE for a unique constraint violation

func (s *Service) CreateCategory(ctx context.Context, req *dto.CreateCategoryRequest) (*model.Category, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	baseSlug := slugify(req.Name)
	slug := baseSlug
	suffix := 1

	// The existence check and the insert are not atomic, so a concurrent create
	// can take the slug in between; on a unique violation pick the next suffix.
	for attempt := 0; attempt < maxSlugAttempts; attempt++ {
		for {
			exists, err := s.repo.CategorySlugExists(ctx, slug, nil)
			if err != nil {
				return nil, err
			}
			if !exists {
				break
			}
			slug = fmt.Sprintf("%s-%d", baseSlug, suffix)
			suffix++
		}

		cat := &model.Category{
			ID:        uuid.New(),
			Name:      req.Name,
			Slug:      slug,
			Emoji:     req.Emoji,
			SortOrder: req.SortOrder,
			CreatedAt: time.Now(),
		}
		err := s.repo.CreateCategory(ctx, cat)
		if err == nil {
			return cat, nil
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != pgUniqueViolation {
			return nil, err
		}
		slug = fmt.Sprintf("%s-%d", baseSlug, suffix)
		suffix++
	}
	return nil, apperror.Conflict("gagal membuat slug kategori unik, silakan coba lagi")
}

const maxSlugAttempts = 5

func (s *Service) UpdateCategory(ctx context.Context, id uuid.UUID, req *dto.UpdateCategoryRequest) (*model.Category, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	existing, err := s.repo.FindCategoryByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, apperror.ErrNotFound
	}

	existing.Name = req.Name
	existing.Emoji = req.Emoji
	existing.SortOrder = req.SortOrder
	if err := s.repo.UpdateCategory(ctx, existing); err != nil {
		return nil, err
	}
	return existing, nil
}

func (s *Service) DeleteCategory(ctx context.Context, id uuid.UUID) error {
	existing, err := s.repo.FindCategoryByID(ctx, id)
	if err != nil {
		return err
	}
	if existing == nil {
		return apperror.ErrNotFound
	}
	count, err := s.repo.CountMenuItemsByCategoryID(ctx, id)
	if err != nil {
		return err
	}
	if count > 0 {
		return apperror.Invalid(fmt.Sprintf("kategori tidak dapat dihapus karena masih digunakan oleh %d item menu", count))
	}
	return s.repo.DeleteCategory(ctx, id)
}

func (s *Service) ListMenuByBranch(ctx context.Context, branchID uuid.UUID) ([]model.MenuItem, error) {
	return s.repo.ListMenuItemsByBranch(ctx, branchID)
}

// CreateMenuItem adds an item. A branch admin may only write to their own
// outlet; the owner must name the branch explicitly.
func (s *Service) CreateMenuItem(ctx context.Context, actor *middleware.JWTClaims, req *dto.CreateMenuItemRequest) (*model.MenuItem, error) {
	item, err := s.prepareMenuItem(ctx, actor, req)
	if err != nil {
		return nil, err
	}
	if err := s.repo.CreateMenuItem(ctx, item); err != nil {
		return nil, err
	}
	return s.repo.FindMenuItemByID(ctx, item.ID)
}

// prepareMenuItem validates the request, resolves the target outlet and builds
// the model without persisting it.
func (s *Service) prepareMenuItem(ctx context.Context, actor *middleware.JWTClaims, req *dto.CreateMenuItemRequest) (*model.MenuItem, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	branchID, err := resolveWritableBranch(actor, req.BranchID)
	if err != nil {
		return nil, err
	}
	if err := s.assertBranchAndCategoryExist(ctx, branchID, req.CategoryID); err != nil {
		return nil, err
	}

	item := &model.MenuItem{
		BranchID:     branchID,
		CategoryID:   req.CategoryID,
		Name:         req.Name,
		Description:  req.Description,
		Price:        req.Price,
		Icon:         defaultIfEmpty(req.Icon, "fa-mug-hot"),
		IconBgClass:  defaultIfEmpty(req.IconBgClass, "bg-amber-50"),
		IsAvailable:  req.IsAvailable,
		SortOrder:    req.SortOrder,
		IsBestSeller: req.IsBestSeller,
	}
	if req.Tag != "" {
		tag := req.Tag
		item.Tag = &tag
	}
	if req.ImageURL != "" {
		imageURL := req.ImageURL
		item.ImageURL = &imageURL
	}
	return item, nil
}

// CreateMenuItemsBulk validates every request row before creating any menu
// item, then inserts them in one transaction so a failure leaves nothing
// behind. The editor uses this for its spreadsheet-style bulk entry action.
func (s *Service) CreateMenuItemsBulk(ctx context.Context, actor *middleware.JWTClaims, req *dto.CreateMenuItemsBulkRequest) ([]model.MenuItem, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	prepared := make([]*model.MenuItem, 0, len(req.Items))
	for i := range req.Items {
		item, err := s.prepareMenuItem(ctx, actor, &req.Items[i])
		if err != nil {
			return nil, err
		}
		prepared = append(prepared, item)
	}
	if err := s.repo.CreateMenuItems(ctx, prepared); err != nil {
		return nil, err
	}

	items := make([]model.MenuItem, 0, len(prepared))
	for _, p := range prepared {
		item, err := s.repo.FindMenuItemByID(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		if item != nil {
			items = append(items, *item)
		}
	}
	return items, nil
}

func (s *Service) UpdateMenuItem(ctx context.Context, actor *middleware.JWTClaims, id uuid.UUID, req *dto.UpdateMenuItemRequest) (*model.MenuItem, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	item, err := s.loadWritableMenuItem(ctx, actor, id)
	if err != nil {
		return nil, err
	}

	if req.CategoryID != nil {
		exists, err := s.repo.CategoryExists(ctx, *req.CategoryID)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, apperror.Invalid("kategori tidak ditemukan")
		}
		item.CategoryID = *req.CategoryID
	}
	if req.Name != nil {
		item.Name = *req.Name
	}
	if req.Description != nil {
		item.Description = *req.Description
	}
	if req.Price != nil {
		item.Price = *req.Price
	}
	if req.Icon != nil {
		item.Icon = defaultIfEmpty(*req.Icon, "fa-mug-hot")
	}
	if req.IconBgClass != nil {
		item.IconBgClass = defaultIfEmpty(*req.IconBgClass, "bg-amber-50")
	}
	if req.Tag != nil {
		if *req.Tag == "" {
			item.Tag = nil
		} else {
			item.Tag = req.Tag
		}
	}
	if req.ImageURL != nil {
		if *req.ImageURL == "" {
			item.ImageURL = nil
		} else {
			item.ImageURL = req.ImageURL
		}
	}
	if req.IsAvailable != nil {
		item.IsAvailable = *req.IsAvailable
	}
	if req.SortOrder != nil {
		item.SortOrder = *req.SortOrder
	}
	if req.IsBestSeller != nil {
		item.IsBestSeller = *req.IsBestSeller
	}

	if err := s.repo.UpdateMenuItem(ctx, item); err != nil {
		return nil, err
	}
	return s.repo.FindMenuItemByID(ctx, item.ID)
}

func (s *Service) ToggleMenuAvailability(ctx context.Context, actor *middleware.JWTClaims, itemID uuid.UUID, isAvailable bool) error {
	if _, err := s.loadWritableMenuItem(ctx, actor, itemID); err != nil {
		return err
	}
	return s.repo.ToggleMenuItemAvailability(ctx, itemID, isAvailable)
}

func (s *Service) ToggleMenuBestSeller(ctx context.Context, actor *middleware.JWTClaims, itemID uuid.UUID, isBestSeller bool) error {
	if _, err := s.loadWritableMenuItem(ctx, actor, itemID); err != nil {
		return err
	}
	return s.repo.ToggleMenuItemBestSeller(ctx, itemID, isBestSeller)
}

func (s *Service) ListBestSellers(ctx context.Context, branchID *uuid.UUID) ([]model.MenuItem, error) {
	return s.repo.ListBestSellerMenuItems(ctx, branchID)
}

func (s *Service) DeleteMenuItem(ctx context.Context, actor *middleware.JWTClaims, id uuid.UUID) error {
	if _, err := s.loadWritableMenuItem(ctx, actor, id); err != nil {
		return err
	}
	return s.repo.DeleteMenuItem(ctx, id)
}

// loadWritableMenuItem fetches an item and verifies the caller may modify it.
// Without this a branch admin could edit or delete another outlet's menu just
// by knowing an item id.
func (s *Service) loadWritableMenuItem(ctx context.Context, actor *middleware.JWTClaims, id uuid.UUID) (*model.MenuItem, error) {
	item, err := s.repo.FindMenuItemByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, apperror.ErrNotFound
	}
	if _, err := resolveWritableBranch(actor, item.BranchID); err != nil {
		return nil, err
	}
	return item, nil
}

// resolveWritableBranch returns the branch the caller is allowed to write to.
func resolveWritableBranch(actor *middleware.JWTClaims, requested uuid.UUID) (uuid.UUID, error) {
	if actor == nil {
		return uuid.Nil, apperror.ErrUnauthorized
	}

	switch actor.Role {
	case "owner":
		if requested == uuid.Nil {
			return uuid.Nil, apperror.Invalid("outlet wajib dipilih")
		}
		return requested, nil

	case "branch_admin":
		if actor.BranchID == nil {
			return uuid.Nil, apperror.ErrForbidden
		}
		// A branch admin's own outlet always wins over whatever the client sent.
		if requested != uuid.Nil && requested != *actor.BranchID {
			return uuid.Nil, apperror.ErrForbidden
		}
		return *actor.BranchID, nil

	default:
		return uuid.Nil, apperror.ErrForbidden
	}
}

func (s *Service) assertBranchAndCategoryExist(ctx context.Context, branchID, categoryID uuid.UUID) error {
	branch, err := s.repo.FindBranchByID(ctx, branchID)
	if err != nil {
		return err
	}
	if branch == nil {
		return apperror.Invalid("outlet tidak ditemukan")
	}

	exists, err := s.repo.CategoryExists(ctx, categoryID)
	if err != nil {
		return err
	}
	if !exists {
		return apperror.Invalid("kategori tidak ditemukan")
	}
	return nil
}

func defaultIfEmpty(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

// ---------------------------------------------------------------------
// Order Service (Concurrency & State Machine)
// ---------------------------------------------------------------------
// validTransitions is intentionally compact after payment: an outlet either
// marks the paid order delivered, rejects it, or refunds it through the
// dedicated refund flow.
var validTransitions = map[string][]string{
	"pending":  {"accepted", "rejected", "cancelled"},
	"accepted": {"completed", "rejected", "cancelled"},
}

// statusesCustomerMayCancel: once a barista has started making the drinks or an
// order has been paid, self-service cancellation stops there.
var statusesCustomerMayCancel = map[string]bool{"pending": true}

func (s *Service) CreateOrder(ctx context.Context, userID *uuid.UUID, req *dto.CreateOrderRequest) (*model.Order, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// 1. Branch must exist, be switched on, and be inside its trading hours.
	branch, err := s.repo.FindBranchByID(ctx, req.BranchID)
	if err != nil {
		return nil, err
	}
	if branch == nil {
		return nil, apperror.ErrNotFound
	}
	settings, err := s.settingsFor(ctx, branch.ID)
	if err != nil {
		return nil, err
	}
	if !branch.IsOpen || !IsWithinOperatingHours(settings.OperatingHours, time.Now()) {
		return nil, apperror.ErrStoreClosed
	}
	if req.OrderType == "scheduled" && req.ScheduledAt != nil {
		if !IsWithinOperatingHours(settings.OperatingHours, *req.ScheduledAt) {
			return nil, apperror.Invalid("waktu penjadwalan di luar jam operasional outlet")
		}
	}

	normPhone, err := dto.NormalizeIndonesianPhone(req.CustomerPhone)
	if err != nil {
		return nil, err
	}

	// 2. Price the basket from the database, never from the client. Each item
	//    must belong to this branch, so a menu id copied from another outlet
	//    cannot be ordered at its neighbour's price.
	ids := make([]uuid.UUID, 0, len(req.Items))
	for _, it := range req.Items {
		ids = append(ids, it.MenuItemID)
	}
	menuItems, err := s.repo.FindMenuItemsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}

	subtotal := 0
	orderItems := make([]model.OrderItem, 0, len(req.Items))
	for _, itReq := range req.Items {
		mItem, ok := menuItems[itReq.MenuItemID]
		if !ok || !mItem.IsAvailable {
			return nil, apperror.Invalid("menu yang dipilih sedang tidak tersedia, silakan muat ulang keranjang")
		}
		if mItem.BranchID != branch.ID {
			return nil, apperror.Invalid(fmt.Sprintf("%q tidak tersedia di outlet %s", mItem.Name, branch.Name))
		}

		lineTotal := mItem.Price * itReq.Quantity
		subtotal += lineTotal

		notes := strings.TrimSpace(itReq.Notes)
		menuItemID := mItem.ID
		orderItems = append(orderItems, model.OrderItem{
			MenuItemID: &menuItemID,
			ItemName:   mItem.Name,
			ItemPrice:  mItem.Price,
			ItemIcon:   mItem.Icon,
			Quantity:   itReq.Quantity,
			Notes:      &notes,
			LineTotal:  lineTotal,
		})
	}

	if settings.MinOrderAmount > 0 && subtotal < settings.MinOrderAmount {
		return nil, fmt.Errorf("%w (minimum Rp %s)", apperror.ErrBelowMinimumOrder, formatRupiah(settings.MinOrderAmount))
	}

	// 3. Distance and delivery fee come from the same helpers the quote
	//    endpoint uses, so the customer is charged exactly what they were shown.
	isDelivery := req.OrderType == "delivery" || req.OrderType == "scheduled"
	distanceKm := 0.0

	if isDelivery {
		if req.DeliveryLat == nil || req.DeliveryLon == nil || (*req.DeliveryLat == 0 && *req.DeliveryLon == 0) {
			return nil, apperror.ErrLocationRequired
		}
		if strings.TrimSpace(req.DeliveryAddress) == "" {
			return nil, apperror.Invalid("alamat pengantaran wajib diisi")
		}
		if !IsWithinSoloArea(*req.DeliveryLat, *req.DeliveryLon) {
			return nil, fmt.Errorf("%w (lokasi di luar area layanan Kota Surakarta / Solo Raya)",
				apperror.ErrOutOfDeliveryRange)
		}
		maxRadius := effectiveMaxRadiusKm(settings)
		distanceKm = RoadDistanceKm(*req.DeliveryLat, *req.DeliveryLon, branch.Latitude, branch.Longitude)
		if distanceKm > maxRadius {
			return nil, fmt.Errorf("%w (jarak %.1f km, maksimal %d km)",
				apperror.ErrOutOfDeliveryRange, distanceKm, int(maxRadius))
		}
	}

	deliveryFee := DeliveryFee(settings, distanceKm, subtotal, req.OrderType)
	var courierCompanyPtr, courierTypePtr, courierNamePtr *string
	isCourierCOD := false
	if isDelivery && s.biteship.Enabled() {
		requestedCOD := strings.EqualFold(strings.TrimSpace(req.CourierType), "cod")
		cCompany := strings.ToLower(strings.TrimSpace(req.CourierCompany))
		if cCompany == "" {
			cCompany = "gojek"
		}
		if !requestedCOD && !IsSupportedInstantCourier(cCompany) {
			return nil, apperror.Invalid("kurir pengiriman harus GoSend atau Grab")
		}

		if requestedCOD {
			isCourierCOD = true
		} else {
			cType := "instant"
			cName := CourierDisplayName(cCompany)
			courierCompanyPtr = &cCompany
			courierTypePtr = &cType
			courierNamePtr = &cName

			if s.biteship.Enabled() {
				rateItems := make([]BiteshipRateItem, 0, len(orderItems))
				for _, oi := range orderItems {
					rateItems = append(rateItems, BiteshipRateItem{
						Name:     oi.ItemName,
						Value:    oi.ItemPrice,
						Quantity: oi.Quantity,
						Weight:   300,
					})
				}
				opts, rateErr := s.biteship.GetInstantRates(ctx, branch.Latitude, branch.Longitude, *req.DeliveryLat, *req.DeliveryLon, rateItems)
				if rateErr != nil {
					slog.ErrorContext(ctx, "biteship checkout rate error; falling back to COD shipping", "branch", branch.Slug, "err", rateErr)
					s.notifyBiteshipOutage(
						ctx,
						"biteship:checkout_rate_failed",
						"⚠️ Gangguan Ongkir Biteship (Checkout)",
						fmt.Sprintf("Biteship gagal memproses ongkir saat customer checkout di %s (%s): %v\n\nPesanan tetap dilanjutkan dengan ongkir ditanggung customer dan dibayarkan langsung (COD).", branch.Name, branch.Slug, rateErr),
						[]uuid.UUID{branch.ID},
					)
					isCourierCOD = true
				} else if len(opts) == 0 {
					slog.WarnContext(ctx, "biteship checkout returned no instant couriers; falling back to COD shipping", "branch", branch.Slug)
					isCourierCOD = true
				} else {
					matchedPrice := -1
					for _, opt := range opts {
						if opt.Company == cCompany {
							matchedPrice = opt.Price
							break
						}
					}
					if matchedPrice < 0 {
						return nil, apperror.Invalid(fmt.Sprintf("layanan %s sedang tidak tersedia untuk alamat ini, silakan pilih kurir lain", cName))
					}
					deliveryFee = matchedPrice
				}
			}
		}
	}

	if isCourierCOD {
		deliveryFee = 0
		courierCompanyPtr = nil
		codType := "cod"
		codName := "Ongkir COD (Ditanggung Customer)"
		courierTypePtr = &codType
		courierNamePtr = &codName
	}

	// 4. Promo validity, expiry and redemption cap are all enforced here; the
	//    client-side discount is never trusted.
	discount := 0
	promoCode := strings.ToUpper(strings.TrimSpace(req.PromoCode))
	if promoCode != "" {
		promo, err := s.repo.FindPromoByCode(ctx, promoCode)
		if err != nil {
			return nil, err
		}
		if promo == nil || !promo.Redeemable(time.Now()) || subtotal < promo.MinSpend {
			return nil, apperror.ErrInvalidPromo
		}
		switch promo.Type {
		case "fixed":
			discount = promo.DiscountAmount
		case "free_delivery":
			discount = deliveryFee
		}
		if discount > subtotal+deliveryFee {
			discount = subtotal + deliveryFee
		}
	}

	grandTotal := subtotal + deliveryFee + settings.ServiceFee - discount
	if grandTotal < 0 {
		grandTotal = 0
	}

	// 5. Persist atomically.
	tx, err := s.repo.DB().Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	orderNumber, err := s.repo.NextOrderNumber(ctx, tx, branch.Slug)
	if err != nil {
		return nil, err
	}

	deliveryAddress := strings.TrimSpace(req.DeliveryAddress)
	deliveryNotes := strings.TrimSpace(req.DeliveryNotes)
	if isCourierCOD {
		const codNote = "[Catatan Ongkir: Ongkir tetap ditanggung customer dan dibayarkan langsung ke kurir (COD)]"
		if deliveryNotes == "" {
			deliveryNotes = codNote
		} else {
			deliveryNotes = deliveryNotes + "\n" + codNote
		}
	}

	var addrPtr *string
	var latPtr, lonPtr *float64
	if isDelivery {
		addrPtr = &deliveryAddress
		latPtr = req.DeliveryLat
		lonPtr = req.DeliveryLon
	}

	var utmSourcePtr, utmMediumPtr, utmCampaignPtr *string
	if req.UTMSource != "" {
		utmSourcePtr = &req.UTMSource
	}
	if req.UTMMedium != "" {
		utmMediumPtr = &req.UTMMedium
	}
	if req.UTMCampaign != "" {
		utmCampaignPtr = &req.UTMCampaign
	}

	order := &model.Order{
		OrderNumber:        orderNumber,
		UserID:             userID,
		BranchID:           branch.ID,
		OrderType:          req.OrderType,
		Status:             "pending",
		CustomerName:       strings.TrimSpace(req.CustomerName),
		CustomerPhone:      normPhone,
		DeliveryAddress:    addrPtr,
		DeliveryNotes:      &deliveryNotes,
		DeliveryLat:        latPtr,
		DeliveryLon:        lonPtr,
		DeliveryDistanceKm: distanceKm,
		Subtotal:           subtotal,
		DeliveryFee:        deliveryFee,
		ServiceFee:         settings.ServiceFee,
		Discount:           discount,
		GrandTotal:         grandTotal,
		ScheduledAt:        req.ScheduledAt,
		CourierCompany:     courierCompanyPtr,
		CourierType:        courierTypePtr,
		CourierName:        courierNamePtr,
		UTMSource:          utmSourcePtr,
		UTMMedium:          utmMediumPtr,
		UTMCampaign:        utmCampaignPtr,
		Items:              orderItems,
	}
	if promoCode != "" {
		order.PromoCode = &promoCode
	}

	if err := s.repo.CreateOrder(ctx, tx, order); err != nil {
		return nil, err
	}
	if promoCode != "" {
		if err := s.repo.IncrementPromoRedemption(ctx, tx, promoCode); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	order.Branch = branch
	slog.InfoContext(ctx, "order created",
		"order_id", order.ID,
		"order_number", order.OrderNumber,
		"branch_slug", branch.Slug,
		"order_type", order.OrderType,
		"grand_total", order.GrandTotal,
		"courier_type", order.CourierType,
	)

	// Do not notify admin rooms yet — the order enters the admin system with
	// notifications only after the customer completes payment.
	return order, nil
}

// formatRupiah renders an amount with Indonesian thousands separators for use
// inside error messages shown to the customer.
func formatRupiah(v int) string {
	str := strconv.Itoa(v)
	neg := ""
	if strings.HasPrefix(str, "-") {
		neg, str = "-", str[1:]
	}

	var out []byte
	for i, c := range []byte(str) {
		if i > 0 && (len(str)-i)%3 == 0 {
			out = append(out, '.')
		}
		out = append(out, c)
	}
	return neg + string(out)
}

func (s *Service) GetOrder(ctx context.Context, id uuid.UUID) (*model.Order, error) {
	order, err := s.repo.FindOrderByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if order == nil {
		return nil, apperror.ErrNotFound
	}
	return order, nil
}

func (s *Service) ListOrders(ctx context.Context, branchID *uuid.UUID, status, orderType, search string, dateFrom, dateTo *time.Time, includeActive bool, limit, offset int) ([]model.Order, int, error) {
	return s.repo.ListOrders(ctx, branchID, status, orderType, search, dateFrom, dateTo, includeActive, limit, offset)
}

func (s *Service) CountOrdersByStatus(ctx context.Context, branchID *uuid.UUID, orderType string, dateFrom, dateTo *time.Time, includeActive bool) (map[string]int, error) {
	return s.repo.CountOrdersByStatus(ctx, branchID, orderType, dateFrom, dateTo, includeActive)
}

// ListOrdersForCustomer returns the signed-in customer's own order history.
func (s *Service) ListOrdersForCustomer(ctx context.Context, userID uuid.UUID, limit, offset int) ([]model.Order, int, error) {
	return s.repo.ListOrdersForCustomer(ctx, userID, limit, offset)
}

func (s *Service) UpdateOrderStatus(ctx context.Context, orderID uuid.UUID, newStatus string, reason string, expectedVersion int) (*model.Order, error) {
	order, err := s.repo.FindOrderByID(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if order == nil {
		return nil, apperror.ErrNotFound
	}

	if !isValidTransition(order.Status, newStatus) {
		return nil, fmt.Errorf("%w: %s -> %s", apperror.ErrInvalidStatusTransition, order.Status, newStatus)
	}
	if newStatus == "rejected" && strings.TrimSpace(reason) == "" {
		return nil, apperror.Invalid("alasan penolakan wajib diisi")
	}
	tx, err := s.repo.DB().Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := s.repo.UpdateOrderStatus(ctx, tx, orderID, newStatus, reason, expectedVersion); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	// Close the payment side too, so a Snap page the customer still has open
	// cannot take money for an order that is now dead. If it slips through
	// anyway, the settlement notification triggers an automatic refund.
	if (newStatus == "cancelled" || newStatus == "rejected") && order.Payment != nil && order.Payment.Status == "pending" {
		if err := s.expireMidtransSession(ctx, order.Payment.MidtransOrderID); err != nil {
			slog.WarnContext(ctx, "could not expire midtrans session for closed order",
				"order_id", orderID, "midtrans_order_id", order.Payment.MidtransOrderID, "err", err)
		}
	}

	updated, err := s.repo.FindOrderByID(ctx, orderID)
	if err != nil || updated == nil {
		// The write succeeded; failing to re-read it must not look like a failure.
		slog.WarnContext(ctx, "could not re-read order after status update", "order_id", orderID, "err", err)
		updated = order
		updated.Status = newStatus
	}

	slog.InfoContext(ctx, "order status updated",
		"order_id", orderID, "order_number", updated.OrderNumber, "from", order.Status, "to", newStatus)
	s.broadcastStatus(updated, "")
	return updated, nil
}

// DispatchCourier books an instant courier (GoSend or Grab) via Biteship for a
// paid delivery order and moves an accepted order to completed (Sedang diantar).
func (s *Service) DispatchCourier(ctx context.Context, orderID uuid.UUID, courierCompany string, expectedBranchID *uuid.UUID, expectedVersion int) (*model.Order, error) {
	if !s.biteship.Enabled() {
		return nil, apperror.Invalid("layanan kurir Biteship sedang dinonaktifkan")
	}

	order, err := s.repo.FindOrderByID(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if order == nil {
		return nil, apperror.ErrNotFound
	}
	if expectedBranchID != nil && *expectedBranchID != uuid.Nil && *expectedBranchID != order.BranchID {
		return nil, apperror.Conflict("cabang pesanan tidak sesuai dengan cabang yang dipilih — batal memanggil kurir untuk mencegah salah alamat pickup")
	}
	if order.OrderType == "pickup" {
		return nil, apperror.Invalid("pesanan ambil di cabang tidak membutuhkan kurir")
	}
	if order.Status == "pending" {
		return nil, apperror.Invalid("pesanan belum dibayar")
	}
	if order.Status == "cancelled" || order.Status == "rejected" || order.Status == "refunded" {
		return nil, apperror.Invalid("pesanan sudah ditutup dan tidak dapat dipanggilkan kurir")
	}
	if order.DeliveryLat == nil || order.DeliveryLon == nil || order.DeliveryAddress == nil ||
		strings.TrimSpace(*order.DeliveryAddress) == "" || (*order.DeliveryLat == 0 && *order.DeliveryLon == 0) {
		return nil, apperror.Invalid("koordinat atau alamat pengantaran tidak lengkap")
	}

	if order.BiteshipOrderID != nil && *order.BiteshipOrderID != "" {
		bs := ""
		if order.BiteshipStatus != nil {
			bs = *order.BiteshipStatus
		}
		if !IsBiteshipRedispatchable(bs) {
			return nil, apperror.Conflict("kurir Biteship sudah dipanggil untuk pesanan ini")
		}
	}

	company := strings.ToLower(strings.TrimSpace(courierCompany))
	if company == "" && order.CourierCompany != nil {
		company = strings.ToLower(strings.TrimSpace(*order.CourierCompany))
	}
	if company == "" {
		company = "gojek"
	}
	if !IsSupportedInstantCourier(company) {
		return nil, apperror.Invalid("kurir pengiriman harus GoSend atau Grab")
	}

	branch, err := s.repo.FindBranchByID(ctx, order.BranchID)
	if err != nil {
		return nil, err
	}
	if branch == nil {
		return nil, apperror.ErrNotFound
	}
	originAddr := strings.TrimSpace(branch.Address)
	if originAddr == "" || (branch.Latitude == 0 && branch.Longitude == 0) || !IsWithinSoloArea(branch.Latitude, branch.Longitude) {
		return nil, apperror.Invalid("alamat atau koordinat cabang pickup belum valid")
	}
	destAddr := strings.TrimSpace(*order.DeliveryAddress)
	if !IsWithinSoloArea(*order.DeliveryLat, *order.DeliveryLon) {
		return nil, apperror.Invalid("koordinat tujuan berada di luar area layanan Solo Raya")
	}

	originPhone := sanitizePhoneForBiteship(branch.WhatsappNumber)
	if originPhone == "" {
		originPhone = sanitizePhoneForBiteship(branch.Phone)
	}
	if originPhone == "" {
		return nil, apperror.Invalid("nomor kontak outlet belum diatur")
	}
	destPhone := sanitizePhoneForBiteship(order.CustomerPhone)
	if destPhone == "" {
		destPhone = order.CustomerPhone
	}

	destNote := ""
	if order.DeliveryNotes != nil {
		destNote = *order.DeliveryNotes
	}

	items := make([]BiteshipRateItem, 0, len(order.Items))
	for _, it := range order.Items {
		items = append(items, BiteshipRateItem{
			Name:     it.ItemName,
			Value:    it.ItemPrice,
			Quantity: it.Quantity,
			Weight:   300,
		})
	}
	if len(items) == 0 {
		items = []BiteshipRateItem{{
			Name:     "Pesanan " + order.OrderNumber,
			Value:    order.Subtotal,
			Quantity: 1,
			Weight:   500,
		}}
	}

	bReq := &BiteshipCreateOrderRequest{
		OriginContactName:       branch.Name,
		OriginContactPhone:      originPhone,
		OriginAddress:           originAddr,
		OriginNote:              fmt.Sprintf("Outlet %s | %s", branch.Name, order.OrderNumber),
		OriginCoordinate:        BiteshipCoordinate{Latitude: branch.Latitude, Longitude: branch.Longitude},
		DestinationContactName:  order.CustomerName,
		DestinationContactPhone: destPhone,
		DestinationAddress:      destAddr,
		DestinationNote:         destNote,
		DestinationCoordinate:   BiteshipCoordinate{Latitude: *order.DeliveryLat, Longitude: *order.DeliveryLon},
		CourierCompany:          company,
		CourierType:             "instant",
		DeliveryType:            "now",
		ReferenceID:             order.OrderNumber,
		Items:                   items,
	}

	bResp, err := s.biteship.CreateOrder(ctx, bReq)
	if err != nil {
		slog.ErrorContext(ctx, "biteship courier dispatch failed",
			"order_id", orderID, "order_number", order.OrderNumber,
			"branch", branch.Slug, "courier", company, "err", err)
		s.notifyBiteshipOutage(
			ctx,
			"biteship:dispatch_failed",
			"⚠️ Gangguan Pemanggilan Kurir Biteship",
			fmt.Sprintf("Gagal memanggil kurir Biteship untuk pesanan %s (%s): %v", order.OrderNumber, branch.Name, err),
			[]uuid.UUID{branch.ID},
		)
		return nil, apperror.Invalid(fmt.Sprintf("gagal memanggil kurir Biteship: %v", err))
	}

	versionToUse := expectedVersion
	if versionToUse <= 0 {
		versionToUse = order.Version
	}

	tx, err := s.repo.DB().Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	cName := CourierDisplayName(company)
	if err := s.repo.SaveOrderCourierDispatch(
		ctx, tx, order.ID,
		company, "instant", cName,
		bResp.ID, bResp.Courier.TrackingID, bResp.Courier.WaybillID, bResp.Courier.Link, bResp.Status,
		versionToUse,
	); err != nil {
		return nil, err
	}

	if order.Status == "accepted" {
		if err := s.repo.UpdateOrderStatus(ctx, tx, order.ID, "completed", "", versionToUse+1); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	updated, err := s.repo.FindOrderByID(ctx, orderID)
	if err != nil || updated == nil {
		return order, nil
	}

	slog.InfoContext(ctx, "biteship courier dispatched",
		"order_id", orderID, "order_number", updated.OrderNumber,
		"branch_id", branch.ID, "branch_slug", branch.Slug, "branch_name", branch.Name,
		"origin_address", originAddr, "origin_lat", branch.Latitude, "origin_lon", branch.Longitude,
		"dest_address", destAddr, "dest_lat", *order.DeliveryLat, "dest_lon", *order.DeliveryLon,
		"courier", company, "biteship_order_id", bResp.ID, "waybill", bResp.Courier.WaybillID)
	s.broadcastStatus(updated, fmt.Sprintf("Kurir %s berhasil dipanggil.", cName))
	return updated, nil
}

// HandleBiteshipWebhook processes status, waybill, and driver updates pushed
// by Biteship and broadcasts live changes over WebSocket.
func (s *Service) HandleBiteshipWebhook(ctx context.Context, payload map[string]any) error {
	if !s.biteship.Enabled() {
		return nil
	}
	if len(payload) == 0 {
		return nil
	}
	biteshipOrderID, _ := payload["order_id"].(string)
	biteshipOrderID = strings.TrimSpace(biteshipOrderID)
	if biteshipOrderID == "" {
		return nil
	}

	order, err := s.repo.FindOrderByBiteshipOrderID(ctx, biteshipOrderID)
	if err != nil {
		return err
	}
	if order == nil {
		slog.InfoContext(ctx, "biteship webhook for unknown order ignored", "biteship_order_id", biteshipOrderID)
		return nil
	}

	strField := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}

	bStatus := strings.ToLower(strField(payload, "status"))
	trackingID := strField(payload, "courier_tracking_id")
	waybillID := strField(payload, "courier_waybill_id")
	trackingURL := strField(payload, "courier_link")
	driverName := strField(payload, "courier_driver_name", "driver_name")
	driverPhone := strField(payload, "courier_driver_phone", "driver_phone")
	driverPlate := strField(payload, "courier_driver_plate_number", "driver_plate_number")
	driverPhoto := strField(payload, "courier_driver_photo_url", "driver_photo_url")

	if courierObj, ok := payload["courier"].(map[string]any); ok {
		if trackingID == "" {
			trackingID = strField(courierObj, "tracking_id")
		}
		if waybillID == "" {
			waybillID = strField(courierObj, "waybill_id")
		}
		if trackingURL == "" {
			trackingURL = strField(courierObj, "link")
		}
		if driverName == "" {
			driverName = strField(courierObj, "driver_name", "name")
		}
		if driverPhone == "" {
			driverPhone = strField(courierObj, "driver_phone", "phone")
		}
		if driverPlate == "" {
			driverPlate = strField(courierObj, "driver_plate_number")
		}
		if driverPhoto == "" {
			driverPhoto = strField(courierObj, "driver_photo_url")
		}
	}

	// Enrich driver info from Biteship GET /v1/orders/{id} when webhook omits it.
	if s.biteship.Enabled() && driverName == "" && ShouldFetchBiteshipDriverInfo(bStatus) {
		detail, gErr := s.biteship.GetOrder(ctx, biteshipOrderID)
		if gErr != nil {
			slog.WarnContext(ctx, "biteship get order enrichment failed", "order_id", order.ID, "biteship_order_id", biteshipOrderID, "err", gErr)
		} else if detail != nil {
			if trackingID == "" {
				trackingID = strings.TrimSpace(detail.Courier.TrackingID)
			}
			if waybillID == "" {
				waybillID = strings.TrimSpace(detail.Courier.WaybillID)
			}
			if trackingURL == "" {
				trackingURL = strings.TrimSpace(detail.Courier.Link)
			}
			if detail.Courier.DriverName != nil && strings.TrimSpace(*detail.Courier.DriverName) != "" {
				driverName = strings.TrimSpace(*detail.Courier.DriverName)
			} else if detail.Courier.Name != nil && strings.TrimSpace(*detail.Courier.Name) != "" {
				driverName = strings.TrimSpace(*detail.Courier.Name)
			}
			if detail.Courier.DriverPhone != nil && strings.TrimSpace(*detail.Courier.DriverPhone) != "" {
				driverPhone = strings.TrimSpace(*detail.Courier.DriverPhone)
			} else if detail.Courier.Phone != nil && strings.TrimSpace(*detail.Courier.Phone) != "" {
				driverPhone = strings.TrimSpace(*detail.Courier.Phone)
			}
			if detail.Courier.DriverPlateNumber != nil {
				driverPlate = strings.TrimSpace(*detail.Courier.DriverPlateNumber)
			}
			if detail.Courier.DriverPhotoURL != nil {
				driverPhoto = strings.TrimSpace(*detail.Courier.DriverPhotoURL)
			}
		}
	}

	if err := s.repo.UpdateOrderCourierWebhook(ctx, order.ID, bStatus, trackingID, waybillID, trackingURL, driverName, driverPhone, driverPlate, driverPhoto); err != nil {
		return err
	}

	slog.InfoContext(ctx, "biteship webhook processed",
		"order_id", order.ID,
		"order_number", order.OrderNumber,
		"biteship_order_id", biteshipOrderID,
		"biteship_status", bStatus,
	)

	updated, err := s.repo.FindOrderByID(ctx, order.ID)
	if err == nil && updated != nil {
		s.broadcastStatus(updated, "")
	}
	return nil
}

func (s *Service) SubmitOrderFeedback(ctx context.Context, orderID uuid.UUID, req *dto.OrderFeedbackRequest) (*model.OrderFeedback, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	order, err := s.repo.FindOrderByID(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if order == nil {
		return nil, apperror.ErrNotFound
	}
	if order.Status != "completed" {
		return nil, apperror.Invalid("feedback dapat diberikan setelah pesanan selesai")
	}

	var modelItems []model.OrderItemFeedback
	for _, it := range req.ItemsFeedback {
		var reasonPtr *string
		trimmed := strings.TrimSpace(it.Reason)
		if trimmed != "" {
			reasonPtr = &trimmed
		}
		modelItems = append(modelItems, model.OrderItemFeedback{
			OrderItemID: it.OrderItemID,
			MenuItemID:  it.MenuItemID,
			ItemName:    it.ItemName,
			Rating:      it.Rating,
			Reason:      reasonPtr,
		})
	}

	return s.repo.UpsertOrderFeedback(
		ctx,
		orderID,
		req.Rating,
		req.RestoRating,
		req.AppRating,
		req.RestoReason,
		req.AppReason,
		req.Comment,
		modelItems,
	)
}

func (s *Service) ListOrderFeedbackAdmin(
	ctx context.Context,
	branchID *uuid.UUID,
	rating *int,
	search string,
	limit, offset int,
) (*dto.FeedbackListResponse, error) {
	items, total, err := s.repo.ListOrderFeedbackAdmin(ctx, branchID, rating, search, limit, offset)
	if err != nil {
		return nil, err
	}
	totalPages := 0
	if limit > 0 {
		totalPages = (total + limit - 1) / limit
	}
	page := 1
	if limit > 0 {
		page = (offset / limit) + 1
	}
	return &dto.FeedbackListResponse{
		Items:      items,
		Total:      total,
		Page:       page,
		Limit:      limit,
		TotalPages: totalPages,
	}, nil
}

func (s *Service) GetFeedbackAnalytics(ctx context.Context, branchID *uuid.UUID) (*dto.FeedbackAnalytics, error) {
	return s.repo.GetFeedbackAnalytics(ctx, branchID)
}

func (s *Service) GenerateFeedbackAISummary(ctx context.Context, branchID *uuid.UUID) (*dto.FeedbackAISummaryResponse, error) {
	analytics, err := s.repo.GetFeedbackAnalytics(ctx, branchID)
	if err != nil {
		return nil, err
	}

	branchName := "Semua Cabang (Mareme Group)"
	if branchID != nil {
		branch, err := s.repo.FindBranchByID(ctx, *branchID)
		if err != nil {
			return nil, err
		}
		if branch == nil {
			return nil, apperror.ErrNotFound
		}
		branchName = branch.Name
	}

	recentReviews, err := s.repo.GetRecentFeedbackForAI(ctx, branchID, 25)
	if err != nil {
		return nil, err
	}

	return s.gemini.GenerateFeedbackSummary(ctx, branchName, analytics, recentReviews)
}

func isValidTransition(from, to string) bool {
	for _, allowed := range validTransitions[from] {
		if allowed == to {
			return true
		}
	}
	return false
}

const biteshipAlertCooldown = 5 * time.Minute

// notifyBiteshipOutage broadcasts a deduplicated live system_alert to admin/owner
// sockets when Biteship fails (external notifications are handled by log monitoring).
func (s *Service) notifyBiteshipOutage(ctx context.Context, key, title, details string, branchIDs []uuid.UUID) {
	if s.hub == nil {
		return
	}
	s.alertMu.Lock()
	if s.lastAlertAt == nil {
		s.lastAlertAt = make(map[string]time.Time)
	}
	now := time.Now()
	shouldBroadcast := true
	if prev, ok := s.lastAlertAt[key]; ok && now.Sub(prev) < biteshipAlertCooldown {
		shouldBroadcast = false
	} else {
		s.lastAlertAt[key] = now
	}
	s.alertMu.Unlock()

	if !shouldBroadcast {
		slog.DebugContext(ctx, "biteship system_alert ws broadcast suppressed by cooldown", "key", key)
		return
	}

	payload := map[string]any{
		"key":       key,
		"severity":  "error",
		"title":     title,
		"message":   details,
		"timestamp": now.Format(time.RFC3339),
	}
	s.hub.Broadcast(ws.RoomOwner, "system_alert", payload)
	seen := make(map[uuid.UUID]struct{}, len(branchIDs))
	for _, bid := range branchIDs {
		if bid == uuid.Nil {
			continue
		}
		if _, dup := seen[bid]; dup {
			continue
		}
		seen[bid] = struct{}{}
		s.hub.Broadcast(ws.RoomBranchPfx+bid.String(), "system_alert", payload)
	}
}

// broadcastStatus notifies the one customer tracking this order plus the staff
// rooms that are allowed to see it.
func (s *Service) broadcastStatus(order *model.Order, message string) {
	payload := map[string]any{
		"order_id":     order.ID,
		"order_number": order.OrderNumber,
		"status":       order.Status,
		"version":      order.Version,
	}
	if message != "" {
		payload["message"] = message
	}
	if order.RejectionReason != nil && *order.RejectionReason != "" {
		payload["rejection_reason"] = *order.RejectionReason
	}
	if order.CourierCompany != nil {
		payload["courier_company"] = *order.CourierCompany
	}
	if order.CourierType != nil {
		payload["courier_type"] = *order.CourierType
	}
	if order.CourierName != nil {
		payload["courier_name"] = *order.CourierName
	}
	if order.BiteshipOrderID != nil {
		payload["biteship_order_id"] = *order.BiteshipOrderID
	}
	if order.BiteshipTrackingID != nil {
		payload["biteship_tracking_id"] = *order.BiteshipTrackingID
	}
	if order.BiteshipWaybillID != nil {
		payload["biteship_waybill_id"] = *order.BiteshipWaybillID
	}
	if order.BiteshipTrackingURL != nil {
		payload["biteship_tracking_url"] = *order.BiteshipTrackingURL
	}
	if order.BiteshipStatus != nil {
		payload["biteship_status"] = *order.BiteshipStatus
	}
	if order.DriverName != nil {
		payload["driver_name"] = *order.DriverName
	}
	if order.DriverPhone != nil {
		payload["driver_phone"] = *order.DriverPhone
	}
	if order.DriverPlate != nil {
		payload["driver_plate"] = *order.DriverPlate
	}
	if order.DriverPhotoURL != nil {
		payload["driver_photo_url"] = *order.DriverPhotoURL
	}
	if order.CourierDispatchedAt != nil {
		payload["courier_dispatched_at"] = order.CourierDispatchedAt
	}

	s.hub.Broadcast(ws.OrderRoom(order.ID), "status_updated", payload)
	s.hub.Broadcast(ws.BranchRoom(order.BranchID), "status_updated", payload)
	s.hub.Broadcast(ws.RoomOwner, "status_updated", payload)
}

// CancelOrder is the customer-facing cancellation. Only unpaid pending orders
// may be cancelled by the customer; staff cancel through UpdateOrderStatus.
func (s *Service) CancelOrder(ctx context.Context, orderID uuid.UUID) (*model.Order, error) {
	order, err := s.repo.FindOrderByID(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if order == nil {
		return nil, apperror.ErrNotFound
	}

	if order.Status == "cancelled" {
		return order, nil
	}

	// Only pending, unpaid orders may be cancelled by the customer.
	if !statusesCustomerMayCancel[order.Status] {
		return nil, apperror.Invalid("pesanan sudah diproses dan tidak dapat dibatalkan sendiri, silakan hubungi outlet")
	}

	// A paid order must be refunded through the payment gateway rather than
	// silently cancelled here.
	if order.Payment != nil && order.Payment.Status == "settlement" {
		return nil, apperror.Invalid("pesanan sudah dibayar, silakan hubungi outlet untuk pengembalian dana")
	}

	return s.UpdateOrderStatus(ctx, orderID, "cancelled", "Dibatalkan oleh pelanggan", order.Version)
}

// AcknowledgeOrders clears the admin's unread-order badge.
func (s *Service) AcknowledgeOrders(ctx context.Context, branchID *uuid.UUID, orderIDs []uuid.UUID, userID uuid.UUID) (int, error) {
	return s.repo.AcknowledgeOrders(ctx, branchID, orderIDs, userID)
}

func (s *Service) CountUnacknowledgedOrders(ctx context.Context, branchID *uuid.UUID) (int, error) {
	return s.repo.CountUnacknowledgedOrders(ctx, branchID)
}

// ---------------------------------------------------------------------
// Payment Service (Midtrans Integration + Double Payment Guard)
// ---------------------------------------------------------------------

// isReusableIdempotentPayment reports whether a stored payment row can still be
// safely returned on an idempotency replay. Expired or cancelled Snap sessions
// must NOT be returned verbatim, otherwise retries hand back a dead link.
func isReusableIdempotentPayment(p *model.Payment, now time.Time) bool {
	if p == nil {
		return false
	}
	if p.Status == "settlement" {
		return true
	}
	return p.Status == "pending" && now.Before(p.ExpiresAt)
}

func (s *Service) CreatePayment(ctx context.Context, req *dto.CreatePaymentRequest) (*model.Payment, error) {
	switch req.PaymentMethod {
	case "qris", "gopay", "shopeepay", "snap", "midtrans", "":
	default:
		return nil, apperror.Invalid("metode pembayaran tidak didukung")
	}
	if req.PaymentMethod == "" {
		req.PaymentMethod = "snap"
	}

	// Replaying the same Idempotency-Key returns the original payment only if
	// it is settled or still an active (unexpired) session on a pending order.
	// Expired/cancelled attempts fall through so a fresh Snap session is created.
	existing, err := s.repo.FindPaymentByIdempotencyKey(ctx, req.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.OrderID != req.OrderID {
			return nil, apperror.Conflict("Idempotency-Key sudah dipakai untuk pesanan lain")
		}
		if existing.Status == "settlement" {
			return existing, nil
		}
		if isReusableIdempotentPayment(existing, time.Now()) {
			order, oErr := s.repo.FindOrderByID(ctx, req.OrderID)
			if oErr != nil {
				return nil, oErr
			}
			if order != nil && order.Status == "pending" {
				return existing, nil
			}
		}
	}

	tx, err := s.repo.DB().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialise concurrent pay attempts for this order. The lock is held across
	// the Snap call on purpose: it is what stops two sessions being opened.
	lockKey := orderLockKey(req.OrderID)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", lockKey); err != nil {
		return nil, err
	}

	// Re-check idempotency key after acquiring lock to handle concurrent races.
	existing, err = s.repo.FindPaymentByIdempotencyKey(ctx, req.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.OrderID != req.OrderID {
			return nil, apperror.Conflict("Idempotency-Key sudah dipakai untuk pesanan lain")
		}
		if existing.Status == "settlement" {
			return existing, nil
		}
	}

	order, err := s.repo.FindOrderByID(ctx, req.OrderID)
	if err != nil {
		return nil, err
	}
	if order == nil {
		return nil, apperror.ErrNotFound
	}
	if order.Status != "pending" {
		return nil, apperror.ErrOrderNotPayable
	}
	if existing != nil && isReusableIdempotentPayment(existing, time.Now()) {
		return existing, nil
	}

	// Guard: prevent opening or reusing a payment session if a delivery or
	// scheduled order is out of range (outside Solo Raya or > branch max radius).
	if order.OrderType == "delivery" || order.OrderType == "scheduled" {
		if order.DeliveryLat == nil || order.DeliveryLon == nil || (*order.DeliveryLat == 0 && *order.DeliveryLon == 0) {
			return nil, apperror.ErrLocationRequired
		}
		if !IsWithinSoloArea(*order.DeliveryLat, *order.DeliveryLon) {
			return nil, fmt.Errorf("%w (lokasi di luar area layanan Kota Surakarta / Solo Raya)",
				apperror.ErrOutOfDeliveryRange)
		}
		branch, bErr := s.repo.FindBranchByID(ctx, order.BranchID)
		if bErr != nil {
			return nil, bErr
		}
		if branch == nil {
			return nil, apperror.ErrNotFound
		}
		settings, err := s.settingsFor(ctx, branch.ID)
		if err != nil {
			return nil, err
		}
		maxRadius := effectiveMaxRadiusKm(settings)
		distanceKm := RoadDistanceKm(*order.DeliveryLat, *order.DeliveryLon, branch.Latitude, branch.Longitude)
		if distanceKm > maxRadius {
			return nil, fmt.Errorf("%w (jarak %.1f km, maksimal %d km)",
				apperror.ErrOutOfDeliveryRange, distanceKm, int(maxRadius))
		}
	}

	// Guard: strictly verify server-side amount from stored order items + fees
	// before generating the Snap session (client never supplies payment amounts).
	if len(order.Items) == 0 {
		return nil, apperror.Invalid("keranjang pesanan kosong")
	}
	computedSubtotal := 0
	for _, it := range order.Items {
		computedSubtotal += it.ItemPrice * it.Quantity
	}
	computedGrandTotal := computedSubtotal + order.DeliveryFee + order.ServiceFee - order.Discount
	if computedGrandTotal < 0 {
		computedGrandTotal = 0
	}
	if computedGrandTotal <= 0 || order.GrandTotal != computedGrandTotal {
		return nil, apperror.Invalid("nominal pembayaran pesanan tidak valid")
	}

	existingP, err := s.repo.FindPaymentByOrderID(ctx, req.OrderID)
	if err != nil {
		return nil, err
	}
	if existingP != nil {
		if existingP.Status == "settlement" {
			return nil, apperror.ErrOrderAlreadyPaid
		}
		// An unexpired pending attempt is reusable: hand back the same Snap
		// session instead of opening a second one.
		if existingP.Status == "pending" && time.Now().Before(existingP.ExpiresAt) && existingP.Amount == computedGrandTotal {
			return existingP, nil
		}
	}

	// Midtrans never lets an order_id be reused, even after expiry, and
	// payments.order_id is unique. The first attempt uses the plain order
	// number; a retry gets a fresh gateway id and takes over the same row.
	midtransOrderID := order.OrderNumber
	if existingP != nil {
		if err := s.retirePaymentAttempt(ctx, existingP); err != nil {
			return nil, err
		}
		midtransOrderID = retryMidtransOrderID(order.OrderNumber)
	}

	expiresAt := time.Now().Add(paymentWindow)

	snapReq := &snap.Request{
		TransactionDetails: midtrans.TransactionDetails{
			OrderID:  midtransOrderID,
			GrossAmt: int64(computedGrandTotal),
		},
		CustomerDetail: &midtrans.CustomerDetails{
			FName: order.CustomerName,
			Phone: order.CustomerPhone,
		},
		Items: snapItems(order),
		Expiry: &snap.ExpiryDetails{
			Unit:     "minute",
			Duration: int64(paymentWindow / time.Minute),
		},
		Callbacks: &snap.Callbacks{
			Finish: s.cfg.CustomerURL + "/order-success/" + order.ID.String(),
		},
	}

	snapResp, snapErr := s.snapClient.CreateTransaction(snapReq)
	if snapErr != nil {
		// Never fabricate a session: report the failure so the customer does not
		// see "payment created" for a transaction that does not exist.
		slog.ErrorContext(ctx, "midtrans snap transaction failed",
			"order_number", order.OrderNumber,
			"status_code", snapErr.StatusCode,
			"message", snapErr.Message,
		)
		return nil, fmt.Errorf("%w", apperror.ErrMidtransFailed)
	}
	if snapResp == nil || snapResp.Token == "" || snapResp.RedirectURL == "" {
		slog.ErrorContext(ctx, "midtrans returned an empty snap session", "order_number", order.OrderNumber)
		return nil, apperror.ErrMidtransFailed
	}

	snapToken := snapResp.Token
	redirectURL := snapResp.RedirectURL

	payment := &model.Payment{
		OrderID:         order.ID,
		MidtransOrderID: midtransOrderID,
		PaymentMethod:   req.PaymentMethod,
		PaymentType:     req.PaymentMethod,
		Status:          "pending",
		Amount:          order.GrandTotal,
		IdempotencyKey:  req.IdempotencyKey,
		SnapToken:       &snapToken,
		SnapRedirectURL: &redirectURL,
		ExpiresAt:       expiresAt,
	}

	if existingP != nil {
		err = s.repo.ReplacePayment(ctx, tx, payment)
	} else {
		err = s.repo.CreatePayment(ctx, tx, payment)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	slog.InfoContext(ctx, "payment session created",
		"order_id", order.ID,
		"order_number", order.OrderNumber,
		"midtrans_order_id", midtransOrderID,
		"amount", order.GrandTotal,
		"replaced", existingP != nil,
	)
	return payment, nil
}

// retryMidtransOrderID derives a gateway order id for a repeat payment attempt.
// Midtrans caps order ids at 50 characters; order numbers are well under that.
func retryMidtransOrderID(orderNumber string) string {
	return orderNumber + "-" + strconv.FormatInt(time.Now().Unix(), 36)
}

// retirePaymentAttempt makes sure a previous attempt can no longer be paid
// before a replacement session is opened. If the customer actually paid it, the
// payment is reconciled and ErrOrderAlreadyPaid is returned instead.
func (s *Service) retirePaymentAttempt(ctx context.Context, p *model.Payment) error {
	if p.Status != "pending" {
		return nil // already expired or cancelled at the gateway
	}

	payload, err := s.fetchMidtransStatus(ctx, p.MidtransOrderID)
	if err != nil {
		slog.ErrorContext(ctx, "could not check previous midtrans attempt", "midtrans_order_id", p.MidtransOrderID, "err", err)
		return apperror.ErrMidtransFailed
	}

	txStatus, _ := payload["transaction_status"].(string)
	switch txStatus {
	case "settlement", "capture":
		if err := s.reconcileMidtransPayload(ctx, payload); err != nil {
			return err
		}
		return apperror.ErrOrderAlreadyPaid
	case "pending":
		if err := s.expireMidtransSession(ctx, p.MidtransOrderID); err != nil {
			slog.ErrorContext(ctx, "could not expire previous midtrans attempt", "midtrans_order_id", p.MidtransOrderID, "err", err)
			return apperror.ErrMidtransFailed
		}
	}
	return nil
}

// expireMidtransSession invalidates a not-yet-paid transaction so the customer
// cannot pay it later. A transaction Midtrans has never seen (the Snap page was
// opened but no channel chosen) reports 404 and counts as already inert.
func (s *Service) expireMidtransSession(ctx context.Context, midtransOrderID string) error {
	payload, err := s.midtransPost(ctx, midtransOrderID, "expire", nil, 10*time.Second)
	if err != nil {
		if code, _ := payload["status_code"].(string); code == "404" || code == "407" {
			return nil
		}
		return err
	}
	return nil
}

// orderLockKey derives a 64-bit advisory-lock key from the order id; a 32-bit
// checksum made unrelated orders collide and block each other.
func orderLockKey(orderID uuid.UUID) int64 {
	h := fnv.New64a()
	_, _ = h.Write(orderID[:])
	return int64(h.Sum64())
}

// paymentWindow is how long a Snap session stays valid. It is mirrored into
// the Midtrans expiry so both sides agree.
const paymentWindow = 15 * time.Minute

// snapItems itemises the basket for Midtrans. The line items must sum to
// gross_amount or Snap rejects the transaction, so fees and discounts are sent
// as their own lines.
func snapItems(order *model.Order) *[]midtrans.ItemDetails {
	items := make([]midtrans.ItemDetails, 0, len(order.Items)+3)

	for _, it := range order.Items {
		id := it.ItemName
		if it.MenuItemID != nil {
			id = it.MenuItemID.String()
		}
		items = append(items, midtrans.ItemDetails{
			ID:    id,
			Name:  truncate(it.ItemName, 50),
			Price: int64(it.ItemPrice),
			Qty:   int32(it.Quantity),
		})
	}
	if order.DeliveryFee > 0 {
		items = append(items, midtrans.ItemDetails{ID: "delivery_fee", Name: "Ongkos Kirim", Price: int64(order.DeliveryFee), Qty: 1})
	}
	if order.ServiceFee > 0 {
		items = append(items, midtrans.ItemDetails{ID: "service_fee", Name: "Biaya Layanan", Price: int64(order.ServiceFee), Qty: 1})
	}
	if order.Discount > 0 {
		items = append(items, midtrans.ItemDetails{ID: "discount", Name: "Diskon Promo", Price: -int64(order.Discount), Qty: 1})
	}

	return &items
}

// Midtrans rejects item names longer than 50 characters.
func truncate(v string, max int) string {
	r := []rune(v)
	if len(r) <= max {
		return v
	}
	return string(r[:max-1]) + "…"
}

// GetPaymentForOrder lets the success screen poll for settlement without
// exposing the whole payment table.
func (s *Service) GetPaymentForOrder(ctx context.Context, orderID uuid.UUID) (*model.Payment, error) {
	p, err := s.repo.FindPaymentByOrderID(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, apperror.ErrNotFound
	}
	return p, nil
}

// verifyMidtransSignature verifies the SHA512 signature key sent by Midtrans.
// SHA512(order_id + status_code + gross_amount + server_key).
func verifyMidtransSignature(orderID, statusCode, grossAmount, signatureKey, serverKey string) bool {
	expected := sha512.Sum512([]byte(orderID + statusCode + grossAmount + serverKey))
	return subtle.ConstantTimeCompare([]byte(strings.ToLower(signatureKey)), []byte(hex.EncodeToString(expected[:]))) == 1
}

// determinePaymentStatus maps Midtrans transaction and fraud statuses to internal payment status and paidAt timestamp.
func determinePaymentStatus(txStatus, fraudStatus string, now time.Time) (string, *time.Time) {
	var paidAt *time.Time
	var newPaymentStatus string

	switch txStatus {
	case "capture":
		// A captured card transaction is only money in the bank once fraud
		// review has accepted it.
		if fraudStatus == "deny" || fraudStatus == "challenge" {
			newPaymentStatus = "pending"
		} else {
			newPaymentStatus = "settlement"
			paidAt = &now
		}
	case "settlement":
		newPaymentStatus = "settlement"
		paidAt = &now
	case "expire":
		newPaymentStatus = "expire"
	case "cancel", "deny", "failure":
		newPaymentStatus = "cancel"
	case "pending":
		newPaymentStatus = "pending"
	default:
		slog.Warn("unhandled midtrans transaction_status", "status", txStatus)
		newPaymentStatus = "pending"
	}

	return newPaymentStatus, paidAt
}

func (s *Service) HandleMidtransWebhook(ctx context.Context, payload map[string]any) error {
	orderID, _ := payload["order_id"].(string)
	statusCode, _ := payload["status_code"].(string)
	grossAmount, _ := payload["gross_amount"].(string)
	signatureKey, _ := payload["signature_key"].(string)

	if orderID == "" {
		return apperror.Invalid("order_id kosong pada notifikasi")
	}

	if !verifyMidtransSignature(orderID, statusCode, grossAmount, signatureKey, s.cfg.MidtransServerKey) {
		slog.WarnContext(ctx, "rejected midtrans notification with bad signature", "order_id", orderID)
		return apperror.ErrUnauthorized
	}

	return s.reconcileMidtransPayload(ctx, payload)
}

func (s *Service) reconcileMidtransPayload(ctx context.Context, payload map[string]any) error {
	orderID, _ := payload["order_id"].(string)
	grossAmount, _ := payload["gross_amount"].(string)
	txStatus, _ := payload["transaction_status"].(string)
	fraudStatus, _ := payload["fraud_status"].(string)
	txID, _ := payload["transaction_id"].(string)

	if orderID == "" {
		return apperror.Invalid("order_id kosong pada notifikasi")
	}

	// Only act on a transaction this server actually opened. Without a
	// payment row there is nothing to reconcile, and advancing the order
	// would accept an unpaid basket. The gateway id is looked up directly
	// because a retried payment no longer uses the plain order number.
	payment, err := s.repo.FindPaymentByMidtransOrderID(ctx, orderID)
	if err != nil {
		return err
	}
	if payment == nil {
		slog.WarnContext(ctx, "midtrans notification for an unknown transaction", "order_id", orderID)
		return apperror.ErrNotFound
	}
	order, err := s.repo.FindOrderByID(ctx, payment.OrderID)
	if err != nil {
		return err
	}
	if order == nil {
		slog.WarnContext(ctx, "midtrans notification for a payment whose order is gone", "order_id", orderID)
		return apperror.ErrNotFound
	}

	// Refunds are applied synchronously by RefundPayment when staff act in the
	// admin portal. This notification is Midtrans's own async confirmation of
	// that same refund, so there is nothing left to do here — running it
	// through the generic status switch below would wipe paid_at (it only
	// ever sets it, never preserves it) and stamp over the refund bookkeeping.
	if txStatus == "refund" || txStatus == "partial_refund" {
		slog.InfoContext(ctx, "midtrans refund notification acknowledged", "order_id", orderID, "status", txStatus)
		return nil
	}

	// Confirm the amount the gateway settled matches what we billed.
	if grossAmount != "" {
		if amount, convErr := strconv.ParseFloat(grossAmount, 64); convErr == nil {
			if int(math.Round(amount)) != order.GrandTotal {
				slog.ErrorContext(ctx, "midtrans amount mismatch",
					"order_id", orderID, "expected", order.GrandTotal, "received", amount)
				return apperror.Conflict("jumlah pembayaran tidak sesuai dengan tagihan")
			}
		}
	}

	newPaymentStatus, paidAt := determinePaymentStatus(txStatus, fraudStatus, time.Now())

	// Notifications can arrive late or twice. A settled payment never moves
	// backwards and a refunded one is final; the UPDATE enforces the same rule
	// in SQL so a concurrent notification cannot slip past this check.
	if payment.Status == "refund" || (payment.Status == "settlement" && newPaymentStatus != "settlement") {
		slog.InfoContext(ctx, "ignoring stale midtrans notification",
			"order_id", orderID, "payment_status", payment.Status, "notification", txStatus)
		return nil
	}

	tx, err := s.repo.DB().Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := s.repo.UpdatePaymentStatus(ctx, tx, orderID, newPaymentStatus, txID, payload, paidAt); err != nil {
		return err
	}

	// Move the order forward only on a real settlement, and only from pending,
	// so a duplicate notification cannot rewind an order already being made.
	advanced := false
	if newPaymentStatus == "settlement" {
		if order.Status == "pending" {
			if err := s.repo.UpdateOrderStatus(ctx, tx, order.ID, "accepted", "Pembayaran diterima", order.Version); err != nil {
				// A concurrent staff action already advanced it; the payment
				// record is what matters here.
				if !errors.Is(err, apperror.ErrConcurrentModification) {
					return err
				}
			} else {
				advanced = true
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}

	slog.InfoContext(ctx, "midtrans payment reconciled",
		"order_id", order.ID,
		"order_number", order.OrderNumber,
		"midtrans_order_id", orderID,
		"payment_status", newPaymentStatus,
		"tx_status", txStatus,
		"order_advanced", advanced,
	)

	if advanced {
		freshOrder, fErr := s.repo.FindOrderByID(ctx, order.ID)
		if fErr != nil || freshOrder == nil {
			slog.WarnContext(ctx, "could not re-read order after payment settlement", "order_id", order.ID, "err", fErr)
			order.Status = "accepted"
			order.Version++
			freshOrder = order
		}
		s.broadcastStatus(freshOrder, "Pembayaran lunas, pesanan Anda mulai diproses.")
		s.hub.Broadcast(ws.BranchRoom(freshOrder.BranchID), "new_order", freshOrder)
		s.hub.Broadcast(ws.BranchRoom(freshOrder.BranchID), "order_paid", freshOrder)
		s.hub.Broadcast(ws.RoomOwner, "new_order", freshOrder)
		s.hub.Broadcast(ws.RoomOwner, "order_paid", freshOrder)
		return nil
	}

	if newPaymentStatus == "settlement" {
		return s.refundIfOrderClosed(ctx, order.ID)
	}
	return nil
}

// refundIfOrderClosed handles money that arrives for an order staff or the
// customer already cancelled or rejected (the Snap page was still open). The
// customer must not be left charged for an order that will never be made, so
// the payment is refunded straight away. A failure is returned so Midtrans
// retries the notification; the stable refund key keeps retries idempotent.
func (s *Service) refundIfOrderClosed(ctx context.Context, orderID uuid.UUID) error {
	order, err := s.repo.FindOrderByID(ctx, orderID)
	if err != nil {
		return err
	}
	if order == nil || (order.Status != "cancelled" && order.Status != "rejected") || !order.Payment.Refundable() {
		return nil
	}

	slog.WarnContext(ctx, "payment settled for a closed order, refunding",
		"order_id", order.ID, "order_number", order.OrderNumber, "order_status", order.Status)
	_, err = s.refundOrder(ctx, order, 0, "Pembayaran diterima setelah pesanan dibatalkan", nil)
	return err
}

// fetchMidtransStatus asks Midtrans for the current state of one transaction.
func (s *Service) fetchMidtransStatus(ctx context.Context, midtransOrderID string) (map[string]any, error) {
	reqURL := fmt.Sprintf("%s/v2/%s/status", s.midtransBaseURL(), url.PathEscape(midtransOrderID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(s.cfg.MidtransServerKey, "")
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("midtrans status check returned %d", resp.StatusCode)
	}

	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func (s *Service) midtransBaseURL() string {
	if s.cfg.MidtransIsProd {
		return "https://api.midtrans.com"
	}
	return "https://api.sandbox.midtrans.com"
}

// SyncPaymentWithMidtrans actively polls Midtrans status API to reconcile pending payments
func (s *Service) SyncPaymentWithMidtrans(ctx context.Context, orderNumber string) (*model.Payment, error) {
	order, err := s.repo.FindOrderByOrderNumber(ctx, orderNumber)
	if err != nil {
		return nil, err
	}
	if order == nil {
		return nil, apperror.ErrNotFound
	}
	payment, err := s.repo.FindPaymentByOrderID(ctx, order.ID)
	if err != nil {
		return nil, err
	}
	if payment == nil {
		return nil, apperror.ErrNotFound
	}

	payload, err := s.fetchMidtransStatus(ctx, payment.MidtransOrderID)
	if err != nil {
		return nil, err
	}

	if txStatus, _ := payload["transaction_status"].(string); txStatus == "settlement" || txStatus == "capture" {
		if err := s.reconcileMidtransPayload(ctx, payload); err != nil {
			slog.WarnContext(ctx, "sync midtrans payload reconciliation returned error", "err", err)
		}
	}

	return s.repo.FindPaymentByOrderID(ctx, order.ID)
}

// RefundPayment is the admin-portal counterpart to CreatePayment: staff issue
// a refund (full or partial) against a settled payment through Midtrans, and
// the order moves to the terminal "refunded" status. Unlike the ordinary
// status transitions, a refund can be issued from any paid status (accepted
// through completed, and even a rejected/cancelled order that was already
// charged) — the only real requirement is that the payment settled and has
// not already been refunded.
func (s *Service) RefundPayment(ctx context.Context, orderID uuid.UUID, amount int, reason string, actorID uuid.UUID, expectedVersion int) (*model.Order, error) {
	order, err := s.repo.FindOrderByID(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if order == nil {
		return nil, apperror.ErrNotFound
	}
	if order.Version != expectedVersion {
		return nil, apperror.ErrConcurrentModification
	}
	return s.refundOrder(ctx, order, amount, reason, &actorID)
}

// refundOrder refunds a settled payment through Midtrans and moves the order to
// "refunded". A zero amount means the full remaining balance. actorID is nil for
// system-initiated refunds. The order's current version is used for the write.
func (s *Service) refundOrder(ctx context.Context, order *model.Order, amount int, reason string, actorID *uuid.UUID) (*model.Order, error) {
	if order.Status == "refunded" {
		return nil, apperror.Invalid("pesanan ini sudah direfund")
	}
	if !order.Payment.Refundable() {
		return nil, apperror.Invalid("pesanan ini belum lunas, tidak dapat direfund")
	}

	remaining := order.Payment.RemainingRefundable()
	if remaining <= 0 {
		return nil, apperror.Invalid("tidak ada sisa dana yang dapat direfund untuk pesanan ini")
	}
	if amount <= 0 {
		amount = remaining
	}
	if amount > remaining {
		return nil, apperror.Invalid(fmt.Sprintf("jumlah refund melebihi sisa yang dapat dikembalikan (maks Rp %s)", formatRupiah(remaining)))
	}

	// Stable per order, so a retried request after a network hiccup reaches
	// Midtrans as the same refund rather than a second one.
	refundKey := order.OrderNumber + "-refund"

	response, refundErr := s.midtransRefund(ctx, order.Payment.MidtransOrderID, refundKey, amount, reason)
	if refundErr != nil {
		slog.ErrorContext(ctx, "midtrans refund failed", "order_number", order.OrderNumber, "err", refundErr)
		return nil, fmt.Errorf("%w", apperror.ErrMidtransFailed)
	}

	// Midtrans has already moved the money. From here a failure must be loud:
	// the gateway and our records now disagree and staff have to reconcile.
	if err := s.recordRefund(ctx, order, amount, reason, actorID, order.Version, response); err != nil {
		slog.ErrorContext(ctx, "refund issued at midtrans but not recorded locally",
			"order_number", order.OrderNumber, "amount", amount, "refund_key", refundKey,
			"midtrans_response", response, "err", err)
		return nil, fmt.Errorf("refund berhasil di Midtrans tetapi gagal dicatat (%s), hubungi tim teknis: %w", order.OrderNumber, err)
	}

	updated, err := s.repo.FindOrderByID(ctx, order.ID)
	if err != nil || updated == nil {
		slog.WarnContext(ctx, "could not re-read order after refund", "order_id", order.ID, "err", err)
		updated = order
		updated.Status = "refunded"
	}

	s.broadcastStatus(updated, "Pesanan direfund, dana akan kembali sesuai kebijakan Midtrans/penyedia pembayaran.")
	return updated, nil
}

func (s *Service) recordRefund(ctx context.Context, order *model.Order, amount int, reason string, actorID *uuid.UUID, expectedVersion int, response map[string]any) error {
	tx, err := s.repo.DB().Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := s.repo.RecordRefund(ctx, tx, order.ID, amount, reason, actorID, response); err != nil {
		return err
	}
	if err := s.repo.UpdateOrderStatus(ctx, tx, order.ID, "refunded", reason, expectedVersion); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// midtransRefund calls Midtrans's Core API refund endpoint directly: the
// snap-go SDK used for CreateTransaction has no refund support of its own.
func (s *Service) midtransRefund(ctx context.Context, midtransOrderID, refundKey string, amount int, reason string) (map[string]any, error) {
	return s.midtransPost(ctx, midtransOrderID, "refund", map[string]any{
		"refund_key": refundKey,
		"amount":     amount,
		"reason":     reason,
	}, 10*time.Second)
}

// midtransPost sends a Core API action (refund, expire, ...) for one
// transaction. On a rejected call the decoded payload is returned alongside the
// error so callers can inspect Midtrans's status_code.
func (s *Service) midtransPost(ctx context.Context, midtransOrderID, action string, body map[string]any, timeout time.Duration) (map[string]any, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}

	reqURL := fmt.Sprintf("%s/v2/%s/%s", s.midtransBaseURL(), url.PathEscape(midtransOrderID), action)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, reader)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(s.cfg.MidtransServerKey, "")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("midtrans %s returned %d and an unreadable body", action, resp.StatusCode)
	}

	statusCode, _ := payload["status_code"].(string)
	if resp.StatusCode >= 300 || (statusCode != "" && statusCode != "200" && statusCode != "201") {
		msg, _ := payload["status_message"].(string)
		return payload, fmt.Errorf("midtrans %s rejected (http %d, status_code %s): %s", action, resp.StatusCode, statusCode, msg)
	}

	return payload, nil
}

// ---------------------------------------------------------------------
// Promos & Settings
// ---------------------------------------------------------------------
func (s *Service) ValidatePromo(ctx context.Context, req *dto.ValidatePromoRequest) (*dto.ValidatePromoResponse, error) {
	code := strings.ToUpper(strings.TrimSpace(req.Code))
	if code == "" || len(code) > 50 {
		return nil, apperror.ErrInvalidPromo
	}
	if req.Subtotal < 0 || req.DeliveryFee < 0 {
		return nil, apperror.Invalid("rincian keranjang tidak valid")
	}

	promo, err := s.repo.FindPromoByCode(ctx, code)
	if err != nil {
		return nil, err
	}
	if promo == nil || !promo.Redeemable(time.Now()) {
		return nil, apperror.ErrInvalidPromo
	}
	if req.Subtotal < promo.MinSpend {
		return nil, apperror.Invalid(fmt.Sprintf("minimal belanja untuk promo ini adalah Rp %s", formatRupiah(promo.MinSpend)))
	}

	discount := 0
	msg := ""
	switch promo.Type {
	case "fixed":
		discount = promo.DiscountAmount
		msg = fmt.Sprintf("Potongan Rp %s berhasil digunakan!", formatRupiah(discount))
	case "free_delivery":
		discount = req.DeliveryFee
		if discount == 0 {
			msg = "Gratis ongkir diterapkan (ongkir Anda sudah Rp 0)."
		} else {
			msg = "Gratis ongkir berhasil diterapkan!"
		}
	default:
		return nil, apperror.ErrInvalidPromo
	}

	if discount > req.Subtotal+req.DeliveryFee {
		discount = req.Subtotal + req.DeliveryFee
	}

	finalTotal := req.Subtotal + req.DeliveryFee - discount
	if finalTotal < 0 {
		finalTotal = 0
	}

	return &dto.ValidatePromoResponse{
		Code:           promo.Code,
		DiscountAmount: discount,
		FinalTotal:     finalTotal,
		Message:        msg,
	}, nil
}

// ResolveBranchScope works out which branch an admin request targets. A branch
// admin is always pinned to their own outlet; the owner may name one, or pass
// nil to address the whole network.
func ResolveBranchScope(actor *middleware.JWTClaims, requested *uuid.UUID) (*uuid.UUID, error) {
	if actor == nil {
		return nil, apperror.ErrUnauthorized
	}

	if actor.Role == "branch_admin" {
		if actor.BranchID == nil {
			return nil, apperror.ErrForbidden
		}
		if requested != nil && *requested != *actor.BranchID {
			return nil, apperror.ErrForbidden
		}
		return actor.BranchID, nil
	}

	// Owner: nil means "the whole network".
	return requested, nil
}

func (s *Service) GetBranchSettings(ctx context.Context, branchID uuid.UUID) (*model.BranchSettings, error) {
	settings, err := s.repo.FindSettingsByBranchID(ctx, branchID)
	if err != nil {
		return nil, err
	}
	if settings == nil {
		return nil, apperror.ErrNotFound
	}
	return settings, nil
}

func (s *Service) UpdateBranchSettings(ctx context.Context, branchID uuid.UUID, req *dto.UpdateBranchSettingsRequest) (*model.BranchSettings, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Start from the stored row so delivery pricing the request does not carry
	// (radius, fee tiers, thresholds) is preserved rather than reset.
	settings, err := s.repo.FindSettingsByBranchID(ctx, branchID)
	if err != nil {
		return nil, err
	}
	if settings == nil {
		return nil, apperror.ErrNotFound
	}
	settings.OperatingHours = req.OperatingHours
	settings.ServiceFee = req.ServiceFee
	settings.MinOrderAmount = req.MinOrderAmount
	settings.WhatsappNumber = req.WhatsappNumber
	settings.HalalCertificateID = req.HalalCertificateID
	settings.Description = nil
	if req.Description != "" {
		settings.Description = &req.Description
	}

	if err := s.repo.UpdateSettings(ctx, settings); err != nil {
		return nil, err
	}
	return s.repo.FindSettingsByBranchID(ctx, branchID)
}

func (s *Service) UpdateBranchStatus(ctx context.Context, branchID uuid.UUID, isOpen bool) error {
	return s.repo.UpdateBranchStatus(ctx, branchID, isOpen)
}

// UpdateBranchProfile lets a branch_admin (own outlet) or owner (any outlet)
// correct the outlet's public identity: name, address, phone and coordinates.
func (s *Service) UpdateBranchProfile(ctx context.Context, branchID uuid.UUID, req *dto.UpdateBranchProfileRequest) (*model.Branch, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := s.repo.UpdateBranchProfile(ctx, branchID, req.Name, req.Address, req.Phone, req.Latitude, req.Longitude); err != nil {
		return nil, err
	}
	return s.repo.FindBranchByID(ctx, branchID)
}

// ---------------------------------------------------------------------
// Upload Service (With Auto-Compression)
// ---------------------------------------------------------------------
const (
	maxUploadImageBytes  = 8 << 20
	maxUploadImagePixels = 40_000_000
)

func (s *Service) UploadAndCompressImage(fileHeader *multipart.FileHeader) (string, error) {
	src, err := fileHeader.Open()
	if err != nil {
		return "", err
	}
	defer src.Close()

	if fileHeader.Size > maxUploadImageBytes {
		return "", apperror.Invalid("gambar terlalu besar (maksimal 8 MB)")
	}

	// Check the declared dimensions before decoding so a tiny file cannot
	// expand into gigabytes of pixels.
	cfg, _, err := image.DecodeConfig(src)
	if err != nil {
		return "", apperror.Invalid("format gambar tidak valid atau file rusak")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > maxUploadImagePixels {
		return "", apperror.Invalid("dimensi gambar terlalu besar")
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return "", err
	}

	img, _, err := image.Decode(src)
	if err != nil {
		return "", apperror.Invalid("format gambar tidak valid atau file rusak")
	}

	// Ensure upload dir exists
	uploadDir := s.cfg.UploadDir
	if err := os.MkdirAll(uploadDir, 0755); err != nil {
		return "", err
	}

	// Auto-resize max dimension 800px keeping aspect ratio
	resized := imaging.Fit(img, 800, 800, imaging.Lanczos)

	// Save compressed JPEG with 80% quality
	filename := fmt.Sprintf("%s.jpg", uuid.NewString())
	targetPath := filepath.Join(uploadDir, filename)
	out, err := os.Create(targetPath)
	if err != nil {
		return "", err
	}

	// A failed encode or close would otherwise leave a truncated file that the
	// returned URL never points to.
	if err := jpeg.Encode(out, resized, &jpeg.Options{Quality: 80}); err != nil {
		_ = out.Close()
		_ = os.Remove(targetPath)
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(targetPath)
		return "", err
	}

	return "/uploads/" + filename, nil
}

// ---------------------------------------------------------------------
// Analytics Service
// ---------------------------------------------------------------------

// GetDashboardStats returns figures for the requested period (default: today).
// A nil branchID means the whole network, which only the owner may request.
func (s *Service) GetDashboardStats(ctx context.Context, branchID *uuid.UUID, period string) (*dto.DashboardStats, error) {
	stats, err := s.repo.GetDashboardStats(ctx, branchID, period, OutletLocation)
	if err != nil {
		return nil, err
	}
	if len(stats.Branches) > 0 {
		settings, err := s.repo.ListSettingsByBranch(ctx)
		if err == nil {
			now := time.Now()
			for i := range stats.Branches {
				set, ok := settings[stats.Branches[i].BranchID]
				if !ok {
					stats.Branches[i].IsOpenNow = stats.Branches[i].IsOpen
					continue
				}
				stats.Branches[i].IsOpenNow = stats.Branches[i].IsOpen && IsWithinOperatingHours(set.OperatingHours, now)
				stats.Branches[i].TodayHours = FormatOperatingHours(set.OperatingHours, now)
			}
		}
	}
	return stats, nil
}

// ---------------------------------------------------------------------
// Staff Credentials & Password Management
// ---------------------------------------------------------------------

func (s *Service) GetUserByID(ctx context.Context, id uuid.UUID) (*model.User, error) {
	return s.repo.FindUserByID(ctx, id)
}

// ChangePassword changes the password for the current user after validating their old password.
func (s *Service) ChangePassword(ctx context.Context, userID uuid.UUID, currentPassword, newPassword string) error {
	req := dto.ChangePasswordRequest{
		CurrentPassword: currentPassword,
		NewPassword:     newPassword,
	}
	if err := req.Validate(); err != nil {
		return err
	}

	user, err := s.repo.FindUserByID(ctx, userID)
	if err != nil {
		return err
	}
	if user == nil {
		return apperror.ErrUnauthorized
	}
	if user.PasswordHash == nil || *user.PasswordHash == "" {
		return apperror.Invalid("akun ini belum memiliki password yang terpasang")
	}

	if err := bcrypt.CompareHashAndPassword([]byte(*user.PasswordHash), []byte(req.CurrentPassword)); err != nil {
		return apperror.Invalid("password saat ini tidak sesuai")
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		return err
	}

	return s.repo.UpdateUserPassword(ctx, userID, string(hash))
}

// ListBranchCredentials returns all branch credentials overview (Owner only).
func (s *Service) ListBranchCredentials(ctx context.Context, actor *middleware.JWTClaims) ([]dto.BranchCredentialsResponse, error) {
	if actor == nil || actor.Role != "owner" {
		return nil, apperror.ErrForbidden
	}
	return s.repo.ListBranchCredentials(ctx)
}

// GetBranchCredentials returns credentials for a single branch.
func (s *Service) GetBranchCredentials(ctx context.Context, actor *middleware.JWTClaims, branchID uuid.UUID) (*dto.BranchCredentialsResponse, error) {
	if actor == nil || (actor.Role != "owner" && (actor.BranchID == nil || *actor.BranchID != branchID)) {
		return nil, apperror.ErrForbidden
	}
	return s.repo.GetBranchCredentials(ctx, branchID)
}

// UpdateBranchCredentials updates the username and/or password for a branch account (Owner only).
func (s *Service) UpdateBranchCredentials(
	ctx context.Context,
	actor *middleware.JWTClaims,
	branchID uuid.UUID,
	req *dto.UpdateBranchCredentialsRequest,
) (*dto.BranchCredentialsResponse, error) {
	if actor == nil || actor.Role != "owner" {
		return nil, apperror.ErrForbidden
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}

	var passwordHash *string
	if req.Password != "" {
		hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
		if err != nil {
			return nil, err
		}
		h := string(hash)
		passwordHash = &h
	}

	return s.repo.UpsertBranchStaffCredentials(ctx, branchID, req.Username, passwordHash, req.Email, req.Name, req.Phone)
}

func (s *Service) RecordVisit(ctx context.Context, req dto.RecordVisitRequest, userAgent string) error {
	return s.repo.RecordVisit(ctx, req, userAgent)
}

func (s *Service) GetTrafficAnalytics(ctx context.Context, days int, branchID *uuid.UUID) (*dto.TrafficAnalyticsResponse, error) {
	return s.repo.GetTrafficAnalytics(ctx, days, branchID, OutletLocation)
}
