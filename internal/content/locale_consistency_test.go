package content

import (
	"errors"
	"testing"
)

func TestHomepageAndPageNavigationRespectLocale(t *testing.T) {
	database := setupContentDB(t)
	site := NewSiteService(database)
	posts := NewPostService(database)
	if err := site.SetPublicLocale("ja", "日本語", true); err != nil {
		t.Fatal(err)
	}
	create := func(locale string) *Post {
		t.Helper()
		post, err := posts.Create(PostInput{PostType: "page", Status: "published", Title: locale, Slug: "about", Locale: locale})
		if err != nil {
			t.Fatal(err)
		}
		return post
	}
	en, ja := create("en"), create("ja")
	if err := site.Set("site.home_page_id", ja.ID, "general"); err == nil {
		t.Fatal("accepted a homepage from a non-default language")
	}
	if err := site.Set("site.home_page_id", en.ID, "general"); err != nil {
		t.Fatal(err)
	}
	if _, err := posts.Update(en.ID, PostInput{Title: en.Title, Slug: "moved", Locale: "ja", Status: "published"}); err == nil {
		t.Fatal("moved the configured homepage out of the default language")
	}
	if err := site.SetPublicLocale("ja", "日本語", false); err != nil {
		t.Fatal(err)
	}
	children, err := posts.ListChildPagesInLocale("en", "", "title")
	if err != nil || len(children) != 1 || children[0].ID != en.ID {
		t.Fatalf("unexpected children: %+v, %v", children, err)
	}
	pages, err := posts.ListPublishedPages("en", "title")
	if err != nil || len(pages) != 1 || pages[0].ID != en.ID {
		t.Fatalf("unexpected pages: %+v, %v", pages, err)
	}
}

