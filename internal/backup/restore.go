package backup

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

// RestoreOptions controls selective component restore behavior.
type RestoreOptions struct {
	// Components selects which components from the archive to restore.
	// Nil means default (all non-secret components present in the archive).
	// A non-nil empty slice is treated as an explicit empty selection and returns an error.
	Components []Component
	// Force allows overwriting data in a non-empty database.
	Force bool
	// DefaultAuthorID replaces missing author_id/uploaded_by references when users are not restored.
	DefaultAuthorID string
	// NewURL optionally rewrites manifest.AppURL occurrences in restored site_options / content.
	NewURL string
	// RewriteURLs enables content URL replacement when NewURL differs from manifest.AppURL.
	RewriteURLs bool
}

// RestoreResult summarizes what was restored and any non-fatal advisories.
type RestoreResult struct {
	Manifest           *Manifest
	RestoredComponents []Component
	RestoredRows       map[string]int
	RestoredFiles      int
	Warnings           []string
}

// Restore verifies zipPath and restores selected components into database and filesystem paths in cfg.
func Restore(ctx context.Context, cfg *core.Config, database *db.DB, zipPath string, opts RestoreOptions) (res *RestoreResult, err error) {
	if cfg == nil || database == nil {
		return nil, errors.New("backup restore requires config and database")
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

	// Ensure destination schema is migrated and compatible.
	if _, err := database.Migrate(); err != nil {
		return nil, fmt.Errorf("migrate destination database: %w", err)
	}
	destSchema := queryLatestSchemaVersion(ctx, database)
	if manifest.SchemaVersion != "" && destSchema != "" && manifest.SchemaVersion > destSchema {
		return nil, fmt.Errorf("backup schema version %s is newer than this TypeDock version (%s); upgrade TypeDock first", manifest.SchemaVersion, destSchema)
	}

	// Resolve effective components to restore (distinguishing nil default from explicit empty).
	selected, err := resolveRestoreComponents(manifest, opts.Components)
	if err != nil {
		return nil, err
	}
	want := map[Component]bool{}
	for _, c := range selected {
		want[c] = true
	}

	// Guard against accidentally clobbering existing data unless --force was requested.
	if !opts.Force {
		if err := ensureSafeNonForcedRestore(ctx, database, want); err != nil {
			return nil, err
		}
	}

	byPath := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		byPath[f.Name] = f
	}

	result := &RestoreResult{
		Manifest:           manifest,
		RestoredComponents: selected,
		RestoredRows:       map[string]int{},
	}

	// Before a forced overwrite on file-backed SQLite, save a consistent pre-restore snapshot.
	if opts.Force && database.Driver == "sqlite" && cfg.DBSQLitePath != "" && cfg.DBSQLitePath != ":memory:" && !strings.HasPrefix(cfg.DBSQLitePath, "file:") {
		snapPath := filepath.Join(cfg.BackupsDir(), fmt.Sprintf("pre-restore-%s.db", time.Now().UTC().Format("20060102-150405")))
		if sErr := db.SnapshotSQLite(database, snapPath); sErr != nil {
			return nil, fmt.Errorf("create pre-restore safety snapshot: %w", sErr)
		}
		result.Warnings = append(result.Warnings, "Saved pre-restore database snapshot to "+snapPath)
	}

	// Load source APP_KEY if secrets are included and selected.
	var sourceAppKey string
	if want[ComponentSecrets] {
		if sf, ok := byPath[SecretsFilename]; ok {
			raw, rErr := readZipFileBytes(sf)
			if rErr != nil {
				return nil, fmt.Errorf("read %s: %w", SecretsFilename, rErr)
			}
			var sp SecretsPayload
			if err := json.Unmarshal(raw, &sp); err != nil {
				return nil, fmt.Errorf("parse %s: %w", SecretsFilename, err)
			}
			sourceAppKey = strings.TrimSpace(sp.SourceAppKey)
		} else {
			result.Warnings = append(result.Warnings, "Backup archive does not contain secrets.json; encrypted secrets could not be re-sealed.")
		}
	}

	// Extract selected filesystem trees BEFORE mutating DB tables, recording overwritten
	// and newly created files in a rollback journal so any subsequent DB or file error
	// restores the previous filesystem state.
	journal := newFileRestoreJournal()
	filesCommitted := false
	defer func() {
		if filesCommitted {
			if cErr := journal.Cleanup(); cErr != nil {
				err = errors.Join(err, cErr)
			}
		} else {
			if rbErr := journal.Rollback(); rbErr != nil {
				err = errors.Join(err, rbErr)
			}
		}
	}()

	fileTargets := []struct {
		comp   Component
		prefix string
		dir    string
	}{
		{ComponentUploads, "uploads/", cfg.UploadsDir()},
		{ComponentThemes, "themes/", cfg.ThemesDir},
		{ComponentPlugins, "plugins/", cfg.PluginsDir},
		{ComponentEmbedsFiles, "embeds/", cfg.EmbedsDir},
		{ComponentLocalesFiles, "locales/", filepath.Join(cfg.DataDir, "locales")},
	}
	for _, ft := range fileTargets {
		if !want[ft.comp] {
			continue
		}
		count, eErr := extractPrefixFromZip(ctx, &zr.Reader, ft.prefix, ft.dir, journal)
		if eErr != nil {
			return nil, fmt.Errorf("restore %s files: %w", ft.comp, eErr)
		}
		result.RestoredFiles += count
	}

	// Wrap all DB mutations in a single transaction so any mid-restore failure leaves
	// the existing database intact instead of empty or half-restored.
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin restore transaction: %w", err)
	}
	txCommitted := false
	defer func() {
		if !txCommitted {
			if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
				err = errors.Join(err, rbErr)
			}
		}
	}()

	// Tables referenced by unselected components must be updated in place (upsert + delete only stale IDs)
	// so ON DELETE CASCADE / ON DELETE SET NULL foreign keys never destroy unselected component data.
	preserveTables := preserveFKTables(want)

	// Clear destination tables belonging to selected components (excluding preserveTables) in reverse FK order.
	if err := clearSelectedTables(ctx, tx, want, preserveTables); err != nil {
		return nil, err
	}

	// Track known user IDs and media IDs for FK-safe remapping on partial restores.
	knownUsers, err := loadExistingIDs(ctx, tx, "users")
	if err != nil {
		return nil, err
	}
	knownMedia, err := loadExistingIDs(ctx, tx, "media")
	if err != nil {
		return nil, err
	}

	oldURL := strings.TrimRight(strings.TrimSpace(manifest.AppURL), "/")
	newURL := strings.TrimRight(strings.TrimSpace(opts.NewURL), "/")
	doRewriteURL := opts.RewriteURLs && oldURL != "" && newURL != "" && oldURL != newURL

	totpResetCount := 0
	extCredSkipped := 0

	// Restore ordered DB tables.
	for _, spec := range orderedTables {
		if !want[spec.Component] {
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
			case "users":
				if id := columnString(cols, row, "id"); id != "" {
					knownUsers[id] = true
				}
				reset := handleUserRowSecrets(cols, row, want[ComponentSecrets], sourceAppKey, cfg.AppKey)
				if reset {
					totpResetCount++
				}
			case "api_keys":
				uid := columnString(cols, row, "user_id")
				if uid != "" && !knownUsers[uid] {
					return nil, false, nil
				}
			case "media":
				if id := columnString(cols, row, "id"); id != "" {
					knownMedia[id] = true
				}
				remapUserColumn(cols, row, "uploaded_by", knownUsers, opts.DefaultAuthorID)
				if doRewriteURL {
					rewriteStringColumns(cols, row, oldURL, newURL, "path")
				}
			case "posts":
				remapUserColumn(cols, row, "author_id", knownUsers, opts.DefaultAuthorID)
				if doRewriteURL {
					rewriteStringColumns(cols, row, oldURL, newURL, "body", "body_markdown", "excerpt")
				}
			case "post_revisions":
				remapUserColumn(cols, row, "author_id", knownUsers, opts.DefaultAuthorID)
				if doRewriteURL {
					rewriteStringColumns(cols, row, oldURL, newURL, "body", "body_markdown")
				}
			case "seo_meta":
				ogID := columnString(cols, row, "og_image_id")
				if ogID != "" && !knownMedia[ogID] {
					setColumnValue(cols, row, "og_image_id", nil)
				}
				if doRewriteURL {
					rewriteStringColumns(cols, row, oldURL, newURL, "canonical_url", "og_image_url")
				}
			case "menu_items":
				if doRewriteURL {
					rewriteStringColumns(cols, row, oldURL, newURL, "url")
				}
			case "external_source_credentials":
				if sourceAppKey == "" {
					extCredSkipped++
					return nil, false, nil
				}
				payload := columnString(cols, row, "payload")
				if payload != "" {
					resealed, sealErr := resealExternalCredentials(payload, sourceAppKey, cfg.AppKey)
					if sealErr != nil {
						extCredSkipped++
						return nil, false, nil
					}
					setColumnValue(cols, row, "payload", resealed)
				}
			}
			return row, true, nil
		}

		var n int
		var rErr error
		if preserveTables[spec.Name] {
			n, rErr = restoreTablePreserveFK(ctx, tx, zf, spec, transform)
		} else {
			n, rErr = restoreTableFromZip(ctx, tx, zf, spec, transform)
		}
		if rErr != nil {
			return nil, fmt.Errorf("restore table %s: %w", spec.Name, rErr)
		}
		if spec.Name == "posts" {
			if rgErr := content.RecomputeReaderGateMetadata(ctx, tx); rgErr != nil {
				return nil, fmt.Errorf("recompute restored post reader_gate metadata: %w", rgErr)
			}
		}
		result.RestoredRows[spec.Name] = n
	}

	// Restore site_options (filtered by settings / mail / secrets).
	if want[ComponentSettings] || want[ComponentMail] || want[ComponentSecrets] {
		if zf, ok := byPath["db/site_options.jsonl"]; ok {
			mailPassCleared := false
			n, rErr := restoreSiteOptionsFromZip(ctx, tx, zf, want, sourceAppKey, cfg.AppKey, oldURL, newURL, doRewriteURL, &mailPassCleared)
			if rErr != nil {
				return nil, fmt.Errorf("restore site_options: %w", rErr)
			}
			result.RestoredRows["site_options"] = n
			if mailPassCleared {
				result.Warnings = append(result.Warnings, "SMTP password could not be restored (missing secret key) and was cleared; please re-enter it in Mail Settings.")
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit restore transaction: %w", err)
	}
	txCommitted = true
	filesCommitted = true

	if totpResetCount > 0 {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Reset 2FA (TOTP) on %d restored user account(s) because Secrets were not restored; users can re-enable 2FA after login.", totpResetCount))
	}
	if extCredSkipped > 0 {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Skipped %d external source credential record(s) because they could not be decrypted with the backup key.", extCredSkipped))
	}

	// Bump in-process DB cache generation counters and reset cross-instance sync keys so caches refresh immediately.
	if _, delErr := database.ExecContext(ctx, `DELETE FROM site_options WHERE key_name IN ('sync.content_gen', 'sync.packages_gen', 'sync.external_gen')`); delErr != nil {
		result.Warnings = append(result.Warnings, "Could not clear cross-instance sync keys after restore: "+delErr.Error())
	}
	database.BumpSiteOptionsGen()
	database.BumpContentGen()
	database.BumpTaxonomyGen()

	return result, nil
}

func preserveFKTables(want map[Component]bool) map[string]bool {
	out := map[string]bool{}
	if want[ComponentUsers] && (!want[ComponentContent] || !want[ComponentMediaMeta]) {
		out["users"] = true
	}
	if want[ComponentMediaMeta] && !want[ComponentContent] {
		out["media"] = true
	}
	if want[ComponentSettings] && !want[ComponentSecrets] {
		out["external_sources"] = true
	}
	return out
}

func resolveRestoreComponents(manifest *Manifest, requested []Component) ([]Component, error) {
	if requested == nil {
		// Default restore: all components in archive except secrets unless explicitly requested.
		var out []Component
		for _, c := range manifest.Components {
			if c != ComponentSecrets {
				out = append(out, c)
			}
		}
		if len(out) == 0 {
			return nil, errors.New("backup archive contains no restorable non-secret components; select components explicitly")
		}
		return out, nil
	}
	if len(requested) == 0 {
		return nil, errors.New("no components selected to restore")
	}
	want := map[Component]bool{}
	for _, c := range requested {
		want[c] = true
	}
	var out []Component
	for _, m := range AllComponents() {
		if want[m.ID] && manifest.HasComponent(m.ID) {
			out = append(out, m.ID)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("none of the requested components exist in this backup archive")
	}
	return out, nil
}

func ensureSafeNonForcedRestore(ctx context.Context, database *db.DB, want map[Component]bool) error {
	checkCount := func(label, query string) error {
		var count int
		if err := database.QueryRowContext(ctx, query).Scan(&count); err != nil {
			return fmt.Errorf("check existing %s before restore: %w", label, err)
		}
		if count > 0 {
			return fmt.Errorf("destination database already contains %s (%d row(s)); re-run with --force to overwrite", label, count)
		}
		return nil
	}

	if want[ComponentContent] {
		for _, tbl := range []string{"posts", "post_revisions", "categories", "tags", "menus", "menu_items", "seo_meta", "slot_placements", "embeds", "reader_scopes"} {
			if err := checkCount(tbl, "SELECT COUNT(*) FROM "+tbl); err != nil {
				return err
			}
		}
		// Migration seeds the single default "en" locale; any additional locale counts as existing data.
		if err := checkCount("custom locales", `SELECT COUNT(*) FROM locales WHERE code <> 'en'`); err != nil {
			return err
		}
	}
	if want[ComponentSettings] {
		for _, tbl := range []string{"external_sources", "plugin_kv", "change_log"} {
			if err := checkCount(tbl, "SELECT COUNT(*) FROM "+tbl); err != nil {
				return err
			}
		}
		// Migration seeds the default "site.language" = "en" and "db.min_compatible_version" options; any other setting counts as existing data.
		if err := checkCount("site_options", `SELECT COUNT(*) FROM site_options WHERE key_name NOT LIKE 'mail.%' AND key_name <> 'db.min_compatible_version' AND NOT (key_name = 'site.language' AND (value = '"en"' OR value = 'en'))`); err != nil {
			return err
		}
	}
	if want[ComponentMediaMeta] {
		for _, tbl := range []string{"media", "media_tags"} {
			if err := checkCount(tbl, "SELECT COUNT(*) FROM "+tbl); err != nil {
				return err
			}
		}
	}
	if want[ComponentUsers] {
		for _, tbl := range []string{"users", "api_keys"} {
			if err := checkCount(tbl, "SELECT COUNT(*) FROM "+tbl); err != nil {
				return err
			}
		}
	}
	if want[ComponentMail] {
		if err := checkCount("mail settings", `SELECT COUNT(*) FROM site_options WHERE key_name LIKE 'mail.%' AND value <> '' AND value <> '""'`); err != nil {
			return err
		}
	}
	if want[ComponentSecrets] {
		if err := checkCount("external_source_credentials", `SELECT COUNT(*) FROM external_source_credentials`); err != nil {
			return err
		}
	}
	return nil
}

type restoreDB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func clearSelectedTables(ctx context.Context, database restoreDB, want map[Component]bool, preserveTables map[string]bool) error {
	// Delete in reverse FK order so child tables clear before parents.
	for i := len(orderedTables) - 1; i >= 0; i-- {
		spec := orderedTables[i]
		if !want[spec.Component] || preserveTables[spec.Name] {
			continue
		}
		// Break self-referencing parent_id links before deleting rows for strict FK engines.
		if spec.SelfRefParent {
			if _, err := database.ExecContext(ctx, "UPDATE "+spec.Name+" SET parent_id = NULL"); err != nil {
				return fmt.Errorf("clear parent links in %s: %w", spec.Name, err)
			}
		}
		if _, err := database.ExecContext(ctx, "DELETE FROM "+spec.Name); err != nil {
			return fmt.Errorf("clear table %s: %w", spec.Name, err)
		}
	}
	return nil
}

func loadExistingIDs(ctx context.Context, database restoreDB, table string) (ids map[string]bool, err error) {
	ids = map[string]bool{}
	rows, err := database.QueryContext(ctx, "SELECT id FROM "+table)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

func getDestTableColumns(ctx context.Context, database restoreDB, table string) (cols map[string]bool, err error) {
	rows, err := database.QueryContext(ctx, "SELECT * FROM "+table+" WHERE 1 = 0")
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	cols = make(map[string]bool, len(names))
	for _, n := range names {
		cols[strings.ToLower(n)] = true
	}
	return cols, nil
}

// restoreTablePreserveFK upserts rows in place by primary key `id` and deletes only stale IDs
// absent from the backup, so matching rows never fire ON DELETE CASCADE / ON DELETE SET NULL
// against unselected components.
func restoreTablePreserveFK(
	ctx context.Context,
	database restoreDB,
	zf *zip.File,
	spec tableSpec,
	transform func(cols []string, row []any) ([]any, bool, error),
) (restored int, err error) {
	destCols, err := getDestTableColumns(ctx, database, spec.Name)
	if err != nil {
		return 0, err
	}
	existingIDs, err := loadExistingIDs(ctx, database, spec.Name)
	if err != nil {
		return 0, err
	}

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
		return 0, fmt.Errorf("parse header: %w", err)
	}
	if len(hdr.Columns) == 0 {
		return 0, nil
	}

	activeIdx := make([]int, 0, len(hdr.Columns))
	activeCols := make([]string, 0, len(hdr.Columns))
	idPos := -1
	for i, c := range hdr.Columns {
		lc := strings.ToLower(c)
		if !destCols[lc] {
			continue
		}
		if lc == "id" {
			idPos = len(activeCols)
		}
		activeIdx = append(activeIdx, i)
		activeCols = append(activeCols, c)
	}
	if len(activeCols) == 0 || idPos < 0 {
		return 0, nil
	}

	type parsedRow struct {
		id   string
		args []any
	}
	var pending []parsedRow
	restoredIDs := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		line, rErr := readLineLimited(reader, MaxJSONLLineBytes)
		if errors.Is(rErr, io.EOF) && len(line) == 0 {
			break
		}
		if rErr != nil && !errors.Is(rErr, io.EOF) {
			return 0, rErr
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			if errors.Is(rErr, io.EOF) {
				break
			}
			continue
		}
		rawRow, dErr := decodeJSONLRow(line)
		if dErr != nil {
			return 0, dErr
		}
		if len(rawRow) != len(hdr.Columns) {
			return 0, fmt.Errorf("row column count mismatch in %s: got %d, want %d", spec.Name, len(rawRow), len(hdr.Columns))
		}
		if transform != nil {
			var keep bool
			var tErr error
			rawRow, keep, tErr = transform(hdr.Columns, rawRow)
			if tErr != nil {
				return 0, tErr
			}
			if !keep {
				if errors.Is(rErr, io.EOF) {
					break
				}
				continue
			}
		}
		args := make([]any, len(activeIdx))
		for outPos, srcIdx := range activeIdx {
			args[outPos] = rawRow[srcIdx]
		}
		rowID, _ := args[idPos].(string)
		if rowID != "" {
			restoredIDs[rowID] = true
		}
		pending = append(pending, parsedRow{id: rowID, args: args})
		if errors.Is(rErr, io.EOF) {
			break
		}
	}

	// Remove stale rows absent from the backup first so unique indexes (email, slug) do not collide.
	for oldID := range existingIDs {
		if restoredIDs[oldID] {
			continue
		}
		if _, err := database.ExecContext(ctx, "DELETE FROM "+spec.Name+" WHERE id = ?", oldID); err != nil {
			return restored, fmt.Errorf("delete stale row %s in %s: %w", oldID, spec.Name, err)
		}
	}

	placeholders := strings.TrimRight(strings.Repeat("?,", len(activeCols)), ",")
	insertSQL := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", spec.Name, strings.Join(activeCols, ", "), placeholders)

	var setClauses []string
	var updateArgIdx []int
	for i, col := range activeCols {
		if i == idPos {
			continue
		}
		setClauses = append(setClauses, col+" = ?")
		updateArgIdx = append(updateArgIdx, i)
	}
	updateSQL := fmt.Sprintf("UPDATE %s SET %s WHERE id = ?", spec.Name, strings.Join(setClauses, ", "))

	for _, pr := range pending {
		if err := ctx.Err(); err != nil {
			return restored, err
		}
		if pr.id != "" && existingIDs[pr.id] {
			if len(setClauses) > 0 {
				uArgs := make([]any, 0, len(updateArgIdx)+1)
				for _, idx := range updateArgIdx {
					uArgs = append(uArgs, pr.args[idx])
				}
				uArgs = append(uArgs, pr.id)
				if _, err := database.ExecContext(ctx, updateSQL, uArgs...); err != nil {
					return restored, err
				}
			}
		} else {
			if _, err := database.ExecContext(ctx, insertSQL, pr.args...); err != nil {
				return restored, err
			}
		}
		restored++
	}
	return restored, nil
}

func restoreTableFromZip(
	ctx context.Context,
	database restoreDB,
	zf *zip.File,
	spec tableSpec,
	transform func(cols []string, row []any) ([]any, bool, error),
) (inserted int, err error) {
	destCols, err := getDestTableColumns(ctx, database, spec.Name)
	if err != nil {
		return 0, err
	}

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
		return 0, fmt.Errorf("parse header: %w", err)
	}
	if len(hdr.Columns) == 0 {
		return 0, nil
	}

	// Keep only columns that exist in destination schema (forward/backward migration safety).
	activeIdx := make([]int, 0, len(hdr.Columns))
	activeCols := make([]string, 0, len(hdr.Columns))
	idColIdx := -1
	parentColIdx := -1
	for i, c := range hdr.Columns {
		lc := strings.ToLower(c)
		if !destCols[lc] {
			continue
		}
		if lc == "id" {
			idColIdx = len(activeCols)
		}
		if lc == "parent_id" {
			parentColIdx = len(activeCols)
		}
		activeIdx = append(activeIdx, i)
		activeCols = append(activeCols, c)
	}
	if len(activeCols) == 0 {
		return 0, nil
	}

	placeholders := strings.TrimRight(strings.Repeat("?,", len(activeCols)), ",")
	insertSQL := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", spec.Name, strings.Join(activeCols, ", "), placeholders)

	type deferredParent struct {
		id       string
		parentID string
	}
	var deferredParents []deferredParent
	insertedIDs := map[string]bool{}

	for {
		if err := ctx.Err(); err != nil {
			return inserted, err
		}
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

		rawRow, dErr := decodeJSONLRow(line)
		if dErr != nil {
			return inserted, dErr
		}
		if len(rawRow) != len(hdr.Columns) {
			return inserted, fmt.Errorf("row column count mismatch in %s: got %d, want %d", spec.Name, len(rawRow), len(hdr.Columns))
		}

		if transform != nil {
			var keep bool
			var tErr error
			rawRow, keep, tErr = transform(hdr.Columns, rawRow)
			if tErr != nil {
				return inserted, tErr
			}
			if !keep {
				if errors.Is(rErr, io.EOF) {
					break
				}
				continue
			}
		}

		args := make([]any, len(activeIdx))
		for outPos, srcIdx := range activeIdx {
			args[outPos] = rawRow[srcIdx]
		}

		// Two-pass self-referencing parent_id: defer parent_id if parent hasn't been inserted yet.
		if spec.SelfRefParent && idColIdx >= 0 && parentColIdx >= 0 {
			rowID, _ := args[idColIdx].(string)
			if pID, ok := args[parentColIdx].(string); ok && pID != "" && !insertedIDs[pID] {
				deferredParents = append(deferredParents, deferredParent{id: rowID, parentID: pID})
				args[parentColIdx] = nil
			}
			if rowID != "" {
				insertedIDs[rowID] = true
			}
		}

		if _, err := database.ExecContext(ctx, insertSQL, args...); err != nil {
			return inserted, err
		}
		inserted++
		if errors.Is(rErr, io.EOF) {
			break
		}
	}

	// Second pass: restore deferred self-referencing parent_id links.
	if spec.SelfRefParent && len(deferredParents) > 0 {
		updateSQL := fmt.Sprintf("UPDATE %s SET parent_id = ? WHERE id = ?", spec.Name)
		for _, dp := range deferredParents {
			if !insertedIDs[dp.parentID] {
				continue
			}
			if _, err := database.ExecContext(ctx, updateSQL, dp.parentID, dp.id); err != nil {
				return inserted, fmt.Errorf("restore parent_id in %s: %w", spec.Name, err)
			}
		}
	}

	return inserted, nil
}

