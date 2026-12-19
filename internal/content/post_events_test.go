package content

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestPostLifecycleEvents(t *testing.T) {
	posts := NewPostService(setupContentDB(t))
	adminCtx := WithPostEventSource(t.Context(), PostSourceAdmin)
	apiCtx := WithPostEventSource(t.Context(), PostSourceAPI)
	var events []PostLifecycleEvent
	posts.OnLifecycle = func(ctx context.Context, event PostLifecycleEvent) {
		if ctx != adminCtx && ctx != apiCtx {
			t.Fatal("post event lost its caller context")
		}
		saved, err := posts.GetByID(event.ID)
		if err != nil {
			t.Fatal(err)
		}
		if event.Name == PostDeleted {
			if saved != nil {
				t.Fatal("deleted event arrived before deletion")
			}
		} else if saved == nil || saved.Version != event.Version || saved.Status != event.Status {
			t.Fatalf("event did not describe the committed version: %+v, saved=%+v", event, saved)
		}
		events = append(events, event)
	}

	p, err := posts.CreateContext(adminCtx, PostInput{Title: "Entry", Status: "draft"})
	if err != nil {
		t.Fatal(err)
	}
	if err := posts.AutosaveContext(adminCtx, p.ID, p.Title, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := posts.UpdateContext(apiCtx, p.ID, PostInput{Status: "published", ExpectedVersion: 1}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale update error = %v", err)
	}
	if _, err := posts.UpdateContext(apiCtx, p.ID, PostInput{Status: "published"}); err != nil {
		t.Fatal(err)
	}
	if _, err := posts.UpdateContext(apiCtx, p.ID, PostInput{Status: "published"}); err != nil {
		t.Fatal(err)
	}
	revisions, err := posts.ListRevisions(p.ID, 1)
	if err != nil || len(revisions) != 1 {
		t.Fatalf("revisions after autosave = %v, %v", revisions, err)
	}
	if _, err := posts.RestoreRevisionContext(adminCtx, p.ID, revisions[0].ID, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.TrashContext(apiCtx, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := posts.RestoreContext(adminCtx, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := posts.DeleteContext(adminCtx, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := posts.DeleteContext(adminCtx, p.ID); err != nil {
		t.Fatal(err)
	}
	want := []struct {
		name, previous, status string
		version                int
		source                 PostEventSource
	}{
		{PostSaved, "", "draft", 1, PostSourceAdmin},
		{PostSaved, "draft", "draft", 2, PostSourceAdmin},
		{PostSaved, "draft", "published", 3, PostSourceAPI},
		{PostPublished, "draft", "published", 3, PostSourceAPI},
		{PostSaved, "published", "published", 4, PostSourceAPI},
		{PostSaved, "published", "published", 5, PostSourceAdmin},
		{PostSaved, "published", "trash", 6, PostSourceAPI},
		{PostSaved, "trash", "draft", 7, PostSourceAdmin},
		{PostDeleted, "draft", "deleted", 8, PostSourceAdmin},
	}
	if len(events) != len(want) {
		t.Fatalf("events = %+v", events)
	}
	for i, w := range want {
		e := events[i]
		if e.Name != w.name || e.PreviousStatus != w.previous || e.Status != w.status || e.Version != w.version || e.Source != w.source ||
			e.ID != p.ID || e.PostType != p.PostType || e.Slug != p.Slug || e.Locale != p.Locale || e.TranslationGroupID != p.TranslationGroupID || e.UpdatedAt == "" {
			t.Errorf("event %d = %+v, want %+v and content metadata", i, e, w)
		}
	}
}

func TestPostLifecycleOnPartialSave(t *testing.T) {
	posts := NewPostService(setupContentDB(t))
	var events []PostLifecycleEvent
	posts.OnLifecycle = func(_ context.Context, event PostLifecycleEvent) {
		events = append(events, event)
	}
	ctx := WithPostEventSource(t.Context(), PostSourceAPI)
	_, err := posts.CreateContext(ctx, PostInput{
		Title: "Saved without categories", Status: "draft", CategoryIDs: []string{"missing"},
	})
	var partial *PartialPostSaveError
	if !errors.As(err, &partial) || len(events) != 1 || events[0].ID != partial.PostID || events[0].Name != PostSaved {
		t.Fatalf("partial save = %v, events = %+v", err, events)
	}
}

func TestScheduledPostLifecycleAcrossWorkers(t *testing.T) {
	database := setupContentDB(t)
	first := NewPostService(database)
	second := NewPostService(database)
	var mu sync.Mutex
	events := make(map[string][]string)
	listen := func(_ context.Context, event PostLifecycleEvent) {
		mu.Lock()
		defer mu.Unlock()
		events[event.ID] = append(events[event.ID], event.Name)
		if event.Source != PostSourceScheduler || event.PreviousStatus != "scheduled" || event.Status != "published" || event.Version != 2 {
			t.Errorf("bad scheduler event: %+v", event)
		}
	}
	first.OnLifecycle, second.OnLifecycle = listen, listen
	for _, title := range []string{"Scheduled post", "Another scheduled post"} {
		if _, err := first.Create(PostInput{Title: title, Status: "scheduled", ScheduledAt: "2000-01-01T00:00:00"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := first.Create(PostInput{Title: "Future scheduled post", Status: "scheduled", ScheduledAt: "2999-01-01 00:00:00"}); err != nil {
		t.Fatal(err)
	}

	var workers sync.WaitGroup
	counts := make(chan int64, 2)
	for _, posts := range []*PostService{first, second} {
		workers.Go(func() {
			n, err := posts.PublishDueScheduledContext(t.Context())
			if err != nil {
				t.Errorf("publish scheduled: %v", err)
			}
			counts <- n
		})
	}
	workers.Wait()
	if total := <-counts + <-counts; total != 2 || len(events) != 2 {
		t.Fatalf("published %d, events = %+v", total, events)
	}
	for id, names := range events {
		if len(names) != 2 || names[0] != PostSaved || names[1] != PostPublished {
			t.Errorf("events for %s = %v", id, names)
		}
	}
}
