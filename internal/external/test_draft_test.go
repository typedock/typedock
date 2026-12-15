package external

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGenericJSONItemsPathPlaceholderAndFormatErrors(t *testing.T) {
	svc := setupExternalTestService(t)

	// Verify items_path placeholder shows both common patterns
	var genericInfo *ProviderInfo
	for _, info := range svc.ProviderInfos() {
		if info.Key == "generic_json" {
			cp := info
			genericInfo = &cp
			break
		}
	}
	if genericInfo == nil {
		t.Fatal("generic_json provider info not found")
	}
	var itemsField *FieldSchema
	for _, f := range genericInfo.ConfigSchema {
		if f.Key == "items_path" {
			cp := f
			itemsField = &cp
			break
		}
	}
	if itemsField == nil || itemsField.Placeholder != "items, data.items" {
		t.Fatalf("expected items_path placeholder %q, got %#v", "items, data.items", itemsField)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/top-items":
			_, _ = w.Write([]byte(`{"generated_at":"2026-04-17T00:00:00Z","count":2,"items":[{"id":"1","slug":"job-1","title":"Go Engineer"},{"id":"2","slug":"job-2","title":"Designer"}]}`))
		case "/nested-items":
			_, _ = w.Write([]byte(`{"data":{"items":[{"id":"1","slug":"a","title":"Alpha"}]}}`))
		case "/non-object-items":
			_, _ = w.Write([]byte(`{"items":["one","two"]}`))
		case "/html-page":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<!doctype html><html><body>Login required</body></html>`))
		case "/server-error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`internal error`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tests := []struct {
		name           string
		path           string
		itemsPath      string
		wantFormatErr  bool
		wantSubstrings []string
	}{
		{
			name:           "wrong items_path data.items when response has items",
			path:           "/top-items",
			itemsPath:      "data.items",
			wantFormatErr:  true,
			wantSubstrings: []string{`Items JSON Path "data.items" not found`, `detected array path: items`},
		},
		{
			name:           "blank items_path on root JSON object",
			path:           "/top-items",
			itemsPath:      "",
			wantFormatErr:  true,
			wantSubstrings: []string{`JSON root is object, not an array`, `detected array path: items`},
		},
		{
			name:           "blank items_path detects nested data.items",
			path:           "/nested-items",
			itemsPath:      "",
			wantFormatErr:  true,
			wantSubstrings: []string{`detected array path: data.items`},
		},
		{
			name:           "items_path points to non-array number",
			path:           "/top-items",
			itemsPath:      "count",
			wantFormatErr:  true,
			wantSubstrings: []string{`Items JSON Path "count" resolved to number, expected an array`, `detected array path: items`},
		},
		{
			name:           "non-object elements in items array",
			path:           "/non-object-items",
			itemsPath:      "items",
			wantFormatErr:  true,
			wantSubstrings: []string{`none are JSON objects`},
		},
		{
			name:           "HTML response instead of JSON",
			path:           "/html-page",
			itemsPath:      "items",
			wantFormatErr:  true,
			wantSubstrings: []string{`response is HTML, not JSON`},
		},
		{
			name:           "HTTP 500 is NOT a response format error",
			path:           "/server-error",
			itemsPath:      "items",
			wantFormatErr:  false,
			wantSubstrings: []string{`upstream status 500`},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.TestDraft(context.Background(), "", SourceInput{
				Provider: "generic_json",
				Config: map[string]string{
					"endpoint":   srv.URL + tc.path,
					"items_path": tc.itemsPath,
				},
			})
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if got := IsResponseFormatError(err); got != tc.wantFormatErr {
				t.Fatalf("IsResponseFormatError(%v) = %v, want %v", err, got, tc.wantFormatErr)
			}
			if tc.wantFormatErr && !errors.Is(err, ErrResponseFormat) {
				t.Fatalf("expected errors.Is(err, ErrResponseFormat) to be true for %v", err)
			}
			for _, sub := range tc.wantSubstrings {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q missing expected substring %q", err.Error(), sub)
				}
			}
		})
	}
}

func TestServiceTestDraftSuccessWarningAndStoredCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/public":
			_, _ = w.Write([]byte(`{"items":[{"id":"1","slug":"go-dev","title":"Go Developer"}]}`))
		case "/custom-keys":
			_, _ = w.Write([]byte(`{"items":[{"job_id":"j1","headline":"Backend Role","summary":"Build APIs"}]}`))
		case "/private":
			if r.Header.Get("Authorization") != "Bearer saved-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"p1","slug":"secret-item","title":"Secret Item"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	svc := setupExternalTestService(t)

	// 1. Unsaved draft succeeds with sample title & slug
	res, err := svc.TestDraft(context.Background(), "", SourceInput{
		Provider: "generic_json",
		Config:   map[string]string{"endpoint": srv.URL + "/public", "items_path": "items"},
	})
	if err != nil {
		t.Fatalf("TestDraft public failed: %v", err)
	}
	if res.Count != 1 || res.SampleTitle != "Go Developer" || res.SampleSlug != "go-dev" || res.Warning != "" {
		t.Fatalf("unexpected TestDraft public result: %+v", res)
	}

	// 2. Missing title key produces a helpful warning listing available keys
	warnRes, err := svc.TestDraft(context.Background(), "", SourceInput{
		Provider: "generic_json",
		Config:   map[string]string{"endpoint": srv.URL + "/custom-keys", "items_path": "items"},
	})
	if err != nil {
		t.Fatalf("TestDraft custom-keys failed: %v", err)
	}
	if warnRes.Count != 1 || !strings.Contains(warnRes.Warning, `Field Mapping JSON`) || !strings.Contains(warnRes.Warning, `headline`) {
		t.Fatalf("expected Field Mapping warning with available keys, got %+v", warnRes)
	}

	// Applying FieldMapping clears the warning
	mappedRes, err := svc.TestDraft(context.Background(), "", SourceInput{
		Provider:     "generic_json",
		Config:       map[string]string{"endpoint": srv.URL + "/custom-keys", "items_path": "items"},
		FieldMapping: map[string]string{"id": "job_id", "title": "headline"},
	})
	if err != nil {
		t.Fatalf("TestDraft mapped failed: %v", err)
	}
	if mappedRes.Warning != "" || mappedRes.SampleTitle != "Backend Role" {
		t.Fatalf("expected mapped TestDraft to succeed cleanly, got %+v", mappedRes)
	}

	// 3. Edit mode preserves stored encrypted credentials when KeepExistingCredentials is true
	saved, err := svc.Create(SourceInput{
		Name:        "Private Feed",
		Slug:        "private-feed",
		Provider:    "generic_json",
		Config:      map[string]string{"endpoint": srv.URL + "/private", "items_path": "items"},
		Credentials: map[string]string{"bearer_token": "saved-secret"},
	})
	if err != nil {
		t.Fatalf("Create private source: %v", err)
	}

	editRes, err := svc.TestDraft(context.Background(), saved.ID, SourceInput{
		Provider:                "generic_json",
		Config:                  map[string]string{"endpoint": srv.URL + "/private", "items_path": "items"},
		KeepExistingCredentials: true,
	})
	if err != nil || editRes.Count != 1 || editRes.SampleTitle != "Secret Item" {
		t.Fatalf("expected TestDraft to reuse stored credentials: res=%+v err=%v", editRes, err)
	}

	// Clearing credentials should fail with 401
	if _, err := svc.TestDraft(context.Background(), saved.ID, SourceInput{
		Provider:         "generic_json",
		Config:           map[string]string{"endpoint": srv.URL + "/private", "items_path": "items"},
		ClearCredentials: true,
	}); err == nil || !strings.Contains(err.Error(), "upstream status 401") {
		t.Fatalf("expected upstream status 401 when credentials are cleared, got %v", err)
	}
}

type credMutatingMockProvider struct {
	key         string
	seenCreds   map[string]string
	mutatePatch map[string]string
}

func (m *credMutatingMockProvider) Info() ProviderInfo {
	return ProviderInfo{Key: m.key, Label: "Cred Mutating Mock"}
}

func (m *credMutatingMockProvider) FetchList(ctx *ProviderContext, _ QueryParams) (*ListResult, error) {
	m.seenCreds = cloneStringMap(ctx.Credentials)
	if len(m.mutatePatch) > 0 && ctx.UpdateCredentials != nil {
		if err := ctx.UpdateCredentials(m.mutatePatch); err != nil {
			return nil, err
		}
	}
	return &ListResult{
		Items: []Item{{ID: "1", Slug: "ok", Title: "OK"}},
		Total: 1,
	}, nil
}

func (m *credMutatingMockProvider) FetchDetail(_ *ProviderContext, _ string) (*Item, error) {
	return nil, nil
}

func TestServiceTestDraftDoesNotPersistRefreshedCredentials(t *testing.T) {
	svc := setupExternalTestService(t)
	mock := &credMutatingMockProvider{
		key:         "mock_refresh",
		mutatePatch: map[string]string{"token": "refreshed-in-draft"},
	}
	svc.RegisterProvider(mock)

	created, err := svc.Create(SourceInput{
		Slug:        "refresh-src",
		Name:        "Refresh Source",
		Provider:    "mock_refresh",
		Status:      "active",
		Credentials: map[string]string{"token": "original-token"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if _, err := svc.TestDraft(context.Background(), created.ID, SourceInput{
		Provider:                "mock_refresh",
		KeepExistingCredentials: true,
	}); err != nil {
		t.Fatalf("TestDraft: %v", err)
	}

	stored, err := svc.loadCredentials(created.ID)
	if err != nil {
		t.Fatalf("loadCredentials: %v", err)
	}
	if stored["token"] != "original-token" {
		t.Fatalf("expected persisted credentials to remain %q after TestDraft, got %q", "original-token", stored["token"])
	}
}

func TestServiceTestDraftClearCredentialsMatchesUpdatePrecedence(t *testing.T) {
	svc := setupExternalTestService(t)
	mock := &credMutatingMockProvider{key: "mock_clear"}
	svc.RegisterProvider(mock)

	created, err := svc.Create(SourceInput{
		Slug:        "clear-src",
		Name:        "Clear Source",
		Provider:    "mock_clear",
		Status:      "active",
		Credentials: map[string]string{"token": "saved-token"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// ClearCredentials must take precedence over newly supplied Credentials, matching Service.Update.
	if _, err := svc.TestDraft(context.Background(), created.ID, SourceInput{
		Provider:                "mock_clear",
		KeepExistingCredentials: true,
		ClearCredentials:        true,
		Credentials:             map[string]string{"token": "newly-entered"},
	}); err != nil {
		t.Fatalf("TestDraft: %v", err)
	}
	if len(mock.seenCreds) != 0 {
		t.Fatalf("expected TestDraft with ClearCredentials=true to send empty credentials, got %#v", mock.seenCreds)
	}
}
