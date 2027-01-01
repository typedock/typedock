package backup

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/media"
)

// ContentImportOptions configures an in-place content & media overwrite import from a TypeDock backup ZIP.
type ContentImportOptions struct {
	DefaultAuthorID string
	BasePath        string
	NewURL          string
	RewriteURLs     bool
}

// ContentImportResult summarizes what was overwritten, imported, skipped, or warned during content import.
type ContentImportResult struct {
	Manifest         *Manifest      `json:"-"`
	SourceName       string         `json:"source_name,omitempty"`
	PostsImported    int            `json:"posts_imported"`
	PagesImported    int            `json:"pages_imported"`
	Categories       int            `json:"categories"`
	Tags             int            `json:"tags"`
	Menus            int            `json:"menus"`
	Slots            int            `json:"slots"`
	SettingsImported int            `json:"settings_imported"`
	MediaImported    int            `json:"media_imported"`
	MediaSkipped     int            `json:"media_skipped"`
	RestoredRows     map[string]int `json:"restored_rows,omitempty"`
	SkippedItems     []string       `json:"skipped_items,omitempty"`
	Warnings         []string       `json:"warnings,omitempty"`
}

type backupMediaRecord struct {
	ID               string
	Path             string
	OriginalFilename string
	MimeType         string
	FileSize         int64
	Width            int64
	Height           int64
	AltText          string
	Caption          string
	Folder           string
	Thumbnails       string
	StorageDriver    string
	StorageKey       string
	CreatedAt        string
}

type pathRewritePair struct {
	oldVal string
	newVal string
}

// isSafeContentImportOptionKey reports whether a site_options key is a safe site/theme/SEO/content
// setting eligible for in-place backup content import. Users, mail, secrets, plugins, storage,
// backup, sync, and internal state options are intentionally excluded.
func isSafeContentImportOptionKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "" || IsSecretOptionKey(k) || IsMailOptionKey(k) {
		return false
	}
	return strings.HasPrefix(k, "site.") ||
		strings.HasPrefix(k, "theme.") ||
		strings.HasPrefix(k, "seo.") ||
		strings.HasPrefix(k, "content.")
}

