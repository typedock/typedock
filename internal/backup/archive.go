package backup

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
)

const (
	// maxArchiveUncompressedBytes guards against Zip Bombs during verification and restore (2 GiB).
	maxArchiveUncompressedBytes int64 = 2 << 30
	// maxArchiveFileCount guards against file-count exhaustion bombs.
	maxArchiveFileCount = 100000
	// maxSingleFileBytes caps any single extracted file at 512 MiB.
	maxSingleFileBytes int64 = 512 << 20
)

// CreateOptions configures a portable backup archive run.
type CreateOptions struct {
	Components     []Component
	Note           string
	OutputPath     string // optional explicit output path; defaults to <BackupsDir>/typedock-backup-...zip
	ExcludeBundled bool   // when true, skip built-in themes/plugins/embeds
}

// CreateResult summarizes a newly created backup archive.
type CreateResult struct {
	ID        string
	Filename  string
	Path      string
	SizeBytes int64
	Manifest  *Manifest
}

type tableHeader struct {
	Columns []string `json:"columns"`
}

// Create generates a portable backup ZIP containing manifest.json, JSONL DB dumps,
// selected filesystem directories, and optional secrets.json.
func Create(ctx context.Context, cfg *core.Config, database *db.DB, opts CreateOptions) (res *CreateResult, err error) {
	if cfg == nil || database == nil {
		return nil, errors.New("backup create requires config and database")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	components := NormalizeComponents(opts.Components)
	id := core.NewID()
	stamp := time.Now().UTC().Format("20060102-150405")
	filename := fmt.Sprintf("typedock-backup-%s-%s.zip", stamp, id[:8])

	outPath := strings.TrimSpace(opts.OutputPath)
	if outPath == "" {
		if err := os.MkdirAll(cfg.BackupsDir(), 0o700); err != nil {
			return nil, fmt.Errorf("create backups dir: %w", err)
		}
		outPath = filepath.Join(cfg.BackupsDir(), filename)
	} else {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
			return nil, fmt.Errorf("create output parent dir: %w", err)
		}
		filename = filepath.Base(outPath)
	}

	// For file-backed SQLite, take a consistent snapshot via VACUUM INTO so we never hold
	// read locks against the live database while streaming JSONL.
	readDB, cleanupSnap, err := openConsistentReadDB(cfg, database)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, cleanupSnap())
	}()

	tmpPath := outPath + ".tmp-" + id[:8]
	zf, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create temp backup archive: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rmErr := os.Remove(tmpPath); rmErr != nil && !os.IsNotExist(rmErr) {
				err = errors.Join(err, rmErr)
			}
		}
	}()

	zw := zip.NewWriter(zf)
	manifest := &Manifest{
		FormatVersion:   FormatVersion,
		TypeDockVersion: core.Version,
		SchemaVersion:   queryLatestSchemaVersion(ctx, readDB),
		SourceDBDriver:  database.Driver,
		AppURL:          cfg.AppURL,
		AppBasePath:     cfg.AppBasePath,
		CreatedAt:       core.NowUTC(),
		Note:            strings.TrimSpace(opts.Note),
		Components:      components,
		IncludesSecrets: HasComponent(components, ComponentSecrets),
		TableCounts:     map[string]int{},
		Files:           []FileEntry{},
	}

	want := map[Component]bool{}
	for _, c := range components {
		want[c] = true
	}

	// 1. Dump standard ordered tables belonging to selected components.
	for _, spec := range orderedTables {
		if !want[spec.Component] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, closeArchiveOnErr(zw, zf, err)
		}
		count, entry, dumpErr := dumpTableToZip(ctx, readDB, zw, spec.Name, func(cols []string, row []any) ([]any, bool) {
			if spec.Name == "users" && !want[ComponentSecrets] {
				scrubUserTOTP(cols, row)
			}
			return row, true
		})
		if dumpErr != nil {
			return nil, closeArchiveOnErr(zw, zf, fmt.Errorf("dump table %s: %w", spec.Name, dumpErr))
		}
		manifest.TableCounts[spec.Name] = count
		manifest.Files = append(manifest.Files, entry)
	}

	// 2. Dump site_options filtered by selected components (settings / mail / secrets).
	if want[ComponentSettings] || want[ComponentMail] || want[ComponentSecrets] {
		count, entry, dumpErr := dumpTableToZip(ctx, readDB, zw, "site_options", func(cols []string, row []any) ([]any, bool) {
			keyName := columnString(cols, row, "key_name")
			if IsSecretOptionKey(keyName) {
				return row, want[ComponentSecrets]
			}
			if IsMailOptionKey(keyName) {
				return row, want[ComponentMail]
			}
			return row, want[ComponentSettings]
		})
		if dumpErr != nil {
			return nil, closeArchiveOnErr(zw, zf, fmt.Errorf("dump table site_options: %w", dumpErr))
		}
		manifest.TableCounts["site_options"] = count
		manifest.Files = append(manifest.Files, entry)
	}

	// 3. Optional secrets payload (APP_KEY for re-sealing encrypted DB fields on restore).
	if want[ComponentSecrets] {
		rawSecrets, mErr := json.MarshalIndent(SecretsPayload{SourceAppKey: cfg.AppKey}, "", "  ")
		if mErr != nil {
			return nil, closeArchiveOnErr(zw, zf, mErr)
		}
		rawSecrets = append(rawSecrets, '\n')
		entry, wErr := writeBytesToZip(zw, SecretsFilename, rawSecrets)
		if wErr != nil {
			return nil, closeArchiveOnErr(zw, zf, wErr)
		}
		manifest.Files = append(manifest.Files, entry)
	}

	// 4. Add selected filesystem directories.
	if want[ComponentUploads] {
		if fErr := addDirToZip(ctx, zw, cfg.UploadsDir(), "uploads", nil, &manifest.Files); fErr != nil {
			return nil, closeArchiveOnErr(zw, zf, fmt.Errorf("archive uploads: %w", fErr))
		}
	}
	if want[ComponentThemes] {
		var skip map[string]bool
		if opts.ExcludeBundled {
			skip = bundledThemes
		}
		if fErr := addDirToZip(ctx, zw, cfg.ThemesDir, "themes", skip, &manifest.Files); fErr != nil {
			return nil, closeArchiveOnErr(zw, zf, fmt.Errorf("archive themes: %w", fErr))
		}
	}
	if want[ComponentPlugins] {
		var skip map[string]bool
		if opts.ExcludeBundled {
			skip = bundledPlugins
		}
		if fErr := addDirToZip(ctx, zw, cfg.PluginsDir, "plugins", skip, &manifest.Files); fErr != nil {
			return nil, closeArchiveOnErr(zw, zf, fmt.Errorf("archive plugins: %w", fErr))
		}
	}
	if want[ComponentEmbedsFiles] {
		var skip map[string]bool
		if opts.ExcludeBundled {
			skip = bundledEmbeds
		}
		if fErr := addDirToZip(ctx, zw, cfg.EmbedsDir, "embeds", skip, &manifest.Files); fErr != nil {
			return nil, closeArchiveOnErr(zw, zf, fmt.Errorf("archive embeds: %w", fErr))
		}
	}
	if want[ComponentLocalesFiles] {
		localesDir := filepath.Join(cfg.DataDir, "locales")
		if fErr := addDirToZip(ctx, zw, localesDir, "locales", nil, &manifest.Files); fErr != nil {
			return nil, closeArchiveOnErr(zw, zf, fmt.Errorf("archive locales: %w", fErr))
		}
	}

	// 5. Write manifest.json as final entry so it includes every file's SHA-256.
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, closeArchiveOnErr(zw, zf, err)
	}
	manifestBytes = append(manifestBytes, '\n')
	if _, err := writeBytesToZip(zw, ManifestFilename, manifestBytes); err != nil {
		return nil, closeArchiveOnErr(zw, zf, err)
	}

	if err := zw.Close(); err != nil {
		closeErr := zf.Close()
		return nil, errors.Join(err, closeErr)
	}
	if err := zf.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return nil, fmt.Errorf("finalize backup archive: %w", err)
	}
	committed = true

	fi, err := os.Stat(outPath)
	if err != nil {
		return nil, err
	}

	return &CreateResult{
		ID:        id,
		Filename:  filename,
		Path:      outPath,
		SizeBytes: fi.Size(),
		Manifest:  manifest,
	}, nil
}

