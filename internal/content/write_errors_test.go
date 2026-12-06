package content

import "testing"

func TestSiteSetManyIsAllOrNothing(t *testing.T) {
	site := NewSiteService(setupContentDB(t))

	if err := site.SetMany("general", []Option{
		{Key: "site.name", Value: "Before"},
	}); err != nil {
		t.Fatalf("SetMany: %v", err)
	}

	err := site.SetMany("general", []Option{
		{Key: "site.name", Value: "After"},
		{Key: "site.broken", Value: make(chan int)}, // not JSON-encodable
	})
	if err == nil {
		t.Fatal("SetMany with an unencodable value returned nil; settings forms would report success")
	}
	if got := site.GetString("site.name", ""); got != "Before" {
		t.Fatalf("site.name = %q after failed SetMany, want %q (partial write)", got, "Before")
	}
}

func TestSiteSetManyReportsDBFailure(t *testing.T) {
	database := setupContentDB(t)
	site := NewSiteService(database)
	_ = database.Close()

	if err := site.SetMany("seo", []Option{{Key: "seo.robots_txt", Value: "x"}}); err == nil {
		t.Fatal("SetMany on a closed DB returned nil")
	}
}

func TestSyncTermLinksReportsDBFailure(t *testing.T) {
	database := setupContentDB(t)
	posts := NewPostService(database)
	_ = database.Close()

	if err := posts.syncCategories("post-1", []string{"cat-1"}); err == nil {
		t.Fatal("syncCategories on a closed DB returned nil; post saves would hide lost categories")
	}
	if err := posts.syncTags("post-1", []string{"tag-1"}); err == nil {
		t.Fatal("syncTags on a closed DB returned nil; post saves would hide lost tags")
	}
}

func TestSyncTermLinksReplacesLinks(t *testing.T) {
	database := setupContentDB(t)
	posts := NewPostService(database)
	cats := NewCategoryService(database)
	a, err := cats.Create("A", "a", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := cats.Create("B", "b", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	p, err := posts.Create(PostInput{Title: "t", Status: "draft", CategoryIDs: []string{a.ID}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := posts.syncCategories(p.ID, []string{b.ID, " ", b.ID}); err != nil {
		t.Fatalf("syncCategories: %v", err)
	}
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM post_categories WHERE post_id = ? AND category_id = ?`, p.ID, b.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	var total int
	if err := database.QueryRow(`SELECT COUNT(*) FROM post_categories WHERE post_id = ?`, p.ID).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if n != 1 || total != 1 {
		t.Fatalf("links after replace: b=%d total=%d, want 1/1", n, total)
	}
}
