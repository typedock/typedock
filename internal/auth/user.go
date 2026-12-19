package auth

import (
	"context"
	"database/sql"
	"strings"
)

const (
	UserKindHuman   = "human"
	UserKindService = "service"
)

// User represents a row in the TypeDock `users` table.
type User struct {
	ID               string
	Email            string
	PasswordHash     string
	Name             string
	DisplayName      string
	Slug             string
	Bio              string
	AvatarMediaID    string
	WebsiteURL       string
	SocialLinks      string
	Role             string
	AdminLocale      string
	Kind             string // "human" | "service"
	AvatarPath       string
	TwoFactorEnabled bool
	LoginAttempts    int
	LockedUntil      string
	LastLoginAt      string
	CreatedAt        string
	UpdatedAt        string
}

// IsServiceAccount reports whether u is a non-interactive service account (API key only).
func (u *User) IsServiceAccount() bool {
	return u != nil && strings.EqualFold(strings.TrimSpace(u.Kind), UserKindService)
}

// EffectiveName returns DisplayName when set, otherwise Name.
func (u *User) EffectiveName() string {
	if u == nil {
		return ""
	}
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Name
}

func scanUser(scanner interface{ Scan(dest ...any) error }) (*User, error) {
	var (
		u             User
		displayName   sql.NullString
		slug          sql.NullString
		bio           sql.NullString
		avatarMediaID sql.NullString
		websiteURL    sql.NullString
		socialLinks   sql.NullString
		kind          sql.NullString
		avatarPath    sql.NullString
		twoFA         int
		lockedUntil   sql.NullString
		lastLoginAt   sql.NullString
	)
	err := scanner.Scan(
		&u.ID, &u.Email, &u.PasswordHash, &u.Name,
		&displayName, &slug, &bio, &avatarMediaID,
		&websiteURL, &socialLinks, &u.Role, &kind, &avatarPath,
		&twoFA, &u.LoginAttempts, &lockedUntil, &lastLoginAt,
		&u.CreatedAt, &u.UpdatedAt, &u.AdminLocale,
	)
	if err != nil {
		return nil, err
	}
	u.DisplayName = displayName.String
	u.Slug = slug.String
	u.Bio = bio.String
	u.AvatarMediaID = avatarMediaID.String
	u.WebsiteURL = websiteURL.String
	u.SocialLinks = socialLinks.String
	u.Kind = strings.TrimSpace(kind.String)
	if u.Kind == "" {
		u.Kind = UserKindHuman
	}
	u.AvatarPath = avatarPath.String
	u.TwoFactorEnabled = twoFA != 0
	u.LockedUntil = lockedUntil.String
	u.LastLoginAt = lastLoginAt.String
	return &u, nil
}

const userSelectColumns = `
	id, email, password_hash, name,
	display_name, slug, bio, avatar_media_id,
	website_url, social_links, role, kind, avatar_path,
	two_factor_enabled, login_attempts, locked_until, last_login_at,
	created_at, updated_at, admin_locale
`

// SetAdminLocale stores a display-language preference for this account.
func (s *Service) SetAdminLocale(ctx context.Context, userID, locale string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET admin_locale = ? WHERE id = ?`, locale, userID)
	return err
}