func closeArchiveOnErr(zw *zip.Writer, zf *os.File, cause error) error {
	return errors.Join(cause, zw.Close(), zf.Close())
}

func openConsistentReadDB(cfg *core.Config, liveDB *db.DB) (*db.DB, func() error, error) {
	noop := func() error { return nil }
	if liveDB.Driver != "sqlite" {
		return liveDB, noop, nil
	}
	sqlitePath := strings.TrimSpace(cfg.DBSQLitePath)
	if sqlitePath == "" || sqlitePath == ":memory:" || strings.HasPrefix(sqlitePath, "file:") {
		return liveDB, noop, nil
	}

	snapDir := cfg.BackupsDir()
	if err := os.MkdirAll(snapDir, 0o700); err != nil {
		return liveDB, noop, nil
	}
	snapPath := filepath.Join(snapDir, ".snap-"+core.NewID()+".db")
	escapedSnap := strings.ReplaceAll(snapPath, "'", "''")
	if _, err := liveDB.Exec(fmt.Sprintf("VACUUM INTO '%s'", escapedSnap)); err != nil {
		// Fall back cleanly if VACUUM INTO fails (e.g. read-only or restricted env).
		return liveDB, noop, nil
	}
	snapCfg := *cfg
	snapCfg.DBDriver = "sqlite"
	snapCfg.DBSQLitePath = snapPath
	snapDB, err := db.Open(&snapCfg)
	if err != nil {
		rmErr := os.Remove(snapPath)
		if rmErr != nil && !os.IsNotExist(rmErr) {
			return liveDB, noop, nil
		}
		return liveDB, noop, nil
	}
	cleanup := func() error {
		closeErr := snapDB.Close()
		rmErr := os.Remove(snapPath)
		if os.IsNotExist(rmErr) {
			rmErr = nil
		}
		return errors.Join(closeErr, rmErr)
	}
	return snapDB, cleanup, nil
}

