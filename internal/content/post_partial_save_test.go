package content

import (
	"errors"
	"strings"
	"testing"
)

func TestPostPartialSavePreservesIDAndCompletesIndependentWrites(t *testing.T) {
	for _, operation := range []string{"create", "update"} {
		for _, failingTerm := range []string{"categories", "tags"} {
			t.Run(operation+"/"+failingTerm, func(t *testing.T) {
				database := setupContentDB(t)
				posts := NewPostService(database)
				cat, err := NewCategoryService(database).Create("Valid", "valid", "", "", 0)
				if err != nil {
					t.Fatal(err)
				}
				tag, err := NewTagService(database).Create("Valid", "valid")
				if err != nil {
					t.Fatal(err)
				}
				var existingID string
				if operation == "update" {
					existing, err := posts.Create(PostInput{Title: "Before", Status: "draft"})
					if err != nil {
						t.Fatal(err)
					}
					existingID = existing.ID
				}
				changes := 0
				posts.OnChange = func() { changes++ }
				input := PostInput{
					Title: "Saved title", Body: "Saved body", Status: "published",
					CategoryIDs: []string{cat.ID}, TagIDs: []string{tag.ID},
					SEOTitle: "Saved SEO", SaveRevision: true,
				}
				if failingTerm == "categories" {
					input.CategoryIDs = []string{"deleted-category"}
				} else {
					input.TagIDs = []string{"deleted-tag"}
				}
				var saved *Post
				if operation == "create" {
					saved, err = posts.Create(input)
				} else {
					saved, err = posts.Update(existingID, input)
				}
				var partial *PartialPostSaveError
				if !errors.As(err, &partial) || saved == nil || partial.PostID != saved.ID {
					t.Fatalf("save = (%+v, %v), want saved post and partial-save error with its ID", saved, err)
				}
				if !strings.Contains(partial.Error(), "save "+failingTerm) || errors.Unwrap(partial) == nil {
					t.Fatalf("missing failure details: %v", partial)
				}
				if changes != 1 || saved.Title != input.Title || saved.Body != input.Body || saved.Status != "published" || saved.SEOTitle != input.SEOTitle {
					t.Fatalf("follow-up writes or notification skipped: changes=%d post=%+v", changes, saved)
				}
				if failingTerm == "categories" && len(saved.Tags) != 1 || failingTerm == "tags" && len(saved.Categories) != 1 {
					t.Fatalf("independent taxonomy was not saved: %+v", saved)
				}
				revisions, err := posts.ListRevisions(saved.ID, 10)
				if err != nil || len(revisions) != 1 || revisions[0].Body != input.Body {
					t.Fatalf("revisions = (%+v, %v), want saved body", revisions, err)
				}
				_, total, err := posts.List(PostFilter{Limit: 10})
				if err != nil || total != 1 || existingID != "" && saved.ID != existingID {
					t.Fatalf("post identity changed: id=%s existing=%s total=%d err=%v", saved.ID, existingID, total, err)
				}
			})
		}
	}
}

func TestPostPartialSaveRetainsIDWhenReloadFails(t *testing.T) {
	database := setupContentDB(t)
	posts := NewPostService(database)
	posts.OnChange = func() { _ = database.Close() }
	saved, err := posts.Create(PostInput{Title: "Saved before disconnect", Status: "draft"})
	var partial *PartialPostSaveError
	if saved != nil || !errors.As(err, &partial) || partial.PostID == "" || !strings.Contains(err.Error(), "reload saved content") {
		t.Fatalf("Create = (%+v, %v), want partial result retaining saved ID", saved, err)
	}
}

func TestPostWriteFailureIsNotReportedAsPartialSave(t *testing.T) {
	database := setupContentDB(t)
	posts := NewPostService(database)
	changes := 0
	posts.OnChange = func() { changes++ }
	_ = database.Close()
	saved, err := posts.Create(PostInput{Title: "Not saved", Status: "draft"})
	var partial *PartialPostSaveError
	if saved != nil || err == nil || errors.As(err, &partial) || changes != 0 {
		t.Fatalf("Create = (%+v, %v), changes=%d; want a regular write failure", saved, err, changes)
	}
}
