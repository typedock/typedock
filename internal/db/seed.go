package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/i18n"
)

// SeedOptions configures initial site installation and optional demo content.
type SeedOptions struct {
	SiteName          string
	SiteDescription   string
	SiteLanguage      string
	AdminEmail        string
	AdminName         string
	AdminPassword     string
	ActiveTheme       string
	PostsArchiveSlug  string
	PostsArchiveLabel string
	WithDemo          bool
}

// HasUsers reports whether at least one user exists (used to detect fresh install).
func (d *DB) HasUsers() (bool, error) {
	var count int
	if err := d.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// UpsertSiteOption stores a JSON-encoded site option value in site_options.
func (d *DB) UpsertSiteOption(key string, value any, group string) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	now := core.NowUTC()
	_, err = d.Exec(`
		INSERT INTO site_options (key_name, value, group_name, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(key_name) DO UPDATE SET value = excluded.value, group_name = excluded.group_name, updated_at = excluded.updated_at
	`, key, string(raw), group, now)
	if err == nil {
		d.BumpSiteOptionsGen()
	}
	return err
}

// SeedInitial populates default site_options, default slots, default admin user, and optional demo content.
func (d *DB) SeedInitial(opts SeedOptions) (string, error) {
	if opts.SiteName == "" {
		opts.SiteName = "TypeDock"
	}
	requestedLocale := strings.TrimSpace(opts.SiteLanguage)
	currentLocale, err := d.SiteLocale(context.Background())
	if err != nil {
		return "", err
	}
	var installed int
	if err := d.QueryRow(`SELECT CASE WHEN EXISTS (SELECT 1 FROM users)
		OR EXISTS (SELECT 1 FROM posts) OR EXISTS (SELECT 1 FROM locales WHERE is_active = 1 AND code <> ?)
		THEN 1 ELSE 0 END`, currentLocale).Scan(&installed); err != nil {
		return "", fmt.Errorf("check whether the site is already installed: %w", err)
	}
	opts.SiteLanguage = currentLocale
	if requestedLocale != "" {
		locale := i18n.Normalize(requestedLocale)
		if locale == "" || len(locale) > 10 {
			return "", fmt.Errorf("invalid public language %q", requestedLocale)
		}
		if installed == 1 && locale != currentLocale {
			return "", errors.New("the default public language can only be selected during setup")
		}
		opts.SiteLanguage = locale
	}
	if opts.ActiveTheme == "" {
		opts.ActiveTheme = "default"
	}
	if opts.PostsArchiveSlug == "" {
		opts.PostsArchiveSlug = "posts"
	}
	if opts.PostsArchiveLabel == "" {
		opts.PostsArchiveLabel = "Posts"
	}

	defaults := map[string]struct {
		val   any
		group string
	}{
		"site.name":                {opts.SiteName, "general"},
		"site.description":         {opts.SiteDescription, "general"},
		"site.home_mode":           {"archive", "general"},
		"site.home_page_id":        {nil, "general"},
		"site.posts_archive_slug":  {opts.PostsArchiveSlug, "general"},
		"site.posts_archive_label": {opts.PostsArchiveLabel, "general"},
		"site.posts_per_page":      {10, "general"},
		"site.language":            {opts.SiteLanguage, "general"},
		"theme.active":             {opts.ActiveTheme, "theme"},
	}
	for k, v := range defaults {
		if err := d.UpsertSiteOption(k, v.val, v.group); err != nil {
			return "", fmt.Errorf("seed option %s: %w", k, err)
		}
	}

	if installed == 0 {
		if err := d.seedPublicLocales(opts.SiteLanguage); err != nil {
			return "", err
		}
	}

	var adminID string
	if opts.AdminEmail != "" && opts.AdminPassword != "" {
		hash, err := bcrypt.GenerateFromPassword([]byte(opts.AdminPassword), bcrypt.DefaultCost)
		if err != nil {
			return "", err
		}
		if opts.AdminName == "" {
			opts.AdminName = "Admin"
		}
		adminID = core.NewID()
		now := core.NowUTC()
		_, err = d.Exec(`
			INSERT INTO users (id, email, password_hash, name, display_name, slug, role, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, 'admin', ?, ?)
		`, adminID, opts.AdminEmail, string(hash), opts.AdminName, opts.AdminName, "admin", now, now)
		if err != nil {
			return "", fmt.Errorf("create admin user: %w", err)
		}
	}

	// Seed default sidebar and after_content slot placements if none exist
	var slotCount int
	_ = d.QueryRow(`SELECT COUNT(*) FROM slot_placements`).Scan(&slotCount)
	if slotCount == 0 {
		now := core.NowUTC()
		placements := []struct {
			slot, comp, params string
			order              int
		}{
			{"sidebar", "search_form", `{"placeholder":"Search..."}`, 0},
			{"sidebar", "latest_posts", `{"limit":5,"title":"Recent Posts"}`, 1},
			{"sidebar", "category_list", `{"title":"Categories","show_count":true}`, 2},
			{"sidebar", "tag_cloud", `{"title":"Tags"}`, 3},
			{"after_content", "author_profile", `{}`, 0},
			{"after_content", "related_posts", `{"limit":4,"title":"Related Posts"}`, 1},
		}
		for _, p := range placements {
			_, _ = d.Exec(`
				INSERT INTO slot_placements (id, slot_name, component_type, params, sort_order, created_at)
				VALUES (?, ?, ?, ?, ?, ?)
			`, core.NewID(), p.slot, p.comp, p.params, p.order, now)
		}
	}

	if opts.WithDemo {
		if err := d.seedDemoContent(adminID, opts.SiteLanguage); err != nil {
			return adminID, err
		}
	}

	return adminID, nil
}