func restoreSiteOptionsFromZip(
	ctx context.Context,
	database restoreDB,
	zf *zip.File,
	want map[Component]bool,
	sourceAppKey string,
	destAppKey string,
	oldURL string,
	newURL string,
	doRewriteURL bool,
	mailPassCleared *bool,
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
		val := columnString(hdr.Columns, row, "value")
		groupName := columnString(hdr.Columns, row, "group_name")
		updatedAt := columnString(hdr.Columns, row, "updated_at")
		if updatedAt == "" {
			updatedAt = core.NowUTC()
		}

		isSecret := IsSecretOptionKey(keyName)
		isMail := IsMailOptionKey(keyName)

		if isSecret {
			if !want[ComponentSecrets] {
				if keyName == "mail.smtp_password_enc" && want[ComponentMail] {
					*mailPassCleared = true
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
				continue
			}
			if keyName == "mail.smtp_password_enc" && val != "" {
				var unquoted string
				isJSONQuoted := json.Unmarshal([]byte(val), &unquoted) == nil
				rawPayload := val
				if isJSONQuoted {
					rawPayload = unquoted
				}
				if rawPayload != "" {
					resealed, sealErr := resealMailSecret(rawPayload, sourceAppKey, destAppKey)
					if sealErr != nil {
						*mailPassCleared = true
						val = `""`
					} else if isJSONQuoted {
						if b, mErr := json.Marshal(resealed); mErr == nil {
							val = string(b)
						} else {
							val = resealed
						}
					} else {
						val = resealed
					}
				}
			}
		} else if isMail {
			if !want[ComponentMail] {
				if errors.Is(rErr, io.EOF) {
					break
				}
				continue
			}
		} else if !want[ComponentSettings] {
			if errors.Is(rErr, io.EOF) {
				break
			}
			continue
		}

		if doRewriteURL && (keyName == "site.url" || keyName == "site_url" || keyName == "app_url" || strings.Contains(val, oldURL)) {
			val = strings.ReplaceAll(val, oldURL, newURL)
		}

		// Portable upsert across SQLite, MySQL, PostgreSQL, and libSQL.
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

func handleUserRowSecrets(cols []string, row []any, includeSecrets bool, sourceAppKey, destAppKey string) (totpReset bool) {
	sec := columnString(cols, row, "two_factor_secret")
	enabled := columnInt64(cols, row, "two_factor_enabled")
	if sec == "" && enabled == 0 {
		return false
	}
	if !includeSecrets || sourceAppKey == "" {
		scrubUserTOTP(cols, row)
		return true
	}
	resealed, err := resealTOTPSecret(sec, sourceAppKey, destAppKey)
	if err != nil {
		scrubUserTOTP(cols, row)
		return true
	}
	setColumnValue(cols, row, "two_factor_secret", resealed)
	return false
}

func remapUserColumn(cols []string, row []any, colName string, knownUsers map[string]bool, defaultAuthorID string) {
	cur := columnString(cols, row, colName)
	if cur != "" && knownUsers[cur] {
		return
	}
	if defaultAuthorID != "" && knownUsers[defaultAuthorID] {
		setColumnValue(cols, row, colName, defaultAuthorID)
		return
	}
	setColumnValue(cols, row, colName, nil)
}

func rewriteStringColumns(cols []string, row []any, oldURL, newURL string, targetCols ...string) {
	for _, tc := range targetCols {
		for i, c := range cols {
			if strings.EqualFold(c, tc) && i < len(row) {
				if s, ok := row[i].(string); ok && strings.Contains(s, oldURL) {
					row[i] = strings.ReplaceAll(s, oldURL, newURL)
				}
			}
		}
	}
}

func setColumnValue(cols []string, row []any, name string, val any) {
	for i, c := range cols {
		if strings.EqualFold(c, name) && i < len(row) {
			row[i] = val
		}
	}
}

func columnInt64(cols []string, row []any, name string) int64 {
	for i, c := range cols {
		if strings.EqualFold(c, name) && i < len(row) {
			switch v := row[i].(type) {
			case int64:
				return v
			case float64:
				return int64(v)
			case bool:
				if v {
					return 1
				}
			}
		}
	}
	return 0
}

func decodeJSONLRow(line []byte) ([]any, error) {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var raw []any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	out := make([]any, len(raw))
	for i, v := range raw {
		switch x := v.(type) {
		case nil:
			out[i] = nil
		case json.Number:
			if iv, err := x.Int64(); err == nil {
				out[i] = iv
			} else if fv, err := x.Float64(); err == nil {
				out[i] = fv
			} else {
				out[i] = x.String()
			}
		case map[string]any:
			if b64, ok := x["$b64"].(string); ok {
				decoded, err := base64.StdEncoding.DecodeString(b64)
				if err != nil {
					return nil, fmt.Errorf("decode base64 column value: %w", err)
				}
				out[i] = decoded
			} else {
				rawJSON, err := json.Marshal(x)
				if err != nil {
					return nil, err
				}
				out[i] = string(rawJSON)
			}
		default:
			out[i] = x
		}
	}
	return out, nil
}

func readLineLimited(r *bufio.Reader, maxBytes int64) ([]byte, error) {
	var buf bytes.Buffer
	for {
		chunk, isPrefix, err := r.ReadLine()
		if len(chunk) > 0 {
			if int64(buf.Len()+len(chunk)) > maxBytes {
				return nil, fmt.Errorf("JSONL line exceeds maximum size (%d bytes)", maxBytes)
			}
			buf.Write(chunk)
		}
		if err != nil {
			return buf.Bytes(), err
		}
		if !isPrefix {
			return buf.Bytes(), nil
		}
	}
}

func readZipFileBytes(zf *zip.File) (data []byte, err error) {
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, rc.Close())
	}()
	return io.ReadAll(io.LimitReader(rc, MaxSingleFileBytes))
}