func TestChangeDefaultPublicLocaleSingleLanguage(t *testing.T) {
	database := setupContentDB(t)
	site := NewSiteService(database)
	posts := NewPostService(database)
	cats := NewCategoryService(database)
	tags := NewTagService(database)
	menus := NewMenuService(database, site)

	home, err := posts.Create(PostInput{PostType: "page", Status: "published", Title: "Home", Slug: "home"})
	if err != nil {
		t.Fatal(err)
	}
	if err := site.Set("site.home_page_id", home.ID, "general"); err != nil {
		t.Fatal(err)
	}
	article, err := posts.Create(PostInput{PostType: "post", Status: "published", Title: "Hello", Slug: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := cats.Create("News", "news", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := tags.Create("Go", "go")
	if err != nil {
		t.Fatal(err)
	}
	menu, err := menus.Create("Primary", "header")
	if err != nil {
		t.Fatal(err)
	}

	// Seed media_tags including one item that already has lang:ja to test deduplication.
	for _, stmt := range []string{
		`INSERT INTO media (id, path, original_filename, mime_type, file_size, created_at) VALUES ('m1', 'a.png', 'a.png', 'image/png', 10, '2026-01-01T00:00:00Z')`,
		`INSERT INTO media (id, path, original_filename, mime_type, file_size, created_at) VALUES ('m2', 'b.png', 'b.png', 'image/png', 10, '2026-01-01T00:00:00Z')`,
		`INSERT INTO media_tags (media_id, tag, source, created_at) VALUES ('m1', 'lang:en', 'auto_locale', '2026-01-01T00:00:00Z')`,
		`INSERT INTO media_tags (media_id, tag, source, created_at) VALUES ('m2', 'lang:en', 'auto_locale', '2026-01-01T00:00:00Z')`,
		`INSERT INTO media_tags (media_id, tag, source, created_at) VALUES ('m2', 'lang:ja', 'manual', '2026-01-01T00:00:00Z')`,
	} {
		if _, err := database.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}

	canChange, err := site.CanChangeDefaultPublicLocale()
	if err != nil || !canChange {
		t.Fatalf("CanChangeDefaultPublicLocale() = %v, %v; want true, nil", canChange, err)
	}

	if err := site.ChangeDefaultPublicLocale("ja", ""); err != nil {
		t.Fatalf("ChangeDefaultPublicLocale(ja): %v", err)
	}
	if got := site.Info().Language; got != "ja" {
		t.Fatalf("site.Info().Language = %q, want ja", got)
	}
	locales, err := site.ConfiguredLocales()
	if err != nil {
		t.Fatal(err)
	}
	if len(locales) != 1 || locales[0].Code != "ja" || locales[0].Name != "日本語" || !locales[0].Active {
		t.Fatalf("ConfiguredLocales() = %+v, want single active ja (日本語)", locales)
	}
	gotArticle, err := posts.GetByID(article.ID)
	if err != nil || gotArticle == nil || gotArticle.Locale != "ja" {
		t.Fatalf("migrated post = %+v, err = %v", gotArticle, err)
	}
	gotHome, err := posts.GetByID(home.ID)
	if err != nil || gotHome == nil || gotHome.Locale != "ja" {
		t.Fatalf("migrated home = %+v, err = %v", gotHome, err)
	}
	gotCat, err := cats.GetBySlugInLocale("ja", cat.Slug)
	if err != nil || gotCat == nil || gotCat.ID != cat.ID {
		t.Fatalf("migrated category = %+v, err = %v", gotCat, err)
	}
	gotTag, err := tags.GetBySlugInLocale("ja", tag.Slug)
	if err != nil || gotTag == nil || gotTag.ID != tag.ID {
		t.Fatalf("migrated tag = %+v, err = %v", gotTag, err)
	}
	gotMenu, err := menus.GetByLocationInLocale("ja", menu.Location)
	if err != nil || gotMenu == nil || gotMenu.ID != menu.ID {
		t.Fatalf("migrated menu = %+v, err = %v", gotMenu, err)
	}

	var m1Tag string
	if err := database.QueryRow(`SELECT tag FROM media_tags WHERE media_id = 'm1'`).Scan(&m1Tag); err != nil || m1Tag != "lang:ja" {
		t.Fatalf("m1 auto media tag = %q, err = %v, want lang:ja", m1Tag, err)
	}
	var m2Count int
	if err := database.QueryRow(`SELECT COUNT(*) FROM media_tags WHERE media_id = 'm2'`).Scan(&m2Count); err != nil || m2Count != 1 {
		t.Fatalf("m2 media tag count = %d, err = %v, want 1", m2Count, err)
	}

	// Switching to a custom non-preset language code should also work.
	if err := site.ChangeDefaultPublicLocale("ca", "Català"); err != nil {
		t.Fatalf("ChangeDefaultPublicLocale(ca): %v", err)
	}
	if got := site.Info().Language; got != "ca" {
		t.Fatalf("site.Info().Language = %q, want ca", got)
	}
	locales, err = site.ConfiguredLocales()
	if err != nil || len(locales) != 1 || locales[0].Code != "ca" || locales[0].Name != "Català" {
		t.Fatalf("ConfiguredLocales() after custom switch = %+v, err = %v", locales, err)
	}
}

func TestChangeDefaultPublicLocaleBlockedWhenMultilingual(t *testing.T) {
	database := setupContentDB(t)
	site := NewSiteService(database)
	posts := NewPostService(database)

	if err := site.SetPublicLocale("ja", "日本語", true); err != nil {
		t.Fatal(err)
	}
	canChange, err := site.CanChangeDefaultPublicLocale()
	if err != nil || canChange {
		t.Fatalf("CanChangeDefaultPublicLocale() with active second language = %v, %v; want false, nil", canChange, err)
	}
	if err := site.ChangeDefaultPublicLocale("fr", ""); !errors.Is(err, ErrDefaultLocaleLocked) {
		t.Fatalf("ChangeDefaultPublicLocale() error = %v, want ErrDefaultLocaleLocked", err)
	}

	// Create a Japanese post, then disable Japanese: still blocked because ja content exists.
	jaPost, err := posts.Create(PostInput{PostType: "post", Status: "published", Title: "こんにちは", Slug: "hello", Locale: "ja"})
	if err != nil {
		t.Fatal(err)
	}
	if err := site.SetPublicLocale("ja", "日本語", false); err != nil {
		t.Fatal(err)
	}
	canChange, err = site.CanChangeDefaultPublicLocale()
	if err != nil || canChange {
		t.Fatalf("CanChangeDefaultPublicLocale() with disabled-locale content = %v, %v; want false, nil", canChange, err)
	}
	if err := site.ChangeDefaultPublicLocale("fr", ""); !errors.Is(err, ErrDefaultLocaleLocked) {
		t.Fatalf("ChangeDefaultPublicLocale() with other-locale content = %v, want ErrDefaultLocaleLocked", err)
	}

	// Once other-locale content is removed and ja is inactive, switching becomes allowed again.
	if err := posts.Delete(jaPost.ID); err != nil {
		t.Fatal(err)
	}
	canChange, err = site.CanChangeDefaultPublicLocale()
	if err != nil || !canChange {
		t.Fatalf("CanChangeDefaultPublicLocale() after removing other-locale content = %v, %v; want true, nil", canChange, err)
	}
	if err := site.ChangeDefaultPublicLocale("ja", ""); err != nil {
		t.Fatalf("ChangeDefaultPublicLocale(ja) after cleanup: %v", err)
	}
	if got := site.Info().Language; got != "ja" {
		t.Fatalf("site.Info().Language = %q, want ja", got)
	}
}

func TestChangeDefaultPublicLocaleResumesInterruptedStatelessMigration(t *testing.T) {
	database := setupContentDB(t)
	site := NewSiteService(database)
	posts := NewPostService(database)
	cats := NewCategoryService(database)

	post, err := posts.Create(PostInput{PostType: "post", Status: "published", Title: "Hello", Slug: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := cats.Create("News", "news", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a stateless Hrana HTTP failure midway through switching en -> ja:
	// the migration marker and posts update persisted, while categories and site.language remain en.
	if _, err := database.Exec(
		upsertSiteOptionSQL,
		defaultLocaleMigrationOption,
		`{"from":"en","to":"ja","name":"日本語"}`,
		"general",
		"2026-01-01T00:00:00Z",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE posts SET locale = 'ja' WHERE id = ?`, post.ID); err != nil {
		t.Fatal(err)
	}

	// Must remain unlocked so the admin can resume, while blocking unrelated target locales and second languages.
	canChange, err := site.CanChangeDefaultPublicLocale()
	if err != nil || !canChange {
		t.Fatalf("CanChangeDefaultPublicLocale() during interrupted migration = %v, %v; want true, nil", canChange, err)
	}
	if err := site.SetPublicLocale("fr", "Français", true); err == nil {
		t.Fatal("expected SetPublicLocale to fail while a default language migration is pending")
	}
	if err := site.ChangeDefaultPublicLocale("fr", ""); err == nil {
		t.Fatal("expected switching to a different target locale while interrupted migration is pending to fail")
	}

	// Retrying the original target finishes migrating remaining tables and clears the marker.
	if err := site.ChangeDefaultPublicLocale("ja", ""); err != nil {
		t.Fatalf("resume ChangeDefaultPublicLocale(ja): %v", err)
	}
	if got := site.Info().Language; got != "ja" {
		t.Fatalf("site.Info().Language = %q, want ja", got)
	}
	gotPost, err := posts.GetByID(post.ID)
	if err != nil || gotPost == nil || gotPost.Locale != "ja" {
		t.Fatalf("resumed post = %+v, err = %v", gotPost, err)
	}
	gotCat, err := cats.GetBySlugInLocale("ja", cat.Slug)
	if err != nil || gotCat == nil || gotCat.ID != cat.ID {
		t.Fatalf("resumed category = %+v, err = %v", gotCat, err)
	}
	pending, err := readPendingDefaultLocaleMigration(database)
	if err != nil || pending != nil {
		t.Fatalf("pending migration marker = %+v, err = %v; want nil, nil", pending, err)
	}
}
