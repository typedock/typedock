package content

import "testing"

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