type fileRestoreEntry struct {
	targetPath string
	backupPath string
	mode       os.FileMode
}

type fileRestoreJournal struct {
	backupDir string
	entries   []fileRestoreEntry
	seen      map[string]bool
}

func newFileRestoreJournal() *fileRestoreJournal {
	return &fileRestoreJournal{seen: make(map[string]bool)}
}

func (j *fileRestoreJournal) recordBeforeWrite(targetPath string) error {
	if j == nil || j.seen[targetPath] {
		return nil
	}
	info, err := os.Stat(targetPath)
	if err != nil {
		if os.IsNotExist(err) {
			j.seen[targetPath] = true
			j.entries = append(j.entries, fileRestoreEntry{targetPath: targetPath})
			return nil
		}
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("restore target %q is a directory", targetPath)
	}
	if j.backupDir == "" {
		dir, err := os.MkdirTemp("", "td-restore-rollback-*")
		if err != nil {
			return err
		}
		j.backupDir = dir
	}
	bakFile, err := os.CreateTemp(j.backupDir, "bak-*")
	if err != nil {
		return err
	}
	bakPath := bakFile.Name()
	src, err := os.Open(targetPath)
	if err != nil {
		return errors.Join(err, bakFile.Close())
	}
	_, copyErr := io.Copy(bakFile, src)
	closeErr := errors.Join(src.Close(), bakFile.Close())
	if err := errors.Join(copyErr, closeErr); err != nil {
		if rmErr := os.Remove(bakPath); rmErr != nil && !os.IsNotExist(rmErr) {
			return errors.Join(err, rmErr)
		}
		return err
	}
	j.seen[targetPath] = true
	j.entries = append(j.entries, fileRestoreEntry{
		targetPath: targetPath,
		backupPath: bakPath,
		mode:       info.Mode().Perm(),
	})
	return nil
}

