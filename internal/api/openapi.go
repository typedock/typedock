package api

import (
	"net/http"
	"strings"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
)

func (h *Handler) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	spec := BuildOpenAPISpec(core.BasePath(r.Context()))
	writeJSON(w, http.StatusOK, spec)
}

// BuildOpenAPISpec builds the canonical OpenAPI 3.1.0 specification for TypeDock REST API v1.
func BuildOpenAPISpec(basePath string) map[string]any {
	serverURL := "/"
	if bp := strings.TrimRight(strings.TrimSpace(basePath), "/"); bp != "" {
		serverURL = bp
	}

	errResp := map[string]any{
		"description": "Structured error response",
		"content": map[string]any{
			"application/json": map[string]any{
				"schema": map[string]any{"$ref": "#/components/schemas/APIError"},
			},
		},
	}

	bearerSec := []map[string]any{{"bearerAuth": []string{}}}
	jsonBody := func(schemaRef string, required bool) map[string]any {
		return map[string]any{
			"required": required,
			"content": map[string]any{
				"application/json": map[string]any{
					"schema": map[string]any{"$ref": schemaRef},
				},
			},
		}
	}
	okJSON := func(desc string, schema map[string]any) map[string]any {
		return map[string]any{
			"description": desc,
			"content": map[string]any{
				"application/json": map[string]any{
					"schema": schema,
				},
			},
		}
	}

	idParam := map[string]any{
		"name":     "id",
		"in":       "path",
		"required": true,
		"schema":   map[string]any{"type": "string"},
	}
	revParam := map[string]any{
		"name":     "rev",
		"in":       "path",
		"required": true,
		"schema":   map[string]any{"type": "string"},
	}

	contentOps := func(kind, plural string) (map[string]any, map[string]any, map[string]any, map[string]any) {
		readScope := plural + ":read"
		createScope := plural + ":create"
		editScope := plural + ":edit_own | " + plural + ":edit_any"
		deleteScope := plural + ":delete_any"
		if kind == "post" {
			deleteScope = "posts:delete_own | posts:delete_any"
		}

		collection := map[string]any{
			"get": map[string]any{
				"operationId": "list_" + plural,
				"summary":     "List " + plural,
				"security":    bearerSec,
				"x-scope":     readScope,
				"parameters": []map[string]any{
					{"name": "status", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"draft", "published", "scheduled", "trash"}}},
					{"name": "q", "in": "query", "schema": map[string]any{"type": "string"}},
					{"name": "external_source", "in": "query", "schema": map[string]any{"type": "string"}},
					{"name": "external_id", "in": "query", "schema": map[string]any{"type": "string"}},
					{"name": "page", "in": "query", "schema": map[string]any{"type": "integer", "minimum": 1}},
					{"name": "limit", "in": "query", "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}},
				},
				"responses": map[string]any{
					"200": okJSON("Paginated list of "+plural, map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
				},
			},
			"post": map[string]any{
				"operationId": "create_" + kind,
				"summary":     "Create or idempotently upsert a " + kind + " (by external_id)",
				"description": "Supply external_id (and optional external_source) for safe idempotent retries.",
				"security":    bearerSec,
				"x-scope":     createScope,
				"requestBody": jsonBody("#/components/schemas/ContentPayload", true),
				"responses": map[string]any{
					"200": okJSON("Upserted existing "+kind, map[string]any{"type": "object"}),
					"201": okJSON("Created "+kind, map[string]any{"type": "object"}),
					"400": errResp,
					"401": errResp,
					"403": errResp,
					"409": errResp,
					"422": errResp,
				},
			},
		}

		item := map[string]any{
			"get": map[string]any{
				"operationId": "get_" + kind,
				"summary":     "Get a single " + kind + " by ID",
				"security":    bearerSec,
				"x-scope":     readScope,
				"parameters":  []map[string]any{idParam},
				"responses": map[string]any{
					"200": okJSON("Single "+kind, map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
					"404": errResp,
				},
			},
			"put": map[string]any{
				"operationId": "replace_" + kind,
				"summary":     "Update a " + kind + " by ID",
				"security":    bearerSec,
				"x-scope":     editScope,
				"parameters":  []map[string]any{idParam},
				"requestBody": jsonBody("#/components/schemas/ContentPayload", true),
				"responses": map[string]any{
					"200": okJSON("Updated "+kind, map[string]any{"type": "object"}),
					"400": errResp,
					"401": errResp,
					"403": errResp,
					"404": errResp,
					"409": errResp,
					"422": errResp,
				},
			},
			"patch": map[string]any{
				"operationId": "patch_" + kind,
				"summary":     "Partially update a " + kind + " by ID",
				"security":    bearerSec,
				"x-scope":     editScope,
				"parameters":  []map[string]any{idParam},
				"requestBody": jsonBody("#/components/schemas/ContentPayload", true),
				"responses": map[string]any{
					"200": okJSON("Updated "+kind, map[string]any{"type": "object"}),
					"400": errResp,
					"401": errResp,
					"403": errResp,
					"404": errResp,
					"409": errResp,
					"422": errResp,
				},
			},
			"delete": map[string]any{
				"operationId": "delete_" + kind,
				"summary":     "Move a " + kind + " to trash (or permanently delete with ?force=1)",
				"security":    bearerSec,
				"x-scope":     deleteScope,
				"parameters": []map[string]any{
					idParam,
					{"name": "force", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"1"}}},
				},
				"responses": map[string]any{
					"200": okJSON("Deleted "+kind, map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
					"404": errResp,
				},
			},
		}

		revisions := map[string]any{
			"get": map[string]any{
				"operationId": "list_" + kind + "_revisions",
				"summary":     "List revision history for a " + kind,
				"security":    bearerSec,
				"x-scope":     readScope,
				"parameters": []map[string]any{
					idParam,
					{"name": "limit", "in": "query", "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}},
				},
				"responses": map[string]any{
					"200": okJSON("Revision list", map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
					"404": errResp,
				},
			},
		}

		restore := map[string]any{
			"post": map[string]any{
				"operationId": "restore_" + kind + "_revision",
				"summary":     "Restore a " + kind + " to a previous revision (saving current state to history first)",
				"security":    bearerSec,
				"x-scope":     editScope,
				"parameters":  []map[string]any{idParam, revParam},
				"responses": map[string]any{
					"200": okJSON("Restored "+kind, map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
					"404": errResp,
				},
			},
		}

		return collection, item, revisions, restore
	}

	postsCol, postsItem, postsRevs, postsRestore := contentOps("post", "posts")
	pagesCol, pagesItem, pagesRevs, pagesRestore := contentOps("page", "pages")

	paths := map[string]any{
		"/api/v1": map[string]any{
			"get": map[string]any{
				"operationId": "get_api_root",
				"summary":     "API discovery root",
				"responses": map[string]any{
					"200": okJSON("API endpoint index", map[string]any{"type": "object"}),
				},
			},
		},
		"/api/v1/manifest": map[string]any{
			"get": map[string]any{
				"operationId": "get_manifest",
				"summary":     "Site capabilities, active theme, templates, and component schemas",
				"security":    bearerSec,
				"responses": map[string]any{
					"200": okJSON("CMS capability manifest", map[string]any{"type": "object"}),
					"401": errResp,
				},
			},
		},
		"/api/v1/openapi.json": map[string]any{
			"get": map[string]any{
				"operationId": "get_openapi_spec",
				"summary":     "OpenAPI 3.1.0 specification for TypeDock REST API v1",
				"security":    bearerSec,
				"responses": map[string]any{
					"200": okJSON("OpenAPI 3.1.0 JSON document", map[string]any{"type": "object"}),
					"401": errResp,
				},
			},
		},
		"/api/v1/posts":                              postsCol,
		"/api/v1/posts/{id}":                         postsItem,
		"/api/v1/posts/{id}/revisions":               postsRevs,
		"/api/v1/posts/{id}/revisions/{rev}/restore": postsRestore,
		"/api/v1/pages":                              pagesCol,
		"/api/v1/pages/{id}":                         pagesItem,
		"/api/v1/pages/{id}/revisions":               pagesRevs,
		"/api/v1/pages/{id}/revisions/{rev}/restore": pagesRestore,
		"/api/v1/categories": map[string]any{
			"get": map[string]any{
				"operationId": "list_categories",
				"summary":     "List categories (or filter by ?slug=)",
				"security":    bearerSec,
				"x-scope":     "posts:read",
				"parameters":  []map[string]any{{"name": "slug", "in": "query", "schema": map[string]any{"type": "string"}}},
				"responses": map[string]any{
					"200": okJSON("Category list", map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
				},
			},
			"post": map[string]any{
				"operationId": "create_category",
				"summary":     "Create a category (idempotent by normalized slug)",
				"security":    bearerSec,
				"x-scope":     "categories:manage",
				"requestBody": jsonBody("#/components/schemas/CategoryPayload", true),
				"responses": map[string]any{
					"200": okJSON("Existing category returned", map[string]any{"type": "object"}),
					"201": okJSON("Created category", map[string]any{"type": "object"}),
					"400": errResp,
					"401": errResp,
					"403": errResp,
					"422": errResp,
				},
			},
		},
		"/api/v1/categories/{id}": map[string]any{
			"patch": map[string]any{
				"operationId": "patch_category",
				"summary":     "Partially update a category (name, slug, description, parent_id, sort_order)",
				"security":    bearerSec,
				"x-scope":     "categories:manage",
				"parameters":  []map[string]any{idParam},
				"requestBody": jsonBody("#/components/schemas/CategoryPayload", true),
				"responses": map[string]any{
					"200": okJSON("Updated category", map[string]any{"type": "object"}),
					"400": errResp,
					"401": errResp,
					"403": errResp,
					"404": errResp,
					"422": errResp,
				},
			},
			"delete": map[string]any{
				"operationId": "delete_category",
				"summary":     "Delete a category by ID",
				"security":    bearerSec,
				"x-scope":     "categories:manage",
				"parameters":  []map[string]any{idParam},
				"responses": map[string]any{
					"200": okJSON("Deleted category", map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
					"404": errResp,
				},
			},
		},
		"/api/v1/tags": map[string]any{
			"get": map[string]any{
				"operationId": "list_tags",
				"summary":     "List tags (or filter by ?slug=)",
				"security":    bearerSec,
				"x-scope":     "posts:read",
				"parameters":  []map[string]any{{"name": "slug", "in": "query", "schema": map[string]any{"type": "string"}}},
				"responses": map[string]any{
					"200": okJSON("Tag list", map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
				},
			},
			"post": map[string]any{
				"operationId": "create_tag",
				"summary":     "Create a tag (idempotent by normalized slug)",
				"security":    bearerSec,
				"x-scope":     "tags:manage",
				"requestBody": jsonBody("#/components/schemas/TagPayload", true),
				"responses": map[string]any{
					"200": okJSON("Existing tag returned", map[string]any{"type": "object"}),
					"201": okJSON("Created tag", map[string]any{"type": "object"}),
					"400": errResp,
					"401": errResp,
					"403": errResp,
					"422": errResp,
				},
			},
		},
		"/api/v1/tags/{id}": map[string]any{
			"patch": map[string]any{
				"operationId": "patch_tag",
				"summary":     "Partially update a tag (name, slug)",
				"security":    bearerSec,
				"x-scope":     "tags:manage",
				"parameters":  []map[string]any{idParam},
				"requestBody": jsonBody("#/components/schemas/TagPayload", true),
				"responses": map[string]any{
					"200": okJSON("Updated tag", map[string]any{"type": "object"}),
					"400": errResp,
					"401": errResp,
					"403": errResp,
					"404": errResp,
					"422": errResp,
				},
			},
			"delete": map[string]any{
				"operationId": "delete_tag",
				"summary":     "Delete a tag by ID",
				"security":    bearerSec,
				"x-scope":     "tags:manage",
				"parameters":  []map[string]any{idParam},
				"responses": map[string]any{
					"200": okJSON("Deleted tag", map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
					"404": errResp,
				},
			},
		},
		"/api/v1/media": map[string]any{
			"get": map[string]any{
				"operationId": "list_media",
				"summary":     "List uploaded media items",
				"security":    bearerSec,
				"x-scope":     "media:read",
				"parameters": []map[string]any{
					{"name": "q", "in": "query", "schema": map[string]any{"type": "string"}},
					{"name": "type", "in": "query", "schema": map[string]any{"type": "string"}},
					{"name": "page", "in": "query", "schema": map[string]any{"type": "integer", "minimum": 1}},
					{"name": "limit", "in": "query", "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}},
				},
				"responses": map[string]any{
					"200": okJSON("Paginated media list", map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
				},
			},
			"post": map[string]any{
				"operationId": "upload_media",
				"summary":     "Upload a media file (multipart/form-data field 'file')",
				"security":    bearerSec,
				"x-scope":     "media:upload",
				"requestBody": map[string]any{
					"required": true,
					"content": map[string]any{
						"multipart/form-data": map[string]any{
							"schema": map[string]any{
								"type":     "object",
								"required": []string{"file"},
								"properties": map[string]any{
									"file": map[string]any{"type": "string", "format": "binary"},
								},
							},
						},
					},
				},
				"responses": map[string]any{
					"201": okJSON("Uploaded media item", map[string]any{"type": "object"}),
					"400": errResp,
					"401": errResp,
					"403": errResp,
				},
			},
		},
		"/api/v1/media/import": map[string]any{
			"post": map[string]any{
				"operationId": "import_media",
				"summary":     "Import and deduplicate remote media from a URL",
				"security":    bearerSec,
				"x-scope":     "media:upload",
				"requestBody": jsonBody("#/components/schemas/MediaImportPayload", true),
				"responses": map[string]any{
					"200": okJSON("Deduplicated existing media item", map[string]any{"type": "object"}),
					"201": okJSON("Imported media item", map[string]any{"type": "object"}),
					"400": errResp,
					"401": errResp,
					"403": errResp,
					"422": errResp,
				},
			},
		},
		"/api/v1/media/{id}": map[string]any{
			"get": map[string]any{
				"operationId": "get_media",
				"summary":     "Get metadata for a media item",
				"security":    bearerSec,
				"x-scope":     "media:read",
				"parameters":  []map[string]any{idParam},
				"responses": map[string]any{
					"200": okJSON("Single media item", map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
					"404": errResp,
				},
			},
			"delete": map[string]any{
				"operationId": "delete_media",
				"summary":     "Delete a media item",
				"security":    bearerSec,
				"x-scope":     "media:delete_own | media:manage_any",
				"parameters":  []map[string]any{idParam},
				"responses": map[string]any{
					"200": okJSON("Deleted media item", map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
					"404": errResp,
				},
			},
		},
		"/api/v1/audit": map[string]any{
			"get": map[string]any{
				"operationId": "list_audit_log",
				"summary":     "List recorded audit log entries from change_log",
				"security":    bearerSec,
				"x-scope":     "settings:manage",
				"parameters": []map[string]any{
					{"name": "target_type", "in": "query", "schema": map[string]any{"type": "string"}},
					{"name": "target_id", "in": "query", "schema": map[string]any{"type": "string"}},
					{"name": "action", "in": "query", "schema": map[string]any{"type": "string"}},
					{"name": "user_id", "in": "query", "schema": map[string]any{"type": "string"}},
					{"name": "page", "in": "query", "schema": map[string]any{"type": "integer", "minimum": 1}},
					{"name": "per_page", "in": "query", "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}},
				},
				"responses": map[string]any{
					"200": okJSON("Paginated audit log entries", map[string]any{"type": "object"}),
					"401": errResp,
					"403": errResp,
				},
			},
		},
		"/api/v1/sources/{slug}/revalidate": map[string]any{
			"post": map[string]any{
				"operationId": "revalidate_external_source",
				"summary":     "Invalidate (and optionally warm) an external source cache using its revalidate_secret",
				"parameters": []map[string]any{
					{"name": "slug", "in": "path", "required": true, "schema": map[string]any{"type": "string"}},
					{"name": "warm", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"1", "true"}}},
				},
				"responses": map[string]any{
					"200": okJSON("Revalidation result", map[string]any{"type": "object"}),
					"401": errResp,
					"429": errResp,
					"502": errResp,
				},
			},
		},
	}

	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "TypeDock REST API",
			"version":     core.Version,
			"description": "Content and media REST API for TypeDock CMS. Site configuration and file-based operations are managed via the TypeDock CLI.",
		},
		"servers": []map[string]any{
			{"url": serverURL},
		},
		"x-scopes": auth.ValidScopes(),
		"paths":    paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"bearerAuth": map[string]any{
					"type":         "http",
					"scheme":       "bearer",
					"bearerFormat": "td_<hex>",
				},
			},
			"schemas": map[string]any{
				"APIError": map[string]any{
					"type":     "object",
					"required": []string{"error", "code", "retryable"},
					"properties": map[string]any{
						"error":     map[string]any{"type": "string"},
						"code":      map[string]any{"type": "string"},
						"field":     map[string]any{"type": "string"},
						"hint":      map[string]any{"type": "string"},
						"retryable": map[string]any{"type": "boolean"},
					},
				},
				"ContentPayload": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"title":            map[string]any{"type": "string"},
						"slug":             map[string]any{"type": "string"},
						"body":             map[string]any{"type": "string", "description": "Tiptap 3 JSON document serialized as a JSON string"},
						"body_html":        map[string]any{"type": "string"},
						"body_markdown":    map[string]any{"type": "string"},
						"excerpt":          map[string]any{"type": "string"},
						"parent_id":        map[string]any{"type": "string"},
						"parent_slug":      map[string]any{"type": "string"},
						"sort_order":       map[string]any{"type": "integer"},
						"template":         map[string]any{"type": "string"},
						"layout":           map[string]any{"type": "string"},
						"status":           map[string]any{"type": "string", "enum": []string{"draft", "published", "scheduled", "trash"}},
						"published_at":     map[string]any{"type": "string", "format": "date-time"},
						"scheduled_at":     map[string]any{"type": "string", "format": "date-time"},
						"category_ids":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"tag_ids":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"og_image_id":      map[string]any{"type": "string"},
						"seo_title":        map[string]any{"type": "string"},
						"meta_description": map[string]any{"type": "string"},
						"canonical_url":    map[string]any{"type": "string"},
						"robots":           map[string]any{"type": "string"},
						"external_source":  map[string]any{"type": "string"},
						"external_id":      map[string]any{"type": "string"},
						"external_url":     map[string]any{"type": "string"},
					},
				},
				"CategoryPayload": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name":        map[string]any{"type": "string"},
						"slug":        map[string]any{"type": "string"},
						"description": map[string]any{"type": "string"},
						"parent_id":   map[string]any{"type": "string"},
						"sort_order":  map[string]any{"type": "integer"},
					},
				},
				"TagPayload": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name": map[string]any{"type": "string"},
						"slug": map[string]any{"type": "string"},
					},
				},
				"MediaImportPayload": map[string]any{
					"type":     "object",
					"required": []string{"source_url"},
					"properties": map[string]any{
						"source_url":      map[string]any{"type": "string", "format": "uri"},
						"filename":        map[string]any{"type": "string"},
						"alt_text":        map[string]any{"type": "string"},
						"caption":         map[string]any{"type": "string"},
						"external_source": map[string]any{"type": "string"},
						"external_id":     map[string]any{"type": "string"},
					},
				},
			},
		},
	}
}