func queryLatestSchemaVersion(ctx context.Context, database *db.DB) string {
	var ver string
	err := database.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), '') FROM migrations`).Scan(&ver)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(ver)
}

func dumpTableToZip(
	ctx context.Context,
	database *db.DB,
	zw *zip.Writer,
	table string,
	filter func(cols []string, row []any) ([]any, bool),
) (count int, entry FileEntry, err error) {
	rows, err := database.QueryContext(ctx, "SELECT * FROM "+table)
	if err != nil {
		return 0, FileEntry{}, err
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	cols, err := rows.Columns()
	if err != nil {
		return 0, FileEntry{}, err
	}
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return 0, FileEntry{}, err
	}
	isBlob := make([]bool, len(colTypes))
	for i, ct := range colTypes {
		dt := strings.ToUpper(ct.DatabaseTypeName())
		if strings.Contains(dt, "BLOB") || strings.Contains(dt, "BYTEA") || strings.Contains(dt, "BINARY") {
			isBlob[i] = true
		}
	}

	zipPath := "db/" + table + ".jsonl"
	w, err := zw.Create(zipPath)
	if err != nil {
		return 0, FileEntry{}, err
	}
	hw := newHashCountingWriter(w)
	bw := bufio.NewWriterSize(hw, 64*1024)

	headerBytes, err := json.Marshal(tableHeader{Columns: cols})
	if err != nil {
		return 0, FileEntry{}, err
	}
	if _, err := bw.Write(headerBytes); err != nil {
		return 0, FileEntry{}, err
	}
	if err := bw.WriteByte('\n'); err != nil {
		return 0, FileEntry{}, err
	}

	rawVals := make([]any, len(cols))
	scanDest := make([]any, len(cols))
	for i := range rawVals {
		scanDest[i] = &rawVals[i]
	}

	for rows.Next() {
		if err := rows.Scan(scanDest...); err != nil {
			return 0, FileEntry{}, err
		}
		encoded := make([]any, len(cols))
		for i, v := range rawVals {
			encoded[i] = encodeSQLValue(v, isBlob[i])
		}
		if filter != nil {
			var keep bool
			encoded, keep = filter(cols, encoded)
			if !keep {
				continue
			}
		}
		line, err := json.Marshal(encoded)
		if err != nil {
			return 0, FileEntry{}, err
		}
		if _, err := bw.Write(line); err != nil {
			return 0, FileEntry{}, err
		}
		if err := bw.WriteByte('\n'); err != nil {
			return 0, FileEntry{}, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, FileEntry{}, err
	}
	if err := bw.Flush(); err != nil {
		return 0, FileEntry{}, err
	}

	return count, FileEntry{
		Path:   zipPath,
		Size:   hw.size,
		SHA256: hw.HexSum(),
	}, nil
}

func encodeSQLValue(v any, blobHint bool) any {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case []byte:
		if !blobHint && utf8.Valid(x) {
			return string(x)
		}
		return map[string]string{"$b64": base64.StdEncoding.EncodeToString(x)}
	case time.Time:
		return x.UTC().Format("2006-01-02 15:04:05")
	case bool:
		return x
	case int64:
		return x
	case float64:
		return x
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

func columnString(cols []string, row []any, name string) string {
	for i, c := range cols {
		if strings.EqualFold(c, name) && i < len(row) {
			if s, ok := row[i].(string); ok {
				return s
			}
		}
	}
	return ""
}

func scrubUserTOTP(cols []string, row []any) {
	for i, c := range cols {
		switch strings.ToLower(c) {
		case "two_factor_secret":
			row[i] = nil
		case "two_factor_enabled":
			row[i] = int64(0)
		}
	}
}

func addDirToZip(
	ctx context.Context,
	zw *zip.Writer,
	srcDir string,
	zipPrefix string,
	skipTopDirs map[string]bool,
	entries *[]FileEntry,
) error {
	st, err := os.Stat(srcDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !st.IsDir() {
		return nil
	}

	return filepath.WalkDir(srcDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil || rel == "." {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		topSeg := strings.SplitN(slashRel, "/", 2)[0]
		if len(skipTopDirs) > 0 && skipTopDirs[topSeg] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Never follow symlinks to avoid archiving arbitrary files outside srcDir.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		// Skip dotfiles like .DS_Store / .gitkeep / temp files.
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		entry, err := writeFileToZip(zw, path, zipPrefix+"/"+slashRel)
		if err != nil {
			return err
		}
		*entries = append(*entries, entry)
		return nil
	})
}

func writeFileToZip(zw *zip.Writer, srcPath, zipPath string) (entry FileEntry, err error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return FileEntry{}, err
	}
	defer func() {
		err = errors.Join(err, in.Close())
	}()
	w, err := zw.Create(zipPath)
	if err != nil {
		return FileEntry{}, err
	}
	hw := newHashCountingWriter(w)
	if _, err := io.Copy(hw, in); err != nil {
		return FileEntry{}, err
	}
	return FileEntry{
		Path:   zipPath,
		Size:   hw.size,
		SHA256: hw.HexSum(),
	}, nil
}

func writeBytesToZip(zw *zip.Writer, zipPath string, data []byte) (FileEntry, error) {
	w, err := zw.Create(zipPath)
	if err != nil {
		return FileEntry{}, err
	}
	hw := newHashCountingWriter(w)
	if _, err := hw.Write(data); err != nil {
		return FileEntry{}, err
	}
	return FileEntry{
		Path:   zipPath,
		Size:   hw.size,
		SHA256: hw.HexSum(),
	}, nil
}

type hashCountingWriter struct {
	w    io.Writer
	h    io.Writer
	sum  func() []byte
	size int64
}

func newHashCountingWriter(w io.Writer) *hashCountingWriter {
	h := sha256.New()
	return &hashCountingWriter{
		w:   w,
		h:   h,
		sum: func() []byte { return h.Sum(nil) },
	}
}

func (hw *hashCountingWriter) Write(p []byte) (int, error) {
	n, err := hw.w.Write(p)
	if n > 0 {
		if _, hErr := hw.h.Write(p[:n]); hErr != nil && err == nil {
			err = hErr
		}
		hw.size += int64(n)
	}
	return n, err
}

func (hw *hashCountingWriter) HexSum() string {
	return hex.EncodeToString(hw.sum())
}

// InspectArchive reads and validates only manifest.json from a backup ZIP (fast preview).
func InspectArchive(zipPath string) (m *Manifest, err error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("open backup archive: %w", err)
	}
	defer func() {
		err = errors.Join(err, zr.Close())
	}()
	return readManifestFromZip(&zr.Reader)
}

func readManifestFromZip(zr *zip.Reader) (m *Manifest, err error) {
	for _, f := range zr.File {
		if f.Name != ManifestFilename {
			continue
		}
		if f.UncompressedSize64 > 16<<20 {
			return nil, errors.New("backup manifest exceeds maximum allowed size")
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("open manifest: %w", err)
		}
		raw, readErr := io.ReadAll(io.LimitReader(rc, 16<<20+1))
		closeErr := rc.Close()
		if readErr != nil {
			return nil, errors.Join(readErr, closeErr)
		}
		if closeErr != nil {
			return nil, closeErr
		}
		var parsed Manifest
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("parse backup manifest: %w", err)
		}
		if err := parsed.Validate(); err != nil {
			return nil, err
		}
		return &parsed, nil
	}
	return nil, errors.New("backup archive is missing manifest.json (not a portable TypeDock v1 backup)")
}

// VerifyArchive validates manifest.json, path safety, size bounds, and SHA-256 checksums for every file.
func VerifyArchive(zipPath string) (m *Manifest, err error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("open backup archive: %w", err)
	}
	defer func() {
		err = errors.Join(err, zr.Close())
	}()
	return verifyZipReader(&zr.Reader)
}

func verifyZipReader(zr *zip.Reader) (*Manifest, error) {
	if len(zr.File) > maxArchiveFileCount {
		return nil, fmt.Errorf("backup archive contains too many entries (%d)", len(zr.File))
	}
	manifest, err := readManifestFromZip(zr)
	if err != nil {
		return nil, err
	}

	byPath := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		if err := validateZipEntryPath(f.Name); err != nil {
			return nil, err
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("backup archive contains forbidden symlink entry %q", f.Name)
		}
		if _, dup := byPath[f.Name]; dup {
			return nil, fmt.Errorf("backup archive contains duplicate entry %q", f.Name)
		}
		byPath[f.Name] = f
	}

	var totalBytes int64
	expected := make(map[string]bool, len(manifest.Files)+1)
	expected[ManifestFilename] = true

	for _, entry := range manifest.Files {
		expected[entry.Path] = true
		zf, ok := byPath[entry.Path]
		if !ok {
			return nil, fmt.Errorf("backup archive missing declared file %q", entry.Path)
		}
		if err := verifyZipEntryHash(zf, entry, &totalBytes); err != nil {
			return nil, err
		}
	}

	for name := range byPath {
		if !expected[name] {
			return nil, fmt.Errorf("backup archive contains undeclared file %q", name)
		}
	}
	return manifest, nil
}

func verifyZipEntryHash(zf *zip.File, entry FileEntry, totalBytes *int64) (err error) {
	rc, err := zf.Open()
	if err != nil {
		return fmt.Errorf("open %q: %w", entry.Path, err)
	}
	defer func() {
		err = errors.Join(err, rc.Close())
	}()
	h := sha256.New()
	limited := io.LimitReader(rc, maxSingleFileBytes+1)
	n, err := io.Copy(h, limited)
	if err != nil {
		return fmt.Errorf("read %q: %w", entry.Path, err)
	}
	if n > maxSingleFileBytes {
		return fmt.Errorf("archive entry %q exceeds single-file safety limit", entry.Path)
	}
	*totalBytes += n
	if *totalBytes > maxArchiveUncompressedBytes {
		return errors.New("archive uncompressed size exceeds safety limit")
	}
	if n != entry.Size {
		return fmt.Errorf("size mismatch for %q: got %d, expected %d", entry.Path, n, entry.Size)
	}
	gotHash := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(gotHash, entry.SHA256) {
		return fmt.Errorf("checksum mismatch for %q", entry.Path)
	}
	return nil
}

func validateZipEntryPath(name string) error {
	if name == "" || strings.ContainsRune(name, '\x00') {
		return fmt.Errorf("invalid archive entry name %q", name)
	}
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) || strings.Contains(name, `\`) {
		return fmt.Errorf("forbidden path in archive: %q", name)
	}
	if strings.Contains(name, ":") {
		return fmt.Errorf("forbidden drive/colon path in archive: %q", name)
	}
	clean := filepath.ToSlash(filepath.Clean(name))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return fmt.Errorf("path traversal in archive: %q", name)
	}
	return nil
}