func (j *fileRestoreJournal) Rollback() error {
	if j == nil {
		return nil
	}
	var errs error
	for i := len(j.entries) - 1; i >= 0; i-- {
		e := j.entries[i]
		if e.backupPath == "" {
			if rmErr := os.Remove(e.targetPath); rmErr != nil && !os.IsNotExist(rmErr) {
				errs = errors.Join(errs, rmErr)
			}
			continue
		}
		if err := copyFileAtomic(e.backupPath, e.targetPath, e.mode); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	if errs != nil {
		if j.backupDir != "" {
			return fmt.Errorf("rollback failed (backup files preserved in %s): %w", j.backupDir, errs)
		}
		return errs
	}
	return j.Cleanup()
}

func (j *fileRestoreJournal) Cleanup() error {
	if j == nil || j.backupDir == "" {
		return nil
	}
	dir := j.backupDir
	j.backupDir = ""
	return os.RemoveAll(dir)
}

func copyFileAtomic(srcPath, dstPath string, mode os.FileMode) (err error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, src.Close())
	}()
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".td-rollback-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			if rmErr := os.Remove(tmpPath); rmErr != nil && !os.IsNotExist(rmErr) {
				err = errors.Join(err, rmErr)
			}
		}
	}()
	if _, err := io.Copy(tmp, src); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if mode == 0 {
		mode = 0o644
	}
	if err := tmp.Chmod(mode); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	committed = true
	return nil
}

