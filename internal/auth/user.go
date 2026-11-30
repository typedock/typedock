package auth

import "database/sql"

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
	AvatarPath       string
	TwoFactorEnabled bool
	LoginAttempts    int
	LockedUntil      string
	LastLoginAt      string
	CreatedAt        string
	UpdatedAt        string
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
		avatarPath    sql.NullString
		twoFA         int
		lockedUntil   sql.NullString
		lastLoginAt   sql.NullString
	)
	err := scanner.Scan(
		&u.ID, &u.Email, &u.PasswordHash, &u.Name,
		&displayName, &slug, &bio, &avatarMediaID,
		&websiteURL, &socialLinks, &u.Role, &avatarPath,
		&twoFA, &u.LoginAttempts, &lockedUntil, &lastLoginAt,
		&u.CreatedAt, &u.UpdatedAt,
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
	u.AvatarPath = avatarPath.String
	u.TwoFactorEnabled = twoFA != 0
	u.LockedUntil = lockedUntil.String
	u.LastLoginAt = lastLoginAt.String
	return &u, nil
}

const userSelectColumns = `
	id, email, password_hash, name,
	display_name, slug, bio, avatar_media_id,
	website_url, social_links, role, avatar_path,
	two_factor_enabled, login_attempts, locked_until, last_login_at,
	created_at, updated_at
`