// ImportContentFromArchive verifies zipPath using VerifyArchive rules and performs an in-place
// overwrite of content (posts, pages, revisions, taxonomies, menus, slots, SEO, safe site/theme settings)
// and media (re-uploading archive uploads/ via mediaSvc so managed/stateless modes offload to S3/R2/GCS).
//
// Intentionally untouched: users, sessions, API keys, password resets, APP_KEY/SESSION_SECRET/config.json,
// environment-dependent secrets (plugin.cloud-storage.*, plugin.backup.*, mail.*, plugins.*),
// filesystem themes/plugins/embeds/locales, and package_releases.
func ImportContentFromArchive(
	ctx context.Context,
	cfg *core.Config,
	database *db.DB,
	mediaSvc *media.Service,
	zipPath string,
	opts ContentImportOptions,
) (res *ContentImportResult, err error) {
	if cfg == nil || database == nil {
		return nil, errors.New("content import requires config and database")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("open backup archive: %w", err)
	}
	defer func() {
		err = errors.Join(err, zr.Close())
	}()

	manifest, err := verifyZipReader(&zr.Reader)
	if err != nil {
		return nil, fmt.Errorf("verify backup archive: %w", err)
	}

	destSchema := queryLatestSchemaVersion(ctx, database)
	if manifest.SchemaVersion != "" && destSchema != "" && manifest.SchemaVersion > destSchema {
		return nil, fmt.Errorf("backup schema version %s is newer than this TypeDock version (%s); upgrade TypeDock first", manifest.SchemaVersion, destSchema)
	}

	if !manifest.HasComponent(ComponentContent) &&
		!manifest.HasComponent(ComponentMediaMeta) &&
		!manifest.HasComponent(ComponentUploads) &&
		!manifest.HasComponent(ComponentSettings) {
		return nil, errors.New("backup archive does not contain importable content, settings, or media")
	}

	byPath := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		byPath[f.Name] = f
	}

	result := &ContentImportResult{
		Manifest:     manifest,
		RestoredRows: map[string]int{},
	}

	// Document intentionally skipped components from the archive.
	if manifest.HasComponent(ComponentUsers) {
		result.SkippedItems = append(result.SkippedItems, "Users & API keys (preserved existing accounts and sessions)")
	}
	if manifest.HasComponent(ComponentMail) {
		result.SkippedItems = append(result.SkippedItems, "Mail settings (preserved existing SMTP/sendmail configuration)")
	}
	if manifest.HasComponent(ComponentSecrets) {
		result.SkippedItems = append(result.SkippedItems, "Secrets & APP_KEY (preserved existing encryption keys and credentials)")
	}
	var skippedFileComps []string
	for _, c := range []Component{ComponentThemes, ComponentPlugins, ComponentEmbedsFiles, ComponentLocalesFiles} {
		if manifest.HasComponent(c) {
			skippedFileComps = append(skippedFileComps, string(c))
		}
	}
	if len(skippedFileComps) > 0 {
		result.SkippedItems = append(result.SkippedItems,
			fmt.Sprintf("Filesystem packages (%s) — install themes/plugins/embeds separately via Admin or -cli packages", strings.Join(skippedFileComps, ", ")))
	}

	// Snapshot pre-existing destination media so existing records and files are preserved
	// and can be reused by ID or path when the archive omits uploads/ or reuses remote URLs.
	existingMediaByID, existingMediaByPath, err := loadExistingMediaIndex(ctx, database)
	if err != nil {
		return nil, fmt.Errorf("list existing media: %w", err)
	}

	// Phase 1: Parse db/media.jsonl and upload archive uploads/* through mediaSvc
	// BEFORE starting the DB transaction (avoids SQLite write-lock deadlocks and remote I/O inside a tx).
	mediaRecordsByPath, mediaRecordsList, err := parseBackupMediaJSONL(byPath["db/media.jsonl"])
	if err != nil {
		return nil, fmt.Errorf("parse backup media metadata: %w", err)
	}

	oldMediaIDToNew := map[string]string{}
	validNewMediaIDs := map[string]bool{}
	var newlyCreatedMediaIDs []string
	mediaRewriteMap := map[string]string{}
	handledOldMediaIDs := map[string]bool{}

	committed := false
	defer func() {
		if !committed && mediaSvc != nil {
			for _, id := range newlyCreatedMediaIDs {
				if delErr := mediaSvc.Delete(id); delErr != nil {
					slog.Warn("cleanup newly uploaded media after failed content import", "id", id, "err", delErr)
				}
			}
		}
	}()

	registerMediaRewrites := func(oldRelPath string, oldRec *backupMediaRecord, newURL string) {
		if newURL == "" {
			return
		}
		cleanRel := strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(oldRelPath), `\`, "/"), "/")
		if cleanRel != "" {
			canonOld := "/uploads/" + strings.TrimPrefix(cleanRel, "uploads/")
			mediaRewriteMap[canonOld] = newURL
			if bp := core.NormalizeBasePath(manifest.AppBasePath); bp != "" {
				mediaRewriteMap[bp+canonOld] = newURL
			}
			if oldApp := strings.TrimRight(strings.TrimSpace(manifest.AppURL), "/"); oldApp != "" {
				mediaRewriteMap[oldApp+canonOld] = newURL
				if bp := core.NormalizeBasePath(manifest.AppBasePath); bp != "" && !strings.HasSuffix(oldApp, bp) {
					mediaRewriteMap[oldApp+bp+canonOld] = newURL
				}
			}
		}
		if oldRec != nil && strings.TrimSpace(oldRec.Path) != "" {
			rawPath := strings.TrimSpace(oldRec.Path)
			if strings.HasPrefix(rawPath, "http://") || strings.HasPrefix(rawPath, "https://") {
				mediaRewriteMap[rawPath] = newURL
			} else {
				normPath := "/uploads/" + strings.TrimPrefix(strings.TrimLeft(rawPath, "/"), "uploads/")
				mediaRewriteMap[normPath] = newURL
			}
		}
	}

	// Build a set of known generated thumbnail/variant paths from archived media.thumbnails
	// (plus a fallback parent-ID check when uploads/ contains variants alongside their original)
	// so generated derivatives are never imported as independent media library entries.
	variantPaths := map[string]bool{}
	parentIDs := map[string]bool{}
	for _, rec := range mediaRecordsList {
		if rec.ID != "" {
			parentIDs[rec.ID] = true
		}
		for _, v := range media.UnmarshalVariants(rec.Thumbnails, "", "") {
			if normV := normalizeMediaRelPath(v.Path); normV != "" {
				variantPaths[normV] = true
			}
		}
	}
	for _, zf := range zr.File {
		if !strings.HasPrefix(zf.Name, "uploads/") || zf.FileInfo().IsDir() {
			continue
		}
		rel := strings.TrimPrefix(zf.Name, "uploads/")
		if cid, isVar := media.ExtractMediaIDFromRelPath(rel); cid != "" && !isVar {
			parentIDs[cid] = true
		}
	}

	if mediaSvc != nil {
		for _, zf := range zr.File {
			if !strings.HasPrefix(zf.Name, "uploads/") || zf.FileInfo().IsDir() {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			rel := strings.TrimPrefix(zf.Name, "uploads/")
			if err := validateZipEntryPath(rel); err != nil {
				return nil, err
			}
			normRel := normalizeMediaRelPath(rel)
			if variantPaths[normRel] {
				continue
			}
			if cid, isVar := media.ExtractMediaIDFromRelPath(normRel); isVar && parentIDs[cid] && findBackupMediaRecord(mediaRecordsByPath, rel) == nil {
				continue
			}
			rawBytes, rErr := readZipFileBytes(zf)
			if rErr != nil {
				return nil, fmt.Errorf("read backup media %q: %w", zf.Name, rErr)
			}

			oldRec := findBackupMediaRecord(mediaRecordsByPath, rel)
			origName := filepath.Base(rel)
			if oldRec != nil && strings.TrimSpace(oldRec.OriginalFilename) != "" {
				origName = oldRec.OriginalFilename
			}

			uploaded, upErr := mediaSvc.Upload(origName, bytes.NewReader(rawBytes), opts.DefaultAuthorID, opts.BasePath)
			if upErr != nil {
				errLower := strings.ToLower(upErr.Error())
				if strings.Contains(errLower, "unsupported file type") || strings.Contains(errLower, "empty file") || strings.Contains(errLower, "exceeds maximum size") {
					result.MediaSkipped++
					result.Warnings = append(result.Warnings, fmt.Sprintf("Skipped upload %q: %v", rel, upErr))
					continue
				}
				return nil, fmt.Errorf("import media %q: %w", rel, upErr)
			}
			newlyCreatedMediaIDs = append(newlyCreatedMediaIDs, uploaded.ID)
			validNewMediaIDs[uploaded.ID] = true
			result.MediaImported++

			if oldRec != nil {
				oldMediaIDToNew[oldRec.ID] = uploaded.ID
				handledOldMediaIDs[oldRec.ID] = true
				folder := strings.TrimSpace(oldRec.Folder)
				if folder == "" {
					folder = "/"
				}
				if _, updErr := database.ExecContext(ctx,
					`UPDATE media SET alt_text = ?, caption = ?, folder = ? WHERE id = ?`,
					oldRec.AltText, oldRec.Caption, folder, uploaded.ID,
				); updErr != nil {
					result.Warnings = append(result.Warnings, fmt.Sprintf("Could not restore metadata for media %q: %v", origName, updErr))
				}
			}
			registerMediaRewrites(rel, oldRec, uploaded.CanonicalURL)
		}
	}

	// Reconcile media rows in db/media.jsonl that were NOT present in uploads/
	// (e.g. remote S3/R2 URLs or metadata-only backups where existing local files remain intact).
	var remoteMediaToInsert []*backupMediaRecord
	for _, rec := range mediaRecordsList {
		if handledOldMediaIDs[rec.ID] {
			continue
		}
		if strings.HasPrefix(rec.Path, "http://") || strings.HasPrefix(rec.Path, "https://") {
			if existingPath, ok := existingMediaByID[rec.ID]; ok && existingPath == rec.Path {
				oldMediaIDToNew[rec.ID] = rec.ID
				validNewMediaIDs[rec.ID] = true
				continue
			}
			if existingID, ok := existingMediaByPath[rec.Path]; ok {
				oldMediaIDToNew[rec.ID] = existingID
				validNewMediaIDs[existingID] = true
				continue
			}
			remoteMediaToInsert = append(remoteMediaToInsert, rec)
			continue
		}
		normPath := normalizeMediaRelPath(rec.Path)
		if existingPath, ok := existingMediaByID[rec.ID]; ok && normalizeMediaRelPath(existingPath) == normPath {
			oldMediaIDToNew[rec.ID] = rec.ID
			validNewMediaIDs[rec.ID] = true
			continue
		}
		if existingID, ok := existingMediaByPath[normPath]; ok && normPath != "" {
			oldMediaIDToNew[rec.ID] = existingID
			validNewMediaIDs[existingID] = true
			continue
		}
		result.MediaSkipped++
		result.Warnings = append(result.Warnings, fmt.Sprintf("Media file %q (%s) was not included in archive uploads/ and was not found locally; skipped.", rec.OriginalFilename, rec.Path))
	}

	// Build ordered rewrite list: longest media paths first, then optional oldURL -> newURL.
	mediaRewrites := make([]pathRewritePair, 0, len(mediaRewriteMap))
	for oldP, newP := range mediaRewriteMap {
		if oldP != "" && newP != "" && oldP != newP {
			mediaRewrites = append(mediaRewrites, pathRewritePair{oldVal: oldP, newVal: newP})
		}
	}
	sort.Slice(mediaRewrites, func(i, j int) bool {
		if len(mediaRewrites[i].oldVal) != len(mediaRewrites[j].oldVal) {
			return len(mediaRewrites[i].oldVal) > len(mediaRewrites[j].oldVal)
		}
		return mediaRewrites[i].oldVal < mediaRewrites[j].oldVal
	})

	oldURL := strings.TrimRight(strings.TrimSpace(manifest.AppURL), "/")
	newURL := strings.TrimRight(strings.TrimSpace(opts.NewURL), "/")
	doRewriteURL := opts.RewriteURLs && oldURL != "" && newURL != "" && oldURL != newURL

	rewriteText := func(s string, includeSiteURL bool) string {
		for _, pair := range mediaRewrites {
			if strings.Contains(s, pair.oldVal) {
				s = strings.ReplaceAll(s, pair.oldVal, pair.newVal)
			}
		}
		if includeSiteURL && doRewriteURL && strings.Contains(s, oldURL) {
			s = strings.ReplaceAll(s, oldURL, newURL)
		}
		return s
	}

	// Phase 2: Overwrite content tables, remote media refs, media_tags, and safe site_options in one transaction.
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin content import transaction: %w", err)
	}
	txCommitted := false
	defer func() {
		if !txCommitted {
			if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
				err = errors.Join(err, rbErr)
			}
		}
	}()

	knownUsers, err := loadExistingIDs(ctx, tx, "users")
	if err != nil {
		return nil, err
	}

	// Insert remote-URL media records (e.g. previously offloaded to external CDN) with fresh IDs to avoid collisions.
	for _, rec := range remoteMediaToInsert {
		newID := core.NewID()
		authorArg := any(nil)
		if opts.DefaultAuthorID != "" && knownUsers[opts.DefaultAuthorID] {
			authorArg = opts.DefaultAuthorID
		}
		folder := strings.TrimSpace(rec.Folder)
		if folder == "" {
			folder = "/"
		}
		createdAt := rec.CreatedAt
		if createdAt == "" {
			createdAt = core.NowUTC()
		}
		var wArg, hArg any
		if rec.Width > 0 {
			wArg = rec.Width
		}
		if rec.Height > 0 {
			hArg = rec.Height
		}
		var thumbsArg any
		if strings.TrimSpace(rec.Thumbnails) != "" {
			thumbsArg = rec.Thumbnails
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO media (id, path, original_filename, mime_type, file_size, width, height, alt_text, caption, folder, thumbnails, uploaded_by, storage_driver, storage_key, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'remote_url', '', ?)
		`, newID, rec.Path, rec.OriginalFilename, rec.MimeType, rec.FileSize, wArg, hArg, rec.AltText, rec.Caption, folder, thumbsArg, authorArg, createdAt); err != nil {
			return nil, fmt.Errorf("insert remote media record %q: %w", rec.OriginalFilename, err)
		}
		oldMediaIDToNew[rec.ID] = newID
		validNewMediaIDs[newID] = true
		newlyCreatedMediaIDs = append(newlyCreatedMediaIDs, newID)
		result.MediaImported++
	}

	// Clear content tables in reverse FK order (skip locales if backup has no locales dump).
	hasLocalesDump := byPath["db/locales.jsonl"] != nil
	if manifest.HasComponent(ComponentContent) {
		for i := len(orderedTables) - 1; i >= 0; i-- {
			spec := orderedTables[i]
			if spec.Component != ComponentContent {
				continue
			}
			if spec.Name == "locales" && !hasLocalesDump {
				continue
			}
			if spec.SelfRefParent {
				if _, err := tx.ExecContext(ctx, "UPDATE "+spec.Name+" SET parent_id = NULL"); err != nil {
					return nil, fmt.Errorf("clear parent links in %s: %w", spec.Name, err)
				}
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+spec.Name); err != nil {
				return nil, fmt.Errorf("clear table %s: %w", spec.Name, err)
			}
		}

		for _, spec := range orderedTables {
			if spec.Component != ComponentContent {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			zf, ok := byPath["db/"+spec.Name+".jsonl"]
			if !ok {
				continue
			}

			transform := func(cols []string, row []any) ([]any, bool, error) {
				switch spec.Name {
				case "posts":
					remapUserColumn(cols, row, "author_id", knownUsers, opts.DefaultAuthorID)
					rewriteRowStringCols(cols, row, rewriteText, true, "body", "body_markdown", "excerpt")
					if strings.EqualFold(columnString(cols, row, "post_type"), "page") {
						result.PagesImported++
					} else {
						result.PostsImported++
					}
				case "post_revisions":
					remapUserColumn(cols, row, "author_id", knownUsers, opts.DefaultAuthorID)
					rewriteRowStringCols(cols, row, rewriteText, true, "body", "body_markdown")
				case "seo_meta":
					ogID := columnString(cols, row, "og_image_id")
					if ogID != "" {
						if mapped, ok := oldMediaIDToNew[ogID]; ok {
							setColumnValue(cols, row, "og_image_id", mapped)
						} else if !validNewMediaIDs[ogID] {
							setColumnValue(cols, row, "og_image_id", nil)
						}
					}
					rewriteRowStringCols(cols, row, rewriteText, true, "og_image_url")
					if doRewriteURL {
						rewriteStringColumns(cols, row, oldURL, newURL, "canonical_url")
					}
				case "menu_items":
					if doRewriteURL {
						rewriteStringColumns(cols, row, oldURL, newURL, "url")
					}
				case "slot_placements":
					rewriteRowStringCols(cols, row, rewriteText, true, "params")
				}
				return row, true, nil
			}

			n, rErr := restoreTableFromZip(ctx, tx, zf, spec, transform)
			if rErr != nil {
				return nil, fmt.Errorf("import table %s: %w", spec.Name, rErr)
			}
			if spec.Name == "posts" {
				if rgErr := content.RecomputeReaderGateMetadata(ctx, tx); rgErr != nil {
					return nil, fmt.Errorf("recompute imported post reader_gate metadata: %w", rgErr)
				}
			}
			result.RestoredRows[spec.Name] = n
			switch spec.Name {
			case "categories":
				result.Categories = n
			case "tags":
				result.Tags = n
			case "menus":
				result.Menus = n
			case "slot_placements":
				result.Slots = n
			}
		}
	}

	// Restore media_tags for imported or reused media (replace tags per target media_id safely).
	if zf, ok := byPath["db/media_tags.jsonl"]; ok && len(oldMediaIDToNew) > 0 {
		clearedTagMedia := map[string]bool{}
		for _, newID := range oldMediaIDToNew {
			if newID == "" || clearedTagMedia[newID] {
				continue
			}
			clearedTagMedia[newID] = true
			if _, delErr := tx.ExecContext(ctx, `DELETE FROM media_tags WHERE media_id = ?`, newID); delErr != nil {
				return nil, fmt.Errorf("clear media_tags for %s: %w", newID, delErr)
			}
		}
		n, rErr := restoreTableFromZip(ctx, tx, zf, tableSpec{Name: "media_tags", Component: ComponentMediaMeta}, func(cols []string, row []any) ([]any, bool, error) {
			oldID := columnString(cols, row, "media_id")
			newID, ok := oldMediaIDToNew[oldID]
			if !ok || newID == "" {
				return nil, false, nil
			}
			setColumnValue(cols, row, "media_id", newID)
			return row, true, nil
		})
		if rErr != nil {
			return nil, fmt.Errorf("import media_tags: %w", rErr)
		}
		result.RestoredRows["media_tags"] = n
	}

	// Restore safe site basic settings (site.*, theme.*, seo.*, content.*) without touching environment/plugin/mail/secret options.
	if zf, ok := byPath["db/site_options.jsonl"]; ok {
		n, rErr := importSafeSiteOptionsFromZip(ctx, tx, zf, oldMediaIDToNew, rewriteText)
		if rErr != nil {
			return nil, fmt.Errorf("import site settings: %w", rErr)
		}
		result.SettingsImported = n
		result.RestoredRows["site_options"] = n
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit content import transaction: %w", err)
	}
	txCommitted = true
	committed = true

	// Existing media records, local files, and S3/R2 objects are intentionally never deleted
	// during content import so partial backups and same-bucket restores cannot cause data loss.

	// Refresh in-process and cross-instance caches.
	if _, delErr := database.ExecContext(ctx, `DELETE FROM site_options WHERE key_name IN ('sync.content_gen', 'sync.packages_gen', 'sync.external_gen')`); delErr != nil {
		result.Warnings = append(result.Warnings, "Could not reset sync keys after import: "+delErr.Error())
	}
	database.BumpSiteOptionsGen()
	database.BumpContentGen()
	database.BumpTaxonomyGen()

	return result, nil
}

func normalizeMediaRelPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
		return trimmed
	}
	return strings.TrimPrefix(strings.TrimLeft(strings.ReplaceAll(trimmed, `\`, "/"), "/"), "uploads/")
}

func loadExistingMediaIndex(ctx context.Context, database restoreDB) (byID map[string]string, byPath map[string]string, err error) {
	byID = map[string]string{}
	byPath = map[string]string{}
	rows, err := database.QueryContext(ctx, `SELECT id, path FROM media`)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
	for rows.Next() {
		var id, p string
		if scanErr := rows.Scan(&id, &p); scanErr != nil {
			return nil, nil, scanErr
		}
		byID[id] = p
		if norm := normalizeMediaRelPath(p); norm != "" {
			if _, exists := byPath[norm]; !exists {
				byPath[norm] = id
			}
		}
	}
	return byID, byPath, rows.Err()
}

func parseBackupMediaJSONL(zf *zip.File) (byPath map[string]*backupMediaRecord, list []*backupMediaRecord, err error) {
	byPath = map[string]*backupMediaRecord{}
	if zf == nil {
		return byPath, nil, nil
	}
	rc, err := zf.Open()
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		err = errors.Join(err, rc.Close())
	}()

	reader := bufio.NewReaderSize(rc, 64*1024)
	headerLine, err := readLineLimited(reader, MaxJSONLLineBytes)
	if errors.Is(err, io.EOF) && len(headerLine) == 0 {
		return byPath, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var hdr tableHeader
	if err := json.Unmarshal(headerLine, &hdr); err != nil {
		return nil, nil, err
	}

	for {
		line, rErr := readLineLimited(reader, MaxJSONLLineBytes)
		if errors.Is(rErr, io.EOF) && len(line) == 0 {
			break
		}
		if rErr != nil && !errors.Is(rErr, io.EOF) {
			return nil, nil, rErr
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			if errors.Is(rErr, io.EOF) {
				break
			}
			continue
		}
		row, dErr := decodeJSONLRow(line)
		if dErr != nil {
			return nil, nil, dErr
		}
		rec := &backupMediaRecord{
			ID:               columnString(hdr.Columns, row, "id"),
			Path:             columnString(hdr.Columns, row, "path"),
			OriginalFilename: columnString(hdr.Columns, row, "original_filename"),
			MimeType:         columnString(hdr.Columns, row, "mime_type"),
			FileSize:         columnInt64(hdr.Columns, row, "file_size"),
			Width:            columnInt64(hdr.Columns, row, "width"),
			Height:           columnInt64(hdr.Columns, row, "height"),
			AltText:          columnString(hdr.Columns, row, "alt_text"),
			Caption:          columnString(hdr.Columns, row, "caption"),
			Folder:           columnString(hdr.Columns, row, "folder"),
			Thumbnails:       columnString(hdr.Columns, row, "thumbnails"),
			StorageDriver:    columnString(hdr.Columns, row, "storage_driver"),
			StorageKey:       columnString(hdr.Columns, row, "storage_key"),
			CreatedAt:        columnString(hdr.Columns, row, "created_at"),
		}
		list = append(list, rec)
		norm := strings.TrimPrefix(strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(rec.Path), `\`, "/"), "/"), "uploads/")
		if norm != "" {
			byPath[norm] = rec
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
	}
	return byPath, list, nil
}

func findBackupMediaRecord(byPath map[string]*backupMediaRecord, rel string) *backupMediaRecord {
	norm := strings.TrimPrefix(strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(rel), `\`, "/"), "/"), "uploads/")
	if rec, ok := byPath[norm]; ok {
		return rec
	}
	return nil
}

func rewriteRowStringCols(cols []string, row []any, rewriteFn func(string, bool) string, includeSiteURL bool, targetCols ...string) {
	for _, tc := range targetCols {
		for i, c := range cols {
			if strings.EqualFold(c, tc) && i < len(row) {
				if s, ok := row[i].(string); ok && s != "" {
					row[i] = rewriteFn(s, includeSiteURL)
				}
			}
		}
	}
}

func importSafeSiteOptionsFromZip(
	ctx context.Context,
	database restoreDB,
	zf *zip.File,
	oldMediaIDToNew map[string]string,
	rewriteFn func(string, bool) string,
) (inserted int, err error) {
	rc, err := zf.Open()
	if err != nil {
		return 0, err
	}
	defer func() {
		err = errors.Join(err, rc.Close())
	}()

	reader := bufio.NewReaderSize(rc, 64*1024)
	headerLine, err := readLineLimited(reader, MaxJSONLLineBytes)
	if errors.Is(err, io.EOF) && len(headerLine) == 0 {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var hdr tableHeader
	if err := json.Unmarshal(headerLine, &hdr); err != nil {
		return 0, err
	}

	for {
		line, rErr := readLineLimited(reader, MaxJSONLLineBytes)
		if errors.Is(rErr, io.EOF) && len(line) == 0 {
			break
		}
		if rErr != nil && !errors.Is(rErr, io.EOF) {
			return inserted, rErr
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			if errors.Is(rErr, io.EOF) {
				break
			}
			continue
		}

		row, dErr := decodeJSONLRow(line)
		if dErr != nil {
			return inserted, dErr
		}
		keyName := columnString(hdr.Columns, row, "key_name")
		if !isSafeContentImportOptionKey(keyName) {
			if errors.Is(rErr, io.EOF) {
				break
			}
			continue
		}

		val := columnString(hdr.Columns, row, "value")
		groupName := columnString(hdr.Columns, row, "group_name")
		updatedAt := columnString(hdr.Columns, row, "updated_at")
		if updatedAt == "" {
			updatedAt = core.NowUTC()
		}

		if keyName == "site.favicon_media_id" {
			val = remapJSONOptionString(val, func(raw string) string {
				if raw == "" {
					return ""
				}
				if mapped, ok := oldMediaIDToNew[raw]; ok {
					return mapped
				}
				return ""
			})
		} else {
			val = rewriteFn(val, keyName == "site.url" || keyName == "seo.default_og_image" || keyName == "site.favicon_url" || strings.HasPrefix(keyName, "theme.settings."))
		}

		if _, err := database.ExecContext(ctx, `DELETE FROM site_options WHERE key_name = ?`, keyName); err != nil {
			return inserted, err
		}
		if _, err := database.ExecContext(ctx, `INSERT INTO site_options (key_name, value, group_name, updated_at) VALUES (?, ?, ?, ?)`, keyName, val, groupName, updatedAt); err != nil {
			return inserted, err
		}
		inserted++
		if errors.Is(rErr, io.EOF) {
			break
		}
	}
	return inserted, nil
}

func remapJSONOptionString(rawVal string, fn func(string) string) string {
	var unquoted string
	if err := json.Unmarshal([]byte(rawVal), &unquoted); err == nil {
		next := fn(strings.TrimSpace(unquoted))
		if b, err := json.Marshal(next); err == nil {
			return string(b)
		}
		return next
	}
	return fn(strings.TrimSpace(rawVal))
}
