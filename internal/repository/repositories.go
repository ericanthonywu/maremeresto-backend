package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ericanthonywu/maremereso-olga/backend/internal/apperror"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/dto"
	"github.com/ericanthonywu/maremereso-olga/backend/internal/model"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Repository struct {
	db *pgxpool.Pool
}

func NewRepository(db *pgxpool.Pool) *Repository {
	return &Repository{db: db}
}

// DB getter for transactions
func (r *Repository) DB() *pgxpool.Pool {
	return r.db
}

// ---------------------------------------------------------------------
// User Repository
// ---------------------------------------------------------------------
func (r *Repository) FindUserByPhone(ctx context.Context, phone string) (*model.User, error) {
	query := `SELECT id, phone, name, role, branch_id, password_hash, email, username, address, latitude, longitude, created_at, updated_at FROM users WHERE phone = $1`
	var u model.User
	err := r.db.QueryRow(ctx, query, phone).Scan(
		&u.ID, &u.Phone, &u.Name, &u.Role, &u.BranchID, &u.PasswordHash, &u.Email, &u.Username, &u.Address, &u.Latitude, &u.Longitude, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (r *Repository) FindUserByID(ctx context.Context, id uuid.UUID) (*model.User, error) {
	query := `SELECT id, phone, name, role, branch_id, password_hash, email, username, address, latitude, longitude, created_at, updated_at FROM users WHERE id = $1`
	var u model.User
	err := r.db.QueryRow(ctx, query, id).Scan(
		&u.ID, &u.Phone, &u.Name, &u.Role, &u.BranchID, &u.PasswordHash, &u.Email, &u.Username, &u.Address, &u.Latitude, &u.Longitude, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// FindStaffByIdentifier resolves a staff account by username, email, or Indonesian phone.
func (r *Repository) FindStaffByIdentifier(ctx context.Context, identifier string) (*model.User, error) {
	trimmed := strings.TrimSpace(identifier)
	if trimmed == "" {
		return nil, nil
	}

	normalizedPhone := ""
	if p, err := dto.NormalizeIndonesianPhone(trimmed); err == nil {
		normalizedPhone = p
	}

	query := `
		SELECT id, phone, name, role, branch_id, password_hash, email, username, address, latitude, longitude, created_at, updated_at
		FROM users
		WHERE role IN ('owner', 'branch_admin')
		  AND (
		    LOWER(email) = LOWER($1)
		    OR LOWER(COALESCE(username, '')) = LOWER($1)
		    OR ($2 <> '' AND phone = $2)
		  )
		LIMIT 1
	`
	var u model.User
	err := r.db.QueryRow(ctx, query, trimmed, normalizedPhone).Scan(
		&u.ID, &u.Phone, &u.Name, &u.Role, &u.BranchID, &u.PasswordHash, &u.Email, &u.Username, &u.Address, &u.Latitude, &u.Longitude, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (r *Repository) UpdateUserPassword(ctx context.Context, userID uuid.UUID, passwordHash string) error {
	query := `UPDATE users SET password_hash = $1, updated_at = NOW() WHERE id = $2`
	tag, err := r.db.Exec(ctx, query, passwordHash, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperror.ErrNotFound
	}
	return nil
}

func (r *Repository) ListBranchCredentials(ctx context.Context) ([]dto.BranchCredentialsResponse, error) {
	query := `
		SELECT
			b.id,
			b.name,
			b.slug,
			u.id,
			COALESCE(u.name, ''),
			COALESCE(u.username, ''),
			COALESCE(u.email, ''),
			COALESCE(u.phone, ''),
			(u.password_hash IS NOT NULL AND u.password_hash <> ''),
			u.updated_at
		FROM branches b
		LEFT JOIN users u ON u.branch_id = b.id AND u.role = 'branch_admin'
		ORDER BY b.name ASC
	`
	rows, err := r.db.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []dto.BranchCredentialsResponse
	for rows.Next() {
		var item dto.BranchCredentialsResponse
		var userID *uuid.UUID
		var updatedAt *time.Time
		if err := rows.Scan(
			&item.BranchID,
			&item.BranchName,
			&item.BranchSlug,
			&userID,
			&item.Name,
			&item.Username,
			&item.Email,
			&item.Phone,
			&item.HasPassword,
			&updatedAt,
		); err != nil {
			return nil, err
		}
		item.UserID = userID
		item.UpdatedAt = updatedAt
		list = append(list, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return list, nil
}

func (r *Repository) GetBranchCredentials(ctx context.Context, branchID uuid.UUID) (*dto.BranchCredentialsResponse, error) {
	query := `
		SELECT
			b.id,
			b.name,
			b.slug,
			u.id,
			COALESCE(u.name, ''),
			COALESCE(u.username, ''),
			COALESCE(u.email, ''),
			COALESCE(u.phone, ''),
			(u.password_hash IS NOT NULL AND u.password_hash <> ''),
			u.updated_at
		FROM branches b
		LEFT JOIN users u ON u.branch_id = b.id AND u.role = 'branch_admin'
		WHERE b.id = $1
		LIMIT 1
	`
	var item dto.BranchCredentialsResponse
	var userID *uuid.UUID
	var updatedAt *time.Time
	err := r.db.QueryRow(ctx, query, branchID).Scan(
		&item.BranchID,
		&item.BranchName,
		&item.BranchSlug,
		&userID,
		&item.Name,
		&item.Username,
		&item.Email,
		&item.Phone,
		&item.HasPassword,
		&updatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperror.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	item.UserID = userID
	item.UpdatedAt = updatedAt
	return &item, nil
}

func (r *Repository) CheckUsernameTaken(ctx context.Context, username string, excludeUserID *uuid.UUID) (bool, error) {
	query := `SELECT 1 FROM users WHERE LOWER(username) = LOWER($1)`
	args := []any{username}
	if excludeUserID != nil {
		query += ` AND id <> $2`
		args = append(args, *excludeUserID)
	}
	var dummy int
	err := r.db.QueryRow(ctx, query, args...).Scan(&dummy)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (r *Repository) CheckEmailTaken(ctx context.Context, email string, excludeUserID *uuid.UUID) (bool, error) {
	query := `SELECT 1 FROM users WHERE LOWER(email) = LOWER($1)`
	args := []any{email}
	if excludeUserID != nil {
		query += ` AND id <> $2`
		args = append(args, *excludeUserID)
	}
	var dummy int
	err := r.db.QueryRow(ctx, query, args...).Scan(&dummy)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (r *Repository) UpsertBranchStaffCredentials(
	ctx context.Context,
	branchID uuid.UUID,
	username string,
	passwordHash *string,
	email, name, phone string,
) (*dto.BranchCredentialsResponse, error) {
	var branchSlug, branchName string
	err := r.db.QueryRow(ctx, `SELECT slug, name FROM branches WHERE id = $1`, branchID).Scan(&branchSlug, &branchName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperror.ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	var existingUserID *uuid.UUID
	err = r.db.QueryRow(ctx, `SELECT id FROM users WHERE branch_id = $1 AND role = 'branch_admin' LIMIT 1`, branchID).Scan(&existingUserID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	isTaken, err := r.CheckUsernameTaken(ctx, username, existingUserID)
	if err != nil {
		return nil, err
	}
	if isTaken {
		return nil, apperror.Invalid(fmt.Sprintf("username %q sudah digunakan akun lain", username))
	}

	if email != "" {
		isTaken, err := r.CheckEmailTaken(ctx, email, existingUserID)
		if err != nil {
			return nil, err
		}
		if isTaken {
			return nil, apperror.Invalid(fmt.Sprintf("email %q sudah digunakan akun lain", email))
		}
	}

	if existingUserID != nil {
		query := `
			UPDATE users
			SET username = $1,
			    email = CASE WHEN $2 <> '' THEN $2 ELSE email END,
			    name = CASE WHEN $3 <> '' THEN $3 ELSE name END,
			    phone = CASE WHEN $4 <> '' THEN $4 ELSE phone END,
			    password_hash = COALESCE($5, password_hash),
			    updated_at = NOW()
			WHERE id = $6
		`
		_, err = r.db.Exec(ctx, query, username, email, name, phone, passwordHash, *existingUserID)
		if err != nil {
			return nil, err
		}
	} else {
		defaultName := name
		if defaultName == "" {
			defaultName = "Admin " + branchName
		}
		defaultPhone := phone
		if defaultPhone == "" {
			hexClean := strings.ReplaceAll(branchID.String(), "-", "")
			if len(hexClean) > 8 {
				hexClean = hexClean[len(hexClean)-8:]
			}
			defaultPhone = "+62899" + hexClean
		}
		defaultEmail := email
		if defaultEmail == "" {
			defaultEmail = fmt.Sprintf("admin.%s@cafeolga.id", branchSlug)
		}

		insertQuery := `
			INSERT INTO users (id, phone, name, role, branch_id, email, username, password_hash, created_at, updated_at)
			VALUES (gen_random_uuid(), $1, $2, 'branch_admin', $3, $4, $5, $6, NOW(), NOW())
		`
		_, err = r.db.Exec(ctx, insertQuery, defaultPhone, defaultName, branchID, defaultEmail, username, passwordHash)
		if err != nil {
			return nil, err
		}
	}

	return r.GetBranchCredentials(ctx, branchID)
}


func (r *Repository) CreateCustomer(ctx context.Context, phone, name string) (*model.User, error) {
	query := `INSERT INTO users (phone, name, role) VALUES ($1, $2, 'customer') RETURNING id, phone, name, role, branch_id, created_at, updated_at`
	var u model.User
	err := r.db.QueryRow(ctx, query, phone, name).Scan(
		&u.ID, &u.Phone, &u.Name, &u.Role, &u.BranchID, &u.CreatedAt, &u.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// UpdateCustomerProfile keeps the account identity used for subsequent orders
// in sync with the customer's profile menu. The unique phone constraint is
// deliberately left to PostgreSQL, which safely rejects a number in use.
func (r *Repository) UpdateCustomerProfile(ctx context.Context, userID uuid.UUID, name, phone string) (*model.User, error) {
	query := `
		UPDATE users
		SET name = $1, phone = $2, updated_at = NOW()
		WHERE id = $3 AND role = 'customer'
		RETURNING id, phone, name, role, branch_id, address, latitude, longitude, created_at, updated_at
	`
	var u model.User
	err := r.db.QueryRow(ctx, query, name, phone, userID).Scan(
		&u.ID, &u.Phone, &u.Name, &u.Role, &u.BranchID, &u.Address, &u.Latitude, &u.Longitude, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// ---------------------------------------------------------------------
// Branch Repository
// ---------------------------------------------------------------------
func (r *Repository) ListBranches(ctx context.Context) ([]model.Branch, error) {
	query := `SELECT id, slug, name, address, phone, latitude, longitude, gradient_theme, icon, facility_tags, rating, is_open, created_at, updated_at FROM branches ORDER BY name ASC`
	rows, err := r.db.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	branches := make([]model.Branch, 0)
	for rows.Next() {
		var b model.Branch
		var tagsJSON []byte
		if err := rows.Scan(
			&b.ID, &b.Slug, &b.Name, &b.Address, &b.Phone, &b.Latitude, &b.Longitude,
			&b.GradientTheme, &b.Icon, &tagsJSON, &b.Rating, &b.IsOpen, &b.CreatedAt, &b.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if err := decodeJSON(tagsJSON, &b.FacilityTags); err != nil {
			return nil, fmt.Errorf("decode facility_tags: %w", err)
		}
		branches = append(branches, b)
	}
	return branches, nil
}

func (r *Repository) FindBranchBySlug(ctx context.Context, slug string) (*model.Branch, error) {
	query := `SELECT id, slug, name, address, phone, latitude, longitude, gradient_theme, icon, facility_tags, rating, is_open, created_at, updated_at FROM branches WHERE slug = $1`
	var b model.Branch
	var tagsJSON []byte
	err := r.db.QueryRow(ctx, query, slug).Scan(
		&b.ID, &b.Slug, &b.Name, &b.Address, &b.Phone, &b.Latitude, &b.Longitude,
		&b.GradientTheme, &b.Icon, &tagsJSON, &b.Rating, &b.IsOpen, &b.CreatedAt, &b.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := decodeJSON(tagsJSON, &b.FacilityTags); err != nil {
		return nil, fmt.Errorf("decode facility_tags: %w", err)
	}
	return &b, nil
}

func (r *Repository) FindBranchByID(ctx context.Context, id uuid.UUID) (*model.Branch, error) {
	query := `
		SELECT b.id, b.slug, b.name, b.address, b.phone, b.latitude, b.longitude, b.gradient_theme, b.icon, b.facility_tags, b.rating, b.is_open, b.created_at, b.updated_at, COALESCE(bs.whatsapp_number, '')
		FROM branches b
		LEFT JOIN branch_settings bs ON bs.branch_id = b.id
		WHERE b.id = $1
	`
	var b model.Branch
	var tagsJSON []byte
	err := r.db.QueryRow(ctx, query, id).Scan(
		&b.ID, &b.Slug, &b.Name, &b.Address, &b.Phone, &b.Latitude, &b.Longitude,
		&b.GradientTheme, &b.Icon, &tagsJSON, &b.Rating, &b.IsOpen, &b.CreatedAt, &b.UpdatedAt, &b.WhatsappNumber,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := decodeJSON(tagsJSON, &b.FacilityTags); err != nil {
		return nil, fmt.Errorf("decode facility_tags: %w", err)
	}
	return &b, nil
}

func (r *Repository) UpdateBranchStatus(ctx context.Context, id uuid.UUID, isOpen bool) error {
	query := `UPDATE branches SET is_open = $1, updated_at = NOW() WHERE id = $2`
	_, err := r.db.Exec(ctx, query, isOpen, id)
	return err
}

func (r *Repository) UpdateBranchProfile(ctx context.Context, id uuid.UUID, name, address, phone string, lat, lon float64) error {
	query := `UPDATE branches SET name = $1, address = $2, phone = $3, latitude = $4, longitude = $5, updated_at = NOW() WHERE id = $6`
	_, err := r.db.Exec(ctx, query, name, address, phone, lat, lon, id)
	return err
}

// ---------------------------------------------------------------------
// Menu & Category Repository
// ---------------------------------------------------------------------
func (r *Repository) ListCategories(ctx context.Context) ([]model.Category, error) {
	query := `SELECT id, name, slug, emoji, sort_order, created_at FROM categories ORDER BY sort_order ASC`
	rows, err := r.db.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]model.Category, 0)
	for rows.Next() {
		var c model.Category
		if err := rows.Scan(&c.ID, &c.Name, &c.Slug, &c.Emoji, &c.SortOrder, &c.CreatedAt); err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, nil
}

func (r *Repository) ListMenuItemsByBranch(ctx context.Context, branchID uuid.UUID) ([]model.MenuItem, error) {
	query := `
		SELECT m.id, m.branch_id, m.category_id, m.name, m.description, m.price, m.icon, m.icon_bg_class,
		       m.image_url, m.tag, m.is_available, m.sort_order, m.is_best_seller, m.created_at, m.updated_at,
		       c.name, c.slug, c.emoji
		FROM menu_items m
		JOIN categories c ON m.category_id = c.id
		WHERE m.branch_id = $1
		ORDER BY c.sort_order ASC, m.sort_order ASC
	`
	rows, err := r.db.Query(ctx, query, branchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.MenuItem, 0)
	for rows.Next() {
		var m model.MenuItem
		var catName, catSlug, catEmoji string
		if err := rows.Scan(
			&m.ID, &m.BranchID, &m.CategoryID, &m.Name, &m.Description, &m.Price, &m.Icon, &m.IconBgClass,
			&m.ImageURL, &m.Tag, &m.IsAvailable, &m.SortOrder, &m.IsBestSeller, &m.CreatedAt, &m.UpdatedAt,
			&catName, &catSlug, &catEmoji,
		); err != nil {
			return nil, err
		}
		m.Category = &model.Category{
			ID:    m.CategoryID,
			Name:  catName,
			Slug:  catSlug,
			Emoji: catEmoji,
		}
		items = append(items, m)
	}
	return items, nil
}

func (r *Repository) FindMenuItemByID(ctx context.Context, id uuid.UUID) (*model.MenuItem, error) {
	query := `
		SELECT m.id, m.branch_id, m.category_id, m.name, m.description, m.price, m.icon, m.icon_bg_class,
		       m.image_url, m.tag, m.is_available, m.sort_order, m.is_best_seller, m.created_at, m.updated_at,
		       c.name, c.slug, c.emoji
		FROM menu_items m
		JOIN categories c ON m.category_id = c.id
		WHERE m.id = $1
	`
	var m model.MenuItem
	var catName, catSlug, catEmoji string
	err := r.db.QueryRow(ctx, query, id).Scan(
		&m.ID, &m.BranchID, &m.CategoryID, &m.Name, &m.Description, &m.Price, &m.Icon, &m.IconBgClass,
		&m.ImageURL, &m.Tag, &m.IsAvailable, &m.SortOrder, &m.IsBestSeller, &m.CreatedAt, &m.UpdatedAt,
		&catName, &catSlug, &catEmoji,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.Category = &model.Category{
		ID:    m.CategoryID,
		Name:  catName,
		Slug:  catSlug,
		Emoji: catEmoji,
	}
	return &m, nil
}

func (r *Repository) CreateMenuItem(ctx context.Context, m *model.MenuItem) error {
	query := `
		INSERT INTO menu_items (branch_id, category_id, name, description, price, icon, icon_bg_class, image_url, tag, is_available, sort_order, is_best_seller)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING id, created_at, updated_at
	`
	return r.db.QueryRow(ctx, query,
		m.BranchID, m.CategoryID, m.Name, m.Description, m.Price, m.Icon, m.IconBgClass, m.ImageURL, m.Tag, m.IsAvailable, m.SortOrder, m.IsBestSeller,
	).Scan(&m.ID, &m.CreatedAt, &m.UpdatedAt)
}

func (r *Repository) UpdateMenuItem(ctx context.Context, m *model.MenuItem) error {
	query := `
		UPDATE menu_items
		SET category_id = $1, name = $2, description = $3, price = $4, icon = $5, icon_bg_class = $6, image_url = $7, tag = $8, is_available = $9, is_best_seller = $10, updated_at = NOW()
		WHERE id = $11
	`
	_, err := r.db.Exec(ctx, query, m.CategoryID, m.Name, m.Description, m.Price, m.Icon, m.IconBgClass, m.ImageURL, m.Tag, m.IsAvailable, m.IsBestSeller, m.ID)
	return err
}

func (r *Repository) ToggleMenuItemAvailability(ctx context.Context, id uuid.UUID, isAvailable bool) error {
	query := `UPDATE menu_items SET is_available = $1, updated_at = NOW() WHERE id = $2`
	_, err := r.db.Exec(ctx, query, isAvailable, id)
	return err
}

func (r *Repository) ToggleMenuItemBestSeller(ctx context.Context, id uuid.UUID, isBestSeller bool) error {
	query := `UPDATE menu_items SET is_best_seller = $1, updated_at = NOW() WHERE id = $2`
	_, err := r.db.Exec(ctx, query, isBestSeller, id)
	return err
}

func (r *Repository) ListBestSellerMenuItems(ctx context.Context, branchID *uuid.UUID) ([]model.MenuItem, error) {
	var query string
	var args []any

	if branchID != nil {
		query = `
			SELECT m.id, m.branch_id, m.category_id, m.name, m.description, m.price, m.icon, m.icon_bg_class,
			       m.image_url, m.tag, m.is_available, m.sort_order, m.is_best_seller, m.created_at, m.updated_at,
			       c.name, c.slug, c.emoji,
			       b.name, b.slug
			FROM menu_items m
			JOIN categories c ON m.category_id = c.id
			JOIN branches b ON m.branch_id = b.id
			WHERE m.branch_id = $1 AND m.is_best_seller = true AND m.is_available = true
			ORDER BY m.sort_order ASC, m.name ASC
		`
		args = append(args, *branchID)
	} else {
		query = `
			SELECT m.id, m.branch_id, m.category_id, m.name, m.description, m.price, m.icon, m.icon_bg_class,
			       m.image_url, m.tag, m.is_available, m.sort_order, m.is_best_seller, m.created_at, m.updated_at,
			       c.name, c.slug, c.emoji,
			       b.name, b.slug
			FROM menu_items m
			JOIN categories c ON m.category_id = c.id
			JOIN branches b ON m.branch_id = b.id
			WHERE m.is_best_seller = true AND m.is_available = true
			ORDER BY b.name ASC, m.sort_order ASC, m.name ASC
		`
	}

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.MenuItem, 0)
	for rows.Next() {
		var m model.MenuItem
		var catName, catSlug, catEmoji string
		var branchName, branchSlug string
		if err := rows.Scan(
			&m.ID, &m.BranchID, &m.CategoryID, &m.Name, &m.Description, &m.Price, &m.Icon, &m.IconBgClass,
			&m.ImageURL, &m.Tag, &m.IsAvailable, &m.SortOrder, &m.IsBestSeller, &m.CreatedAt, &m.UpdatedAt,
			&catName, &catSlug, &catEmoji,
			&branchName, &branchSlug,
		); err != nil {
			return nil, err
		}
		m.Category = &model.Category{
			ID:    m.CategoryID,
			Name:  catName,
			Slug:  catSlug,
			Emoji: catEmoji,
		}
		m.BranchName = branchName
		m.BranchSlug = branchSlug
		items = append(items, m)
	}

	// Fallback to tagged items if no items have is_best_seller = true
	if len(items) == 0 {
		var fallbackQuery string
		var fbArgs []any
		if branchID != nil {
			fallbackQuery = `
				SELECT m.id, m.branch_id, m.category_id, m.name, m.description, m.price, m.icon, m.icon_bg_class,
				       m.image_url, m.tag, m.is_available, m.sort_order, m.is_best_seller, m.created_at, m.updated_at,
				       c.name, c.slug, c.emoji,
				       b.name, b.slug
				FROM menu_items m
				JOIN categories c ON m.category_id = c.id
				JOIN branches b ON m.branch_id = b.id
				WHERE m.branch_id = $1 AND m.is_available = true AND (m.tag ILIKE '%best%' OR m.tag ILIKE '%favorit%')
				ORDER BY m.sort_order ASC, m.name ASC
				LIMIT 12
			`
			fbArgs = append(fbArgs, *branchID)
		} else {
			fallbackQuery = `
				SELECT m.id, m.branch_id, m.category_id, m.name, m.description, m.price, m.icon, m.icon_bg_class,
				       m.image_url, m.tag, m.is_available, m.sort_order, m.is_best_seller, m.created_at, m.updated_at,
				       c.name, c.slug, c.emoji,
				       b.name, b.slug
				FROM menu_items m
				JOIN categories c ON m.category_id = c.id
				JOIN branches b ON m.branch_id = b.id
				WHERE m.is_available = true AND (m.tag ILIKE '%best%' OR m.tag ILIKE '%favorit%')
				ORDER BY b.name ASC, m.sort_order ASC, m.name ASC
				LIMIT 18
			`
		}
		fbRows, fbErr := r.db.Query(ctx, fallbackQuery, fbArgs...)
		if fbErr == nil {
			defer fbRows.Close()
			for fbRows.Next() {
				var m model.MenuItem
				var catName, catSlug, catEmoji string
				var branchName, branchSlug string
				if err := fbRows.Scan(
					&m.ID, &m.BranchID, &m.CategoryID, &m.Name, &m.Description, &m.Price, &m.Icon, &m.IconBgClass,
					&m.ImageURL, &m.Tag, &m.IsAvailable, &m.SortOrder, &m.IsBestSeller, &m.CreatedAt, &m.UpdatedAt,
					&catName, &catSlug, &catEmoji,
					&branchName, &branchSlug,
				); err == nil {
					m.Category = &model.Category{
						ID:    m.CategoryID,
						Name:  catName,
						Slug:  catSlug,
						Emoji: catEmoji,
					}
					m.BranchName = branchName
					m.BranchSlug = branchSlug
					items = append(items, m)
				}
			}
		}
	}

	return items, nil
}

func (r *Repository) DeleteMenuItem(ctx context.Context, id uuid.UUID) error {
	query := `DELETE FROM menu_items WHERE id = $1`
	_, err := r.db.Exec(ctx, query, id)
	return err
}

// ---------------------------------------------------------------------
// Order Repository
// ---------------------------------------------------------------------
func (r *Repository) NextOrderNumber(ctx context.Context, tx pgx.Tx, branchSlug string) (string, error) {
	var seq int
	err := tx.QueryRow(ctx, `SELECT nextval('order_number_seq')`).Scan(&seq)
	if err != nil {
		return "", err
	}
	dateStr := time.Now().Format("20060102")
	prefix := strings.ToUpper(strings.TrimSpace(branchSlug))
	prefix = strings.Map(func(r rune) rune {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return -1
	}, prefix)
	if prefix == "" {
		prefix = "OUTLET"
	}
	return fmt.Sprintf("%s-%s-%04d", prefix, dateStr, seq), nil
}

func (r *Repository) CreateOrder(ctx context.Context, tx pgx.Tx, order *model.Order) error {
	query := `
		INSERT INTO orders (
			order_number, user_id, branch_id, order_type, status,
			customer_name, customer_phone, delivery_address, delivery_notes,
			delivery_lat, delivery_lon, delivery_distance_km,
			subtotal, delivery_fee, service_fee, discount, grand_total,
			promo_code, scheduled_at,
			courier_company, courier_type, courier_name, version,
			utm_source, utm_medium, utm_campaign
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, 1, $23, $24, $25
		) RETURNING id, version, created_at, updated_at
	`
	err := tx.QueryRow(ctx, query,
		order.OrderNumber, order.UserID, order.BranchID, order.OrderType, order.Status,
		order.CustomerName, order.CustomerPhone, order.DeliveryAddress, order.DeliveryNotes,
		order.DeliveryLat, order.DeliveryLon, order.DeliveryDistanceKm,
		order.Subtotal, order.DeliveryFee, order.ServiceFee, order.Discount, order.GrandTotal,
		order.PromoCode, order.ScheduledAt,
		order.CourierCompany, order.CourierType, order.CourierName,
		order.UTMSource, order.UTMMedium, order.UTMCampaign,
	).Scan(&order.ID, &order.Version, &order.CreatedAt, &order.UpdatedAt)
	if err != nil {
		return err
	}

	// Insert items
	itemQuery := `
		INSERT INTO order_items (order_id, menu_item_id, item_name, item_price, item_icon, quantity, notes, line_total)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id, created_at
	`
	for i := range order.Items {
		item := &order.Items[i]
		item.OrderID = order.ID
		err = tx.QueryRow(ctx, itemQuery,
			item.OrderID, item.MenuItemID, item.ItemName, item.ItemPrice, item.ItemIcon,
			item.Quantity, item.Notes, item.LineTotal,
		).Scan(&item.ID, &item.CreatedAt)
		if err != nil {
			return err
		}
	}

	// Add initial history
	_, err = tx.Exec(ctx, `INSERT INTO order_status_history (order_id, to_status, notes) VALUES ($1, $2, $3)`,
		order.ID, order.Status, "Pesanan dibuat")
	return err
}

func (r *Repository) FindOrderByID(ctx context.Context, id uuid.UUID) (*model.Order, error) {
	query := `
		SELECT o.id, o.order_number, o.user_id, o.branch_id, o.order_type, o.status,
		       o.customer_name, o.customer_phone, o.delivery_address, o.delivery_notes,
		       o.delivery_lat, o.delivery_lon, o.delivery_distance_km,
		       o.subtotal, o.delivery_fee, o.service_fee, o.discount, o.grand_total,
		       o.promo_code, o.scheduled_at,
		       o.courier_company, o.courier_type, o.courier_name,
		       o.biteship_order_id, o.biteship_tracking_id, o.biteship_waybill_id,
		       o.biteship_tracking_url, o.biteship_status,
		       o.driver_name, o.driver_phone, o.driver_plate, o.driver_photo_url,
		       o.courier_dispatched_at,
		       o.acknowledged_at, o.rejection_reason, o.version, o.created_at, o.updated_at,
		       b.name, b.slug, b.address, b.phone, b.latitude, b.longitude, COALESCE(bs.whatsapp_number, '')
		FROM orders o
		JOIN branches b ON o.branch_id = b.id
		LEFT JOIN branch_settings bs ON bs.branch_id = b.id
		WHERE o.id = $1
	`
	var o model.Order
	var bName, bSlug, bAddr, bPhone, bWhatsApp string
	var bLat, bLon float64
	err := r.db.QueryRow(ctx, query, id).Scan(
		&o.ID, &o.OrderNumber, &o.UserID, &o.BranchID, &o.OrderType, &o.Status,
		&o.CustomerName, &o.CustomerPhone, &o.DeliveryAddress, &o.DeliveryNotes,
		&o.DeliveryLat, &o.DeliveryLon, &o.DeliveryDistanceKm,
		&o.Subtotal, &o.DeliveryFee, &o.ServiceFee, &o.Discount, &o.GrandTotal,
		&o.PromoCode, &o.ScheduledAt,
		&o.CourierCompany, &o.CourierType, &o.CourierName,
		&o.BiteshipOrderID, &o.BiteshipTrackingID, &o.BiteshipWaybillID,
		&o.BiteshipTrackingURL, &o.BiteshipStatus,
		&o.DriverName, &o.DriverPhone, &o.DriverPlate, &o.DriverPhotoURL,
		&o.CourierDispatchedAt,
		&o.AcknowledgedAt, &o.RejectionReason, &o.Version, &o.CreatedAt, &o.UpdatedAt,
		&bName, &bSlug, &bAddr, &bPhone, &bLat, &bLon, &bWhatsApp,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o.Branch = &model.Branch{
		ID:             o.BranchID,
		Name:           bName,
		Slug:           bSlug,
		Address:        bAddr,
		Phone:          bPhone,
		Latitude:       bLat,
		Longitude:      bLon,
		WhatsappNumber: bWhatsApp,
	}

	// Fetch items
	items, err := r.ListOrderItems(ctx, o.ID)
	if err != nil {
		return nil, err
	}
	o.Items = items

	// Fetch payment
	p, err := r.FindPaymentByOrderID(ctx, o.ID)
	if err != nil {
		return nil, err
	}
	o.Payment = p
	feedback, err := r.FindOrderFeedback(ctx, o.ID)
	if err != nil {
		return nil, err
	}
	o.Feedback = feedback

	isFirst, err := r.IsFirstOrderForCustomer(ctx, o.ID, o.UserID, o.CustomerPhone, o.CreatedAt)
	if err == nil {
		o.IsFirstOrder = isFirst
	}

	return &o, nil
}

// IsFirstOrderForCustomer checks if an order is the customer's first order (no prior non-cancelled orders
// and no previous app rating submitted).
func (r *Repository) IsFirstOrderForCustomer(ctx context.Context, orderID uuid.UUID, userID *uuid.UUID, customerPhone string, createdAt time.Time) (bool, error) {
	var priorCount int
	var err error
	if userID != nil {
		query := `
			SELECT COUNT(*)
			FROM orders
			WHERE (user_id = $1 OR customer_phone = $2)
			  AND id != $3
			  AND created_at <= $4
			  AND status NOT IN ('cancelled', 'rejected')
		`
		err = r.db.QueryRow(ctx, query, *userID, customerPhone, orderID, createdAt).Scan(&priorCount)
	} else {
		query := `
			SELECT COUNT(*)
			FROM orders
			WHERE customer_phone = $1
			  AND id != $2
			  AND created_at <= $3
			  AND status NOT IN ('cancelled', 'rejected')
		`
		err = r.db.QueryRow(ctx, query, customerPhone, orderID, createdAt).Scan(&priorCount)
	}
	if err != nil {
		return false, err
	}
	if priorCount > 0 {
		return false, nil
	}

	// Also check if customer has ever submitted an app rating on another order
	var appRatingCount int
	if userID != nil {
		query := `
			SELECT COUNT(*)
			FROM order_feedback f
			JOIN orders ord ON ord.id = f.order_id
			WHERE (ord.user_id = $1 OR ord.customer_phone = $2)
			  AND f.order_id != $3
			  AND f.app_rating IS NOT NULL
		`
		_ = r.db.QueryRow(ctx, query, *userID, customerPhone, orderID).Scan(&appRatingCount)
	} else {
		query := `
			SELECT COUNT(*)
			FROM order_feedback f
			JOIN orders ord ON ord.id = f.order_id
			WHERE ord.customer_phone = $1
			  AND f.order_id != $2
			  AND f.app_rating IS NOT NULL
		`
		_ = r.db.QueryRow(ctx, query, customerPhone, orderID).Scan(&appRatingCount)
	}

	return (appRatingCount == 0), nil
}

func (r *Repository) EnsureFeedbackSchema(ctx context.Context) {
	_, _ = r.db.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS order_feedback (
			order_id UUID PRIMARY KEY REFERENCES orders(id) ON DELETE CASCADE,
			rating SMALLINT NOT NULL CHECK (rating BETWEEN 1 AND 5),
			resto_rating SMALLINT CHECK (resto_rating IS NULL OR (resto_rating BETWEEN 1 AND 5)),
			app_rating SMALLINT CHECK (app_rating IS NULL OR (app_rating BETWEEN 1 AND 5)),
			resto_reason TEXT,
			app_reason TEXT,
			comment TEXT,
			items_feedback JSONB NOT NULL DEFAULT '[]'::jsonb,
			created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
		);
		ALTER TABLE order_feedback
			ADD COLUMN IF NOT EXISTS resto_rating SMALLINT CHECK (resto_rating IS NULL OR (resto_rating BETWEEN 1 AND 5)),
			ADD COLUMN IF NOT EXISTS app_rating SMALLINT CHECK (app_rating IS NULL OR (app_rating BETWEEN 1 AND 5)),
			ADD COLUMN IF NOT EXISTS resto_reason TEXT,
			ADD COLUMN IF NOT EXISTS app_reason TEXT,
			ADD COLUMN IF NOT EXISTS items_feedback JSONB NOT NULL DEFAULT '[]'::jsonb;
		ALTER TABLE order_items
			ADD COLUMN IF NOT EXISTS rating SMALLINT CHECK (rating IS NULL OR (rating BETWEEN 1 AND 5)),
			ADD COLUMN IF NOT EXISTS review_reason TEXT;
	`)
}

func (r *Repository) EnsureStaffCredentialsSchema(ctx context.Context) {
	_, _ = r.db.Exec(ctx, `
		ALTER TABLE users ADD COLUMN IF NOT EXISTS email VARCHAR(255);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_users_email ON users(LOWER(email)) WHERE email IS NOT NULL;
		ALTER TABLE users ADD COLUMN IF NOT EXISTS username VARCHAR(100);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_users_username ON users(LOWER(username)) WHERE username IS NOT NULL;
		UPDATE users SET username = 'owner' WHERE email = 'owner@cafeolga.id' AND (username IS NULL OR username = '');
		UPDATE users SET username = 'admin.kerten' WHERE email = 'admin.kerten@cafeolga.id' AND (username IS NULL OR username = '');
		UPDATE users SET username = 'admin.makamhaji' WHERE email = 'admin.makamhaji@cafeolga.id' AND (username IS NULL OR username = '');
		UPDATE users SET username = 'admin.makdjan' WHERE email = 'admin.makdjan@cafeolga.id' AND (username IS NULL OR username = '');
	`)
}

func (r *Repository) FindOrderFeedback(ctx context.Context, orderID uuid.UUID) (*model.OrderFeedback, error) {
	query := `
		SELECT rating, resto_rating, app_rating, resto_reason, app_reason, comment,
		       COALESCE(items_feedback, '[]'::jsonb), created_at, updated_at
		FROM order_feedback
		WHERE order_id = $1
	`
	var feedback model.OrderFeedback
	var itemsFeedbackRaw []byte
	err := r.db.QueryRow(ctx, query, orderID).Scan(
		&feedback.Rating,
		&feedback.RestoRating,
		&feedback.AppRating,
		&feedback.RestoReason,
		&feedback.AppReason,
		&feedback.Comment,
		&itemsFeedbackRaw,
		&feedback.CreatedAt,
		&feedback.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := decodeJSON(itemsFeedbackRaw, &feedback.ItemsFeedback); err != nil {
		return nil, fmt.Errorf("decode items_feedback: %w", err)
	}
	if feedback.ItemsFeedback == nil {
		feedback.ItemsFeedback = []model.OrderItemFeedback{}
	}
	return &feedback, nil
}

func (r *Repository) UpsertOrderFeedback(
	ctx context.Context,
	orderID uuid.UUID,
	rating int,
	restoRating *int,
	appRating *int,
	restoReason string,
	appReason string,
	comment string,
	itemsFeedback []model.OrderItemFeedback,
) (*model.OrderFeedback, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	itemsJSON, err := json.Marshal(itemsFeedback)
	if err != nil {
		itemsJSON = []byte("[]")
	}

	query := `
		INSERT INTO order_feedback (
			order_id, rating, resto_rating, app_rating, resto_reason, app_reason, comment, items_feedback
		)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), NULLIF($6, ''), NULLIF($7, ''), $8)
		ON CONFLICT (order_id) DO UPDATE
		SET rating = EXCLUDED.rating,
		    resto_rating = EXCLUDED.resto_rating,
		    app_rating = EXCLUDED.app_rating,
		    resto_reason = EXCLUDED.resto_reason,
		    app_reason = EXCLUDED.app_reason,
		    comment = EXCLUDED.comment,
		    items_feedback = EXCLUDED.items_feedback,
		    updated_at = NOW()
		RETURNING rating, resto_rating, app_rating, resto_reason, app_reason, comment, items_feedback, created_at, updated_at
	`
	var feedback model.OrderFeedback
	var itemsFeedbackRaw []byte
	err = tx.QueryRow(ctx, query,
		orderID, rating, restoRating, appRating, restoReason, appReason, comment, itemsJSON,
	).Scan(
		&feedback.Rating,
		&feedback.RestoRating,
		&feedback.AppRating,
		&feedback.RestoReason,
		&feedback.AppReason,
		&feedback.Comment,
		&itemsFeedbackRaw,
		&feedback.CreatedAt,
		&feedback.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}

	if err := decodeJSON(itemsFeedbackRaw, &feedback.ItemsFeedback); err != nil {
		return nil, fmt.Errorf("decode items_feedback: %w", err)
	}
	if feedback.ItemsFeedback == nil {
		feedback.ItemsFeedback = []model.OrderItemFeedback{}
	}

	// Also update individual order_items for reporting/analytics
	for _, item := range itemsFeedback {
		if item.OrderItemID != uuid.Nil && item.Rating >= 1 && item.Rating <= 5 {
			var reasonStr *string
			if item.Reason != nil && strings.TrimSpace(*item.Reason) != "" {
				trimmed := strings.TrimSpace(*item.Reason)
				reasonStr = &trimmed
			}
			_, _ = tx.Exec(ctx,
				`UPDATE order_items SET rating = $1, review_reason = $2 WHERE id = $3 AND order_id = $4`,
				item.Rating, reasonStr, item.OrderItemID, orderID,
			)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &feedback, nil
}

func (r *Repository) FindOrderByOrderNumber(ctx context.Context, num string) (*model.Order, error) {
	query := `SELECT id FROM orders WHERE order_number = $1`
	var id uuid.UUID
	err := r.db.QueryRow(ctx, query, num).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r.FindOrderByID(ctx, id)
}

func (r *Repository) ListOrderItems(ctx context.Context, orderID uuid.UUID) ([]model.OrderItem, error) {
	query := `SELECT id, order_id, menu_item_id, item_name, item_price, item_icon, quantity, notes, line_total, rating, review_reason, created_at FROM order_items WHERE order_id = $1`
	rows, err := r.db.Query(ctx, query, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]model.OrderItem, 0)
	for rows.Next() {
		var it model.OrderItem
		if err := rows.Scan(
			&it.ID, &it.OrderID, &it.MenuItemID, &it.ItemName, &it.ItemPrice, &it.ItemIcon,
			&it.Quantity, &it.Notes, &it.LineTotal, &it.Rating, &it.ReviewReason, &it.CreatedAt,
		); err != nil {
			return nil, err
		}
		list = append(list, it)
	}
	return list, nil
}

// ListOrdersForCustomer backs the customer's own order history, scoped to the
// signed-in account.
func (r *Repository) ListOrdersForCustomer(ctx context.Context, userID uuid.UUID, limit, offset int) ([]model.Order, int, error) {
	return r.listOrders(ctx, orderFilter{UserID: &userID}, limit, offset)
}

func (r *Repository) ListOrders(ctx context.Context, branchID *uuid.UUID, status, orderType, search string, dateFrom, dateTo *time.Time, includeActive bool, limit, offset int) ([]model.Order, int, error) {
	return r.listOrders(ctx, orderFilter{
		BranchID:      branchID,
		Status:        status,
		OrderType:     orderType,
		Search:        search,
		DateFrom:      dateFrom,
		DateTo:        dateTo,
		IncludeActive: includeActive,
	}, limit, offset)
}

// CountOrdersByStatus supplies the badges on the admin status filters. It is
// deliberately independent of the currently selected status/search term so
// staff can see where work is waiting before switching tabs, while respecting
// the active date and order type filter.
func (r *Repository) CountOrdersByStatus(ctx context.Context, branchID *uuid.UUID, orderType string, dateFrom, dateTo *time.Time, includeActive bool) (map[string]int, error) {
	query := `SELECT o.status, COUNT(*) FROM orders o WHERE o.status != 'pending'`
	args := []any{}
	idx := 1

	if branchID != nil {
		query += fmt.Sprintf(` AND o.branch_id = $%d`, idx)
		args = append(args, *branchID)
		idx++
	}
	if normType := normalizeOrderTypeFilter(orderType); normType != "" {
		query += fmt.Sprintf(` AND o.order_type = $%d`, idx)
		args = append(args, normType)
		idx++
	}
	dateClause, dateArgs, nextIdx := buildOrderDateClause(dateFrom, dateTo, includeActive, idx)
	if dateClause != "" {
		query += " AND " + dateClause
		args = append(args, dateArgs...)
		idx = nextIdx
	}
	query += ` GROUP BY o.status`

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := make(map[string]int)
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return nil, err
		}
		counts[status] = count
	}
	return counts, rows.Err()
}

type orderFilter struct {
	BranchID      *uuid.UUID
	UserID        *uuid.UUID
	Status        string
	OrderType     string
	Search        string
	DateFrom      *time.Time
	DateTo        *time.Time
	IncludeActive bool
}

func normalizeOrderTypeFilter(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "delivery", "pickup", "scheduled":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func buildOrderDateClause(dateFrom, dateTo *time.Time, includeActive bool, startIdx int) (string, []any, int) {
	if dateFrom == nil && dateTo == nil {
		return "", nil, startIdx
	}
	args := []any{}
	idx := startIdx

	if dateFrom != nil && dateTo != nil {
		fromIdx := idx
		toIdx := idx + 1
		args = append(args, *dateFrom, *dateTo)
		idx += 2

		clause := fmt.Sprintf(
			"((o.created_at >= $%d AND o.created_at < $%d) OR (o.scheduled_at IS NOT NULL AND o.scheduled_at >= $%d AND o.scheduled_at < $%d)",
			fromIdx, toIdx, fromIdx, toIdx,
		)
		if includeActive {
			activeCutoff := dateFrom.Add(-24 * time.Hour)
			activeIdx := idx
			args = append(args, activeCutoff)
			idx++
			clause += fmt.Sprintf(" OR (o.status = 'accepted' AND o.created_at >= $%d)", activeIdx)
		}
		clause += ")"
		return clause, args, idx
	}

	if dateFrom != nil {
		fromIdx := idx
		args = append(args, *dateFrom)
		idx++
		return fmt.Sprintf("(o.created_at >= $%d OR (o.scheduled_at IS NOT NULL AND o.scheduled_at >= $%d))", fromIdx, fromIdx), args, idx
	}

	toIdx := idx
	args = append(args, *dateTo)
	idx++
	return fmt.Sprintf("(o.created_at < $%d OR (o.scheduled_at IS NOT NULL AND o.scheduled_at < $%d))", toIdx, toIdx), args, idx
}

func (r *Repository) listOrders(ctx context.Context, f orderFilter, limit, offset int) ([]model.Order, int, error) {
	branchID, status, search := f.BranchID, f.Status, f.Search
	baseQuery := `FROM orders o JOIN branches b ON o.branch_id = b.id LEFT JOIN branch_settings bs ON bs.branch_id = b.id WHERE 1=1`
	args := []any{}
	idx := 1

	if f.UserID != nil {
		baseQuery += fmt.Sprintf(" AND o.user_id = $%d", idx)
		args = append(args, *f.UserID)
		idx++
	}
	if branchID != nil {
		baseQuery += fmt.Sprintf(" AND o.branch_id = $%d", idx)
		args = append(args, *branchID)
		idx++
	}
	if f.UserID == nil {
		// Admin orders list: do not include unpaid pending orders under any circumstances
		baseQuery += " AND o.status != 'pending'"
	}
	if normType := normalizeOrderTypeFilter(f.OrderType); normType != "" {
		baseQuery += fmt.Sprintf(" AND o.order_type = $%d", idx)
		args = append(args, normType)
		idx++
	}
	if status != "" && status != "all" {
		if f.UserID == nil && status == "pending" {
			baseQuery += " AND 1=0"
		} else if f.UserID == nil && status == "active" {
			baseQuery += " AND o.status IN " + activePendingStatuses
		} else {
			baseQuery += fmt.Sprintf(" AND o.status = $%d", idx)
			args = append(args, status)
			idx++
		}
	} else if f.UserID == nil {
		// Admin "Semua" view excludes cancelled orders so spam cancellations
		// stay isolated in the dedicated "Dibatalkan" tab.
		baseQuery += " AND o.status != 'cancelled'"
	}
	if dateClause, dateArgs, nextIdx := buildOrderDateClause(f.DateFrom, f.DateTo, f.IncludeActive, idx); dateClause != "" {
		baseQuery += " AND " + dateClause
		args = append(args, dateArgs...)
		idx = nextIdx
	}
	if search != "" {
		baseQuery += fmt.Sprintf(" AND (o.order_number ILIKE $%d OR o.customer_name ILIKE $%d OR o.customer_phone ILIKE $%d)", idx, idx, idx)
		args = append(args, "%"+search+"%")
		idx++
	}

	var total int
	err := r.db.QueryRow(ctx, "SELECT count(*) "+baseQuery, args...).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	selectQuery := `
		SELECT o.id, o.order_number, o.user_id, o.branch_id, o.order_type, o.status,
		       o.customer_name, o.customer_phone, o.delivery_address, o.delivery_notes,
		       o.delivery_lat, o.delivery_lon, o.delivery_distance_km,
		       o.subtotal, o.delivery_fee, o.service_fee, o.discount, o.grand_total,
		       o.promo_code, o.scheduled_at,
		       o.courier_company, o.courier_type, o.courier_name,
		       o.biteship_order_id, o.biteship_tracking_id, o.biteship_waybill_id,
		       o.biteship_tracking_url, o.biteship_status,
		       o.driver_name, o.driver_phone, o.driver_plate, o.driver_photo_url,
		       o.courier_dispatched_at,
		       o.acknowledged_at, o.rejection_reason, o.version, o.created_at, o.updated_at,
		       b.name, b.slug, b.address, b.phone, b.latitude, b.longitude, COALESCE(bs.whatsapp_number, '')
		` + baseQuery + fmt.Sprintf(
		" ORDER BY COALESCE(CASE WHEN o.order_type = 'scheduled' THEN o.scheduled_at END, o.created_at) DESC, o.created_at DESC LIMIT $%d OFFSET $%d",
		idx, idx+1,
	)

	args = append(args, limit, offset)
	rows, err := r.db.Query(ctx, selectQuery, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	orders := make([]model.Order, 0)
	for rows.Next() {
		var o model.Order
		var bName, bSlug, bAddr, bPhone, bWhatsApp string
		var bLat, bLon float64
		if err := rows.Scan(
			&o.ID, &o.OrderNumber, &o.UserID, &o.BranchID, &o.OrderType, &o.Status,
			&o.CustomerName, &o.CustomerPhone, &o.DeliveryAddress, &o.DeliveryNotes,
			&o.DeliveryLat, &o.DeliveryLon, &o.DeliveryDistanceKm,
			&o.Subtotal, &o.DeliveryFee, &o.ServiceFee, &o.Discount, &o.GrandTotal,
			&o.PromoCode, &o.ScheduledAt,
			&o.CourierCompany, &o.CourierType, &o.CourierName,
			&o.BiteshipOrderID, &o.BiteshipTrackingID, &o.BiteshipWaybillID,
			&o.BiteshipTrackingURL, &o.BiteshipStatus,
			&o.DriverName, &o.DriverPhone, &o.DriverPlate, &o.DriverPhotoURL,
			&o.CourierDispatchedAt,
			&o.AcknowledgedAt, &o.RejectionReason, &o.Version, &o.CreatedAt, &o.UpdatedAt,
			&bName, &bSlug, &bAddr, &bPhone, &bLat, &bLon, &bWhatsApp,
		); err != nil {
			return nil, 0, err
		}
		o.Branch = &model.Branch{
			ID:             o.BranchID,
			Name:           bName,
			Slug:           bSlug,
			Address:        bAddr,
			Phone:          bPhone,
			Latitude:       bLat,
			Longitude:      bLon,
			WhatsappNumber: bWhatsApp,
		}
		orders = append(orders, o)
	}

	// Attach items and payments in one round trip each rather than a query per order.
	if err := r.attachOrderItems(ctx, orders); err != nil {
		return nil, 0, err
	}
	if err := r.attachOrderPayments(ctx, orders); err != nil {
		return nil, 0, err
	}

	return orders, total, nil
}

// attachOrderPayments loads the payment rows for a page of orders with a single
// query and fills them in place.
func (r *Repository) attachOrderPayments(ctx context.Context, orders []model.Order) error {
	if len(orders) == 0 {
		return nil
	}

	ids := make([]uuid.UUID, len(orders))
	index := make(map[uuid.UUID]int, len(orders))
	for i := range orders {
		ids[i] = orders[i].ID
		index[orders[i].ID] = i
	}

	query := `
		SELECT id, order_id, midtrans_order_id, payment_method, payment_type, status, amount,
		       idempotency_key, snap_token, snap_redirect_url, qr_string, midtrans_transaction_id,
		       paid_at, expires_at, refund_amount, refund_reason, refunded_at, refunded_by,
		       created_at, updated_at
		FROM payments
		WHERE order_id = ANY($1)
	`
	rows, err := r.db.Query(ctx, query, ids)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var p model.Payment
		if err := rows.Scan(
			&p.ID, &p.OrderID, &p.MidtransOrderID, &p.PaymentMethod, &p.PaymentType, &p.Status, &p.Amount,
			&p.IdempotencyKey, &p.SnapToken, &p.SnapRedirectURL, &p.QRString, &p.MidtransTransactionID,
			&p.PaidAt, &p.ExpiresAt, &p.RefundAmount, &p.RefundReason, &p.RefundedAt, &p.RefundedBy,
			&p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return err
		}
		if i, ok := index[p.OrderID]; ok {
			pCopy := p
			orders[i].Payment = &pCopy
		}
	}
	return rows.Err()
}

// attachOrderItems loads the line items for a page of orders with a single
// query and fills them in place.
func (r *Repository) attachOrderItems(ctx context.Context, orders []model.Order) error {
	if len(orders) == 0 {
		return nil
	}

	ids := make([]uuid.UUID, len(orders))
	index := make(map[uuid.UUID]int, len(orders))
	for i := range orders {
		ids[i] = orders[i].ID
		index[orders[i].ID] = i
	}

	query := `
		SELECT id, order_id, menu_item_id, item_name, item_price, item_icon, quantity, notes, line_total, created_at
		FROM order_items
		WHERE order_id = ANY($1)
		ORDER BY created_at ASC, id ASC
	`
	rows, err := r.db.Query(ctx, query, ids)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var it model.OrderItem
		if err := rows.Scan(
			&it.ID, &it.OrderID, &it.MenuItemID, &it.ItemName, &it.ItemPrice, &it.ItemIcon,
			&it.Quantity, &it.Notes, &it.LineTotal, &it.CreatedAt,
		); err != nil {
			return err
		}
		if i, ok := index[it.OrderID]; ok {
			orders[i].Items = append(orders[i].Items, it)
		}
	}
	return rows.Err()
}

func (r *Repository) UpdateOrderStatus(ctx context.Context, tx pgx.Tx, orderID uuid.UUID, newStatus string, rejectionReason string, expectedVersion int) error {
	query := `
		UPDATE orders
		SET status = $1, rejection_reason = $2, version = version + 1, updated_at = NOW()
		WHERE id = $3 AND version = $4
	`
	res, err := tx.Exec(ctx, query, newStatus, rejectionReason, orderID, expectedVersion)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return apperror.ErrConcurrentModification
	}

	// Insert history
	_, err = tx.Exec(ctx, `INSERT INTO order_status_history (order_id, to_status, notes) VALUES ($1, $2, $3)`,
		orderID, newStatus, rejectionReason)
	return err
}

func (r *Repository) FindOrderByBiteshipOrderID(ctx context.Context, biteshipOrderID string) (*model.Order, error) {
	var id uuid.UUID
	err := r.db.QueryRow(ctx, `SELECT id FROM orders WHERE biteship_order_id = $1`, biteshipOrderID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r.FindOrderByID(ctx, id)
}

func (r *Repository) SaveOrderCourierDispatch(
	ctx context.Context,
	tx pgx.Tx,
	orderID uuid.UUID,
	company, ctype, cname, biteshipOrderID, trackingID, waybillID, trackingURL, bStatus string,
	expectedVersion int,
) error {
	query := `
		UPDATE orders
		SET courier_company = $1,
		    courier_type = $2,
		    courier_name = $3,
		    biteship_order_id = $4,
		    biteship_tracking_id = NULLIF($5, ''),
		    biteship_waybill_id = NULLIF($6, ''),
		    biteship_tracking_url = NULLIF($7, ''),
		    biteship_status = NULLIF($8, ''),
		    driver_name = NULL,
		    driver_phone = NULL,
		    driver_plate = NULL,
		    driver_photo_url = NULL,
		    courier_dispatched_at = NOW(),
		    version = version + 1,
		    updated_at = NOW()
		WHERE id = $9 AND version = $10
	`
	res, err := tx.Exec(ctx, query, company, ctype, cname, biteshipOrderID, trackingID, waybillID, trackingURL, bStatus, orderID, expectedVersion)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return apperror.ErrConcurrentModification
	}
	return nil
}

func (r *Repository) UpdateOrderCourierWebhook(
	ctx context.Context,
	orderID uuid.UUID,
	bStatus, trackingID, waybillID, trackingURL, driverName, driverPhone, driverPlate, driverPhoto string,
) error {
	query := `
		UPDATE orders
		SET biteship_status = COALESCE(NULLIF($1, ''), biteship_status),
		    biteship_tracking_id = COALESCE(NULLIF($2, ''), biteship_tracking_id),
		    biteship_waybill_id = COALESCE(NULLIF($3, ''), biteship_waybill_id),
		    biteship_tracking_url = COALESCE(NULLIF($4, ''), biteship_tracking_url),
		    driver_name = COALESCE(NULLIF($5, ''), driver_name),
		    driver_phone = COALESCE(NULLIF($6, ''), driver_phone),
		    driver_plate = COALESCE(NULLIF($7, ''), driver_plate),
		    driver_photo_url = COALESCE(NULLIF($8, ''), driver_photo_url),
		    updated_at = NOW()
		WHERE id = $9
	`
	_, err := r.db.Exec(ctx, query, bStatus, trackingID, waybillID, trackingURL, driverName, driverPhone, driverPlate, driverPhoto, orderID)
	return err
}

// ---------------------------------------------------------------------
// Payment Repository (With Idempotency & Locking)
// ---------------------------------------------------------------------
func (r *Repository) FindPaymentByOrderID(ctx context.Context, orderID uuid.UUID) (*model.Payment, error) {
	query := `
		SELECT id, order_id, midtrans_order_id, payment_method, payment_type, status, amount,
		       idempotency_key, snap_token, snap_redirect_url, qr_string, midtrans_transaction_id,
		       paid_at, expires_at, refund_amount, refund_reason, refunded_at, refunded_by,
		       created_at, updated_at
		FROM payments WHERE order_id = $1
	`
	var p model.Payment
	err := r.db.QueryRow(ctx, query, orderID).Scan(
		&p.ID, &p.OrderID, &p.MidtransOrderID, &p.PaymentMethod, &p.PaymentType, &p.Status, &p.Amount,
		&p.IdempotencyKey, &p.SnapToken, &p.SnapRedirectURL, &p.QRString, &p.MidtransTransactionID,
		&p.PaidAt, &p.ExpiresAt, &p.RefundAmount, &p.RefundReason, &p.RefundedAt, &p.RefundedBy,
		&p.CreatedAt, &p.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// FindPaymentByMidtransOrderID resolves a gateway notification to its payment.
func (r *Repository) FindPaymentByMidtransOrderID(ctx context.Context, midtransOrderID string) (*model.Payment, error) {
	query := `
		SELECT id, order_id, midtrans_order_id, payment_method, payment_type, status, amount,
		       idempotency_key, snap_token, snap_redirect_url, qr_string, midtrans_transaction_id,
		       paid_at, expires_at, refund_amount, refund_reason, refunded_at, refunded_by,
		       created_at, updated_at
		FROM payments WHERE midtrans_order_id = $1
	`
	var p model.Payment
	err := r.db.QueryRow(ctx, query, midtransOrderID).Scan(
		&p.ID, &p.OrderID, &p.MidtransOrderID, &p.PaymentMethod, &p.PaymentType, &p.Status, &p.Amount,
		&p.IdempotencyKey, &p.SnapToken, &p.SnapRedirectURL, &p.QRString, &p.MidtransTransactionID,
		&p.PaidAt, &p.ExpiresAt, &p.RefundAmount, &p.RefundReason, &p.RefundedAt, &p.RefundedBy,
		&p.CreatedAt, &p.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (r *Repository) FindPaymentByIdempotencyKey(ctx context.Context, key string) (*model.Payment, error) {
	query := `
		SELECT id, order_id, midtrans_order_id, payment_method, payment_type, status, amount,
		       idempotency_key, snap_token, snap_redirect_url, qr_string, midtrans_transaction_id,
		       paid_at, expires_at, created_at, updated_at
		FROM payments WHERE idempotency_key = $1
	`
	var p model.Payment
	err := r.db.QueryRow(ctx, query, key).Scan(
		&p.ID, &p.OrderID, &p.MidtransOrderID, &p.PaymentMethod, &p.PaymentType, &p.Status, &p.Amount,
		&p.IdempotencyKey, &p.SnapToken, &p.SnapRedirectURL, &p.QRString, &p.MidtransTransactionID,
		&p.PaidAt, &p.ExpiresAt, &p.CreatedAt, &p.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (r *Repository) CreatePayment(ctx context.Context, tx pgx.Tx, p *model.Payment) error {
	query := `
		INSERT INTO payments (
			order_id, midtrans_order_id, payment_method, payment_type, status, amount,
			idempotency_key, snap_token, snap_redirect_url, qr_string, expires_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING id, created_at, updated_at
	`
	return tx.QueryRow(ctx, query,
		p.OrderID, p.MidtransOrderID, p.PaymentMethod, p.PaymentType, p.Status, p.Amount,
		p.IdempotencyKey, p.SnapToken, p.SnapRedirectURL, p.QRString, p.ExpiresAt,
	).Scan(&p.ID, &p.CreatedAt, &p.UpdatedAt)
}

// ReplacePayment starts a new payment attempt on an order whose previous
// attempt expired or was cancelled. payments.order_id is unique, so the row is
// reused rather than a second one inserted. A settled or refunded payment is
// never overwritten.
func (r *Repository) ReplacePayment(ctx context.Context, tx pgx.Tx, p *model.Payment) error {
	query := `
		UPDATE payments
		SET midtrans_order_id = $1, payment_method = $2, payment_type = $3, status = $4, amount = $5,
		    idempotency_key = $6, snap_token = $7, snap_redirect_url = $8, qr_string = $9,
		    midtrans_transaction_id = NULL, midtrans_response = NULL, paid_at = NULL,
		    expires_at = $10, updated_at = NOW()
		WHERE order_id = $11 AND status IN ('pending', 'expire', 'cancel')
		RETURNING id, created_at, updated_at
	`
	err := tx.QueryRow(ctx, query,
		p.MidtransOrderID, p.PaymentMethod, p.PaymentType, p.Status, p.Amount,
		p.IdempotencyKey, p.SnapToken, p.SnapRedirectURL, p.QRString, p.ExpiresAt, p.OrderID,
	).Scan(&p.ID, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return apperror.Conflict("status pembayaran berubah, silakan muat ulang")
	}
	return err
}

func (r *Repository) UpdatePaymentStatus(ctx context.Context, tx pgx.Tx, midtransOrderID string, status string, txID string, responseJSON map[string]any, paidAt *time.Time) error {
	jsonBytes, err := json.Marshal(responseJSON)
	if err != nil {
		return fmt.Errorf("encode midtrans response: %w", err)
	}
	query := `
		UPDATE payments
		SET status = $1, midtrans_transaction_id = $2, midtrans_response = $3,
		    paid_at = COALESCE(paid_at, $4), updated_at = NOW()
		WHERE midtrans_order_id = $5
		  AND status <> 'refund'
		  AND (status <> 'settlement' OR $1::text = 'settlement')
	`
	_, err = tx.Exec(ctx, query, status, txID, jsonBytes, paidAt, midtransOrderID)
	return err
}

// RecordRefund persists a confirmed Midtrans refund on the payment row.
// refundedBy is nil-able so a system-initiated refund can still be recorded.
func (r *Repository) RecordRefund(ctx context.Context, tx pgx.Tx, orderID uuid.UUID, amount int, reason string, refundedBy *uuid.UUID, responseJSON map[string]any) error {
	jsonBytes, err := json.Marshal(responseJSON)
	if err != nil {
		return fmt.Errorf("encode midtrans response: %w", err)
	}
	query := `
		UPDATE payments
		SET status = 'refund', refund_amount = refund_amount + $1, refund_reason = $2,
		    refunded_at = NOW(), refunded_by = $3, midtrans_refund_response = $4, updated_at = NOW()
		WHERE order_id = $5
	`
	res, err := tx.Exec(ctx, query, amount, reason, refundedBy, jsonBytes, orderID)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return apperror.ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------------
// Promo Repository
// ---------------------------------------------------------------------
func (r *Repository) FindPromoByCode(ctx context.Context, code string) (*model.Promo, error) {
	query := `
		SELECT id, code, type, discount_amount, is_active, min_spend,
		       valid_from, valid_until, max_redemptions, redemption_count, created_at
		FROM promos WHERE UPPER(code) = UPPER($1)
	`
	var p model.Promo
	err := r.db.QueryRow(ctx, query, code).Scan(
		&p.ID, &p.Code, &p.Type, &p.DiscountAmount, &p.IsActive, &p.MinSpend,
		&p.ValidFrom, &p.ValidUntil, &p.MaxRedemptions, &p.RedemptionCount, &p.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ---------------------------------------------------------------------
// Branch Settings Repository
// ---------------------------------------------------------------------
func (r *Repository) FindSettingsByBranchID(ctx context.Context, branchID uuid.UUID) (*model.BranchSettings, error) {
	query := `
		SELECT id, branch_id, operating_hours, max_delivery_radius_km, base_delivery_fee_near,
		       base_delivery_fee_mid, base_delivery_fee_far, near_threshold_km, mid_threshold_km,
		       service_fee, min_order_amount, free_delivery_threshold, whatsapp_number, description,
		       halal_certificate_id, updated_at
		FROM branch_settings WHERE branch_id = $1
	`
	var s model.BranchSettings
	var hoursJSON []byte
	err := r.db.QueryRow(ctx, query, branchID).Scan(
		&s.ID, &s.BranchID, &hoursJSON, &s.MaxDeliveryRadiusKm, &s.BaseDeliveryFeeNear,
		&s.BaseDeliveryFeeMid, &s.BaseDeliveryFeeFar, &s.NearThresholdKm, &s.MidThresholdKm,
		&s.ServiceFee, &s.MinOrderAmount, &s.FreeDeliveryThreshold, &s.WhatsappNumber, &s.Description,
		&s.HalalCertificateID, &s.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := decodeJSON(hoursJSON, &s.OperatingHours); err != nil {
		return nil, fmt.Errorf("decode operating_hours: %w", err)
	}
	return &s, nil
}

func (r *Repository) UpdateSettings(ctx context.Context, s *model.BranchSettings) error {
	hoursBytes, err := json.Marshal(s.OperatingHours)
	if err != nil {
		return fmt.Errorf("encode operating_hours: %w", err)
	}
	query := `
		UPDATE branch_settings
		SET operating_hours = $1, max_delivery_radius_km = $2, base_delivery_fee_near = $3,
		    base_delivery_fee_mid = $4, base_delivery_fee_far = $5, near_threshold_km = $6,
		    mid_threshold_km = $7, service_fee = $8, min_order_amount = $9, free_delivery_threshold = $10,
		    whatsapp_number = $11, description = $12, halal_certificate_id = $13, updated_at = NOW()
		WHERE branch_id = $14
	`
	res, err := r.db.Exec(ctx, query,
		hoursBytes, s.MaxDeliveryRadiusKm, s.BaseDeliveryFeeNear, s.BaseDeliveryFeeMid, s.BaseDeliveryFeeFar,
		s.NearThresholdKm, s.MidThresholdKm, s.ServiceFee, s.MinOrderAmount, s.FreeDeliveryThreshold,
		s.WhatsappNumber, s.Description, s.HalalCertificateID, s.BranchID,
	)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return apperror.ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------------
// Order lifecycle extras: staff acknowledgement
// ---------------------------------------------------------------------

// AcknowledgeOrders marks orders as seen by staff so the admin unread badge is
// backed by the database and survives a page reload.
func (r *Repository) AcknowledgeOrders(ctx context.Context, branchID *uuid.UUID, orderIDs []uuid.UUID, userID uuid.UUID) (int, error) {
	query := `
		UPDATE orders
		SET acknowledged_at = NOW(), acknowledged_by = $1
		WHERE acknowledged_at IS NULL
		  AND ($2::uuid IS NULL OR branch_id = $2)
		  AND ($3::uuid[] IS NULL OR id = ANY($3))
	`
	var ids any
	if len(orderIDs) > 0 {
		ids = orderIDs
	}
	res, err := r.db.Exec(ctx, query, userID, branchID, ids)
	if err != nil {
		return 0, err
	}
	return int(res.RowsAffected()), nil
}

// CountUnacknowledgedOrders powers the admin notification badge.
func (r *Repository) CountUnacknowledgedOrders(ctx context.Context, branchID *uuid.UUID) (int, error) {
	query := `
		SELECT COUNT(*) FROM orders
		WHERE acknowledged_at IS NULL
		  AND status NOT IN ('pending', 'cancelled', 'rejected', 'completed')
		  AND ($1::uuid IS NULL OR branch_id = $1)
	`
	var count int
	err := r.db.QueryRow(ctx, query, branchID).Scan(&count)
	return count, err
}

// IncrementPromoRedemption is called once an order that used a promo is
// committed, so max_redemptions is actually enforced.
func (r *Repository) IncrementPromoRedemption(ctx context.Context, tx pgx.Tx, code string) error {
	cmd, err := tx.Exec(ctx, `
		UPDATE promos
		SET redemption_count = redemption_count + 1
		WHERE UPPER(code) = UPPER($1)
		  AND is_active = true
		  AND (max_redemptions IS NULL OR redemption_count < max_redemptions)
		  AND (valid_from IS NULL OR NOW() >= valid_from)
		  AND (valid_until IS NULL OR NOW() <= valid_until)
	`, code)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return apperror.ErrInvalidPromo
	}
	return nil
}

// FindMenuItemsByIDs loads several menu items at once for order validation,
// replacing a query per line item.
func (r *Repository) FindMenuItemsByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]model.MenuItem, error) {
	result := make(map[uuid.UUID]model.MenuItem, len(ids))
	if len(ids) == 0 {
		return result, nil
	}

	query := `
		SELECT id, branch_id, category_id, name, description, price, icon, icon_bg_class,
		       image_url, tag, is_available, sort_order, is_best_seller
		FROM menu_items
		WHERE id = ANY($1)
	`
	rows, err := r.db.Query(ctx, query, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var m model.MenuItem
		if err := rows.Scan(
			&m.ID, &m.BranchID, &m.CategoryID, &m.Name, &m.Description, &m.Price, &m.Icon, &m.IconBgClass,
			&m.ImageURL, &m.Tag, &m.IsAvailable, &m.SortOrder, &m.IsBestSeller,
		); err != nil {
			return nil, err
		}
		result[m.ID] = m
	}
	return result, rows.Err()
}

// CategoryExists guards menu writes against a bogus category_id, which would
// otherwise surface as an opaque foreign-key error.
func (r *Repository) CategoryExists(ctx context.Context, id uuid.UUID) (bool, error) {
	var exists bool
	err := r.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM categories WHERE id = $1)`, id).Scan(&exists)
	return exists, err
}

func (r *Repository) FindCategoryByID(ctx context.Context, id uuid.UUID) (*model.Category, error) {
	query := `SELECT id, name, slug, emoji, sort_order, created_at FROM categories WHERE id = $1`
	var c model.Category
	err := r.db.QueryRow(ctx, query, id).Scan(&c.ID, &c.Name, &c.Slug, &c.Emoji, &c.SortOrder, &c.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (r *Repository) CategorySlugExists(ctx context.Context, slug string, excludeID *uuid.UUID) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM categories WHERE slug = $1 AND ($2::uuid IS NULL OR id != $2))`
	var exists bool
	err := r.db.QueryRow(ctx, query, slug, excludeID).Scan(&exists)
	return exists, err
}

func (r *Repository) CountMenuItemsByCategoryID(ctx context.Context, categoryID uuid.UUID) (int, error) {
	var count int
	err := r.db.QueryRow(ctx, `SELECT COUNT(*) FROM menu_items WHERE category_id = $1`, categoryID).Scan(&count)
	return count, err
}

func (r *Repository) CreateCategory(ctx context.Context, c *model.Category) error {
	query := `INSERT INTO categories (id, name, slug, emoji, sort_order, created_at)
	          VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`
	return r.db.QueryRow(ctx, query, c.ID, c.Name, c.Slug, c.Emoji, c.SortOrder, c.CreatedAt).Scan(&c.ID)
}

func (r *Repository) UpdateCategory(ctx context.Context, c *model.Category) error {
	query := `UPDATE categories SET name = $1, emoji = $2, sort_order = $3 WHERE id = $4`
	cmd, err := r.db.Exec(ctx, query, c.Name, c.Emoji, c.SortOrder, c.ID)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return apperror.ErrNotFound
	}
	return nil
}

func (r *Repository) DeleteCategory(ctx context.Context, id uuid.UUID) error {
	cmd, err := r.db.Exec(ctx, `DELETE FROM categories WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return apperror.ErrNotFound
	}
	return nil
}

// ListSettingsByBranch returns every branch's settings keyed by branch id, so
// listing branches costs one query instead of one per branch.
func (r *Repository) ListSettingsByBranch(ctx context.Context) (map[uuid.UUID]model.BranchSettings, error) {
	query := `
		SELECT id, branch_id, operating_hours, max_delivery_radius_km, base_delivery_fee_near,
		       base_delivery_fee_mid, base_delivery_fee_far, near_threshold_km, mid_threshold_km,
		       service_fee, min_order_amount, free_delivery_threshold, whatsapp_number, description,
		       halal_certificate_id, updated_at
		FROM branch_settings
	`
	rows, err := r.db.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[uuid.UUID]model.BranchSettings)
	for rows.Next() {
		var s model.BranchSettings
		var hoursJSON []byte
		if err := rows.Scan(
			&s.ID, &s.BranchID, &hoursJSON, &s.MaxDeliveryRadiusKm, &s.BaseDeliveryFeeNear,
			&s.BaseDeliveryFeeMid, &s.BaseDeliveryFeeFar, &s.NearThresholdKm, &s.MidThresholdKm,
			&s.ServiceFee, &s.MinOrderAmount, &s.FreeDeliveryThreshold, &s.WhatsappNumber, &s.Description,
			&s.HalalCertificateID, &s.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if err := decodeJSON(hoursJSON, &s.OperatingHours); err != nil {
			return nil, fmt.Errorf("decode operating_hours: %w", err)
		}
		out[s.BranchID] = s
	}
	return out, rows.Err()
}

// CreateMenuItems inserts every item in a single transaction: either all rows
// are created or none are.
func (r *Repository) CreateMenuItems(ctx context.Context, items []*model.MenuItem) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	query := `
		INSERT INTO menu_items (branch_id, category_id, name, description, price, icon, icon_bg_class, image_url, tag, is_available, sort_order, is_best_seller)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING id, created_at, updated_at
	`
	for _, m := range items {
		if err := tx.QueryRow(ctx, query,
			m.BranchID, m.CategoryID, m.Name, m.Description, m.Price, m.Icon, m.IconBgClass, m.ImageURL, m.Tag, m.IsAvailable, m.SortOrder, m.IsBestSeller,
		).Scan(&m.ID, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// decodeJSON unmarshals a nullable JSON column. An empty value leaves dst
// untouched; malformed JSON is reported instead of silently dropped.
func decodeJSON(raw []byte, dst any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}