func extractPrefixFromZip(ctx context.Context, zr *zip.Reader, prefix, destDir string, journal *fileRestoreJournal) (int, error) {
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, f := range zr.File {
		if !strings.HasPrefix(f.Name, prefix) || f.FileInfo().IsDir() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return count, err
		}
		rel := strings.TrimPrefix(f.Name, prefix)
		if err := validateZipEntryPath(rel); err != nil {
			return count, err
		}
		target := filepath.Join(absDest, filepath.FromSlash(rel))
		if !strings.HasPrefix(target, absDest+string(filepath.Separator)) {
			return count, fmt.Errorf("archive entry %q escapes destination directory", f.Name)
		}
		if err := extractSingleZipFile(f, target, journal); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

func extractSingleZipFile(zf *zip.File, targetPath string, journal *fileRestoreJournal) (err error) {
	if err := journal.recordBeforeWrite(targetPath); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}
	rc, err := zf.Open()
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, rc.Close())
	}()

	tmp, err := os.CreateTemp(filepath.Dir(targetPath), ".td-restore-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			if rmErr := os.Remove(tmpPath); rmErr != nil && !os.IsNotExist(rmErr) {
				err = errors.Join(err, rmErr)
			}
		}
	}()
	if _, err := io.Copy(tmp, io.LimitReader(rc, MaxSingleFileBytes)); err != nil {
		closeErr := tmp.Close()
		return errors.Join(err, closeErr)
	}
	if err := tmp.Chmod(0o644); err != nil {
		closeErr := tmp.Close()
		return errors.Join(err, closeErr)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	committed = true
	return nil
}