func (d *DB) seedDemoContent(authorID, locale string) error {
	now := core.NowUTC()
	if locale == "" {
		locale = "en"
	}

	// Categories
	catID := core.NewID()
	_, _ = d.Exec(`INSERT OR IGNORE INTO categories (id, slug, name, description, locale, sort_order, created_at) VALUES (?, 'news', 'News', 'Updates and announcements', ?, 0, ?)`, catID, locale, now)
	catTechID := core.NewID()
	_, _ = d.Exec(`INSERT OR IGNORE INTO categories (id, slug, name, description, locale, sort_order, created_at) VALUES (?, 'tech', 'Technology', 'Go, CMS, and web engineering', ?, 1, ?)`, catTechID, locale, now)

	// Tags
	tagGoID := core.NewID()
	_, _ = d.Exec(`INSERT OR IGNORE INTO tags (id, slug, name, locale, created_at) VALUES (?, 'go', 'Go', ?, ?)`, tagGoID, locale, now)
	tagCmsID := core.NewID()
	_, _ = d.Exec(`INSERT OR IGNORE INTO tags (id, slug, name, locale, created_at) VALUES (?, 'typedock', 'TypeDock', ?, ?)`, tagCmsID, locale, now)

	// Welcome post (Tiptap JSON)
	welcomeBody := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Welcome to "},{"type":"text","marks":[{"type":"bold"}],"text":"TypeDock"},{"type":"text","text":" — a fast, single-binary CMS built with Go, SQLite, Pongo2 dynamic themes, and Tiptap 3."}]},{"type":"heading","attrs":{"level":2},"content":[{"type":"text","text":"Key Highlights"}]},{"type":"bulletList","content":[{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"Single static binary compatible with FastCGI (shared hosting), Docker, and Standalone HTTP."}]}]},{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"Declarative Pongo2 themes with zero code execution, mtime auto-reload, and CSS variables."}]}]},{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"Sandboxed JavaScript plugins and Tiptap 3 JSON storage with safe server-side HTML and Markdown rendering."}]}]}]},{"type":"blockquote","content":[{"type":"paragraph","content":[{"type":"text","text":"Edit or delete this post from the Admin Panel to start publishing your own content."}]}]}]}`

	var authorArg any
	if authorID != "" {
		authorArg = authorID
	}

	postID := core.NewID()
	var existing int
	_ = d.QueryRow(`SELECT COUNT(*) FROM posts WHERE slug = 'welcome-to-typedock' AND post_type = 'post'`).Scan(&existing)
	if existing == 0 {
		if err := d.AddTranslationGroup(postID, "post"); err != nil {
			return err
		}
		_, err := d.Exec(`
			INSERT INTO posts (id, slug, title, body, excerpt, post_type, status, author_id, locale, translation_group_id, published_at, created_at, updated_at)
			VALUES (?, 'welcome-to-typedock', 'Welcome to TypeDock', ?, 'Getting started with TypeDock single-binary CMS.', 'post', 'published', ?, ?, ?, ?, ?, ?)
		`, postID, welcomeBody, authorArg, locale, postID, now, now, now)
		if err != nil {
			return errors.Join(err, d.RemoveUnusedTranslationGroup(postID))
		}
		_, _ = d.Exec(`INSERT OR IGNORE INTO post_categories (post_id, category_id) VALUES (?, ?)`, postID, catID)
		_, _ = d.Exec(`INSERT OR IGNORE INTO post_tags (post_id, tag_id) VALUES (?, ?), (?, ?)`, postID, tagGoID, postID, tagCmsID)
	}

	// About page
	var aboutExists int
	_ = d.QueryRow(`SELECT COUNT(*) FROM posts WHERE slug = 'about' AND post_type = 'page'`).Scan(&aboutExists)
	if aboutExists == 0 {
		aboutBody := `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"This site is powered by TypeDock, a fast, single-binary CMS built with Go."}]}]}`
		pageID := core.NewID()
		if err := d.AddTranslationGroup(pageID, "page"); err != nil {
			return err
		}
		if _, err := d.Exec(`
			INSERT INTO posts (id, slug, title, body, excerpt, post_type, status, author_id, locale, translation_group_id, published_at, created_at, updated_at)
			VALUES (?, 'about', 'About', ?, 'About this site.', 'page', 'published', ?, ?, ?, ?, ?, ?)
		`, pageID, aboutBody, authorArg, locale, pageID, now, now, now); err != nil {
			return errors.Join(err, d.RemoveUnusedTranslationGroup(pageID))
		}
	}

	// Primary menu
	var menuExists int
	_ = d.QueryRow(`SELECT COUNT(*) FROM menus WHERE location = 'primary'`).Scan(&menuExists)
	if menuExists == 0 {
		menuID := core.NewID()
		_, _ = d.Exec(`INSERT INTO menus (id, name, location, locale, created_at, updated_at) VALUES (?, 'Primary Navigation', 'primary', ?, ?, ?)`, menuID, locale, now, now)
		_, _ = d.Exec(`INSERT INTO menu_items (id, menu_id, label, url, target_type, sort_order, created_at) VALUES (?, ?, 'Home', '/', 'url', 0, ?)`, core.NewID(), menuID, now)
		_, _ = d.Exec(`INSERT INTO menu_items (id, menu_id, label, url, target_type, sort_order, created_at) VALUES (?, ?, 'Posts', '/posts', 'url', 1, ?)`, core.NewID(), menuID, now)
		_, _ = d.Exec(`INSERT INTO menu_items (id, menu_id, label, url, target_type, sort_order, created_at) VALUES (?, ?, 'About', '/about', 'url', 2, ?)`, core.NewID(), menuID, now)
	}

	return nil
}
