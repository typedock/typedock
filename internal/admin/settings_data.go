package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/backup"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/plugin/native"
	"github.com/typedock/typedock/internal/s3client"
)

const maxBackupContentImportBytes int64 = 256 << 20 // 256 MiB

type skippedTypeRow struct {
	Name  string
	Count int
}

type wpImportReportView struct {
	SourceName        string
	Imported          int
	Skipped           int
	MediaImported     int
	MediaReused       int
	MediaFailed       int
	SkippedTypes      []skippedTypeRow
	ShortcodeWarnings []string
	Warnings          []string
	ExtraWarnings     int
	Errors            []string
}

type backupComponentOption struct {
	ID               string
	Label            string
	Description      string
	Checked          bool
	CloudStorageNote bool
}

type localBackupRow struct {
	ID        string
	Filename  string
	Kind      string
	SizeLabel string
	Note      string
	CreatedAt string
}

type remoteBackupRow struct {
	Key          string
	EscapedKey   string
	SizeLabel    string
	LastModified string
}

type selectIntOption struct {
	Value    int
	Label    string
	Selected bool
}

type backupSettingsView struct {
	S3Mode             string
	S3Prefix           string
	CustomEndpoint     string
	CustomRegion       string
	CustomBucket       string
	CustomAccessKey    string
	CustomHasSecret    bool
	CustomPathStyle    bool
	Schedule           string
	ScheduleHourUTC    int
	ScheduleWeekday    int
	LocalRetention     int
	RemoteRetention    int
	NotifyOnFailure    bool
	LastScheduledAt    string
	LastError          string
	S3Ready            bool
	S3TargetLabel      string
	RemoteListError    string
	ManualComponents   []backupComponentOption
	ScheduleComponents []backupComponentOption
	Hours              []selectIntOption
	Weekdays           []selectIntOption
	LocalBackups       []localBackupRow
	RemoteBackups      []remoteBackupRow
}

func (h *Handler) registerSettingsDataRoutes(
	mux *http.ServeMux,
	requirePerm func(perm string, fn http.HandlerFunc) http.Handler,
) {
	mux.Handle("GET /admin/settings/data", requirePerm("settings:manage", h.handleSettingsDataGet))
	mux.Handle("POST /admin/settings/data/import/wordpress", requirePerm("settings:manage", h.handleSettingsDataImportWordPress))
	mux.Handle("POST /admin/settings/data/import/backup", requirePerm("settings:manage", h.handleSettingsDataImportBackup))
	h.registerSettingsDataBackupRoutes(mux, requirePerm)
}

func (h *Handler) registerSettingsDataBackupRoutes(
	mux *http.ServeMux,
	requirePerm func(perm string, fn http.HandlerFunc) http.Handler,
) {
	mux.Handle("POST /admin/settings/data/backup/create", requirePerm("settings:manage", h.handleSettingsDataBackupCreate))
	mux.Handle("GET /admin/settings/data/backup/download", requirePerm("settings:manage", h.handleSettingsDataBackupDownload))
	mux.Handle("POST /admin/settings/data/backup/delete", requirePerm("settings:manage", h.handleSettingsDataBackupDelete))
	mux.Handle("POST /admin/settings/data/backup/settings", requirePerm("settings:manage", h.handleSettingsDataBackupSettings))
	mux.Handle("POST /admin/settings/data/backup/test-s3", requirePerm("settings:manage", h.handleSettingsDataBackupTestS3))
	mux.Handle("GET /admin/settings/data/backup/remote/download", requirePerm("settings:manage", h.handleSettingsDataBackupRemoteDownload))
	mux.Handle("POST /admin/settings/data/backup/remote/delete", requirePerm("settings:manage", h.handleSettingsDataBackupRemoteDelete))
}

func (h *Handler) coreBackupService() *native.BackupPlugin {
	svc := native.NewCoreBackupService(h.Config, h.DB, h.Site, h.Mail)
	if h.StorageHTTPClient != nil {
		svc.TestHTTPClient = h.StorageHTTPClient
	}
	return svc
}

func (h *Handler) coreWordPressImporter() *native.WordPressImportPlugin {
	return native.NewCoreWordPressImporter(h.Config, h.DB, h.Site, h.Posts, h.Categories, h.Tags, h.Media)
}

func (h *Handler) latestWordPressReportView() *wpImportReportView {
	rep, srcName := h.coreWordPressImporter().LatestReport()
	if rep == nil {
		return nil
	}
	view := &wpImportReportView{
		SourceName:        srcName,
		Imported:          rep.Imported,
		Skipped:           rep.Skipped,
		MediaImported:     rep.MediaImported,
		MediaReused:       rep.MediaReused,
		MediaFailed:       rep.MediaFailed,
		ShortcodeWarnings: rep.ShortcodeWarnings,
		Errors:            rep.Errors,
	}
	if len(rep.SkippedTypes) > 0 {
		names := make([]string, 0, len(rep.SkippedTypes))
		for k := range rep.SkippedTypes {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			view.SkippedTypes = append(view.SkippedTypes, skippedTypeRow{Name: k, Count: rep.SkippedTypes[k]})
		}
	}
	if len(rep.Warnings) > 20 {
		view.Warnings = rep.Warnings[:20]
		view.ExtraWarnings = len(rep.Warnings) - 20
	} else {
		view.Warnings = rep.Warnings
	}
	return view
}

func (h *Handler) saveBackupContentImportReport(res *backup.ContentImportResult, srcName, authorID, status string) {
	if h.DB == nil || res == nil {
		return
	}
	cp := *res
	cp.SourceName = srcName
	summaryBytes, err := json.Marshal(&cp)
	if err != nil {
		slog.Warn("marshal backup content import report failed", "err", err)
		return
	}
	now := core.NowUTC()
	processed := res.PostsImported + res.PagesImported + res.MediaImported
	if _, err := h.DB.Exec(`
		INSERT INTO imports (id, importer, source_name, status, processed, options, summary, created_by, created_at, updated_at)
		VALUES (?, 'typedock-backup', ?, ?, ?, '{}', ?, ?, ?, ?)
	`, core.NewID(), core.NullIfBlank(srcName), status, processed, string(summaryBytes), core.NullIfBlank(authorID), now, now); err != nil {
		slog.Warn("save backup content import report failed", "err", err)
	}
}

func (h *Handler) latestBackupContentImportReport() *backup.ContentImportResult {
	if h.DB == nil {
		return nil
	}
	var summaryRaw, srcName string
	err := h.DB.QueryRow(`
		SELECT COALESCE(summary, ''), COALESCE(source_name, '')
		FROM imports WHERE importer = 'typedock-backup'
		ORDER BY created_at DESC LIMIT 1
	`).Scan(&summaryRaw, &srcName)
	if err != nil || strings.TrimSpace(summaryRaw) == "" {
		return nil
	}
	var res backup.ContentImportResult
	if err := json.Unmarshal([]byte(summaryRaw), &res); err != nil {
		return nil
	}
	if res.SourceName == "" {
		res.SourceName = srcName
	}
	return &res
}

func (h *Handler) buildBackupSettingsView(r *http.Request) *backupSettingsView {
	bp := h.coreBackupService()
	rs := backup.LoadRemoteSettings(h.Site)
	csActive := bp.CloudStorageActive()

	s3Cfg, s3Err := backup.ResolveS3Config(h.Site, rs)
	s3Ready := rs.S3Mode != backup.S3ModeOff && s3Err == nil

	view := &backupSettingsView{
		S3Mode:          rs.S3Mode,
		S3Prefix:        rs.S3Prefix,
		CustomEndpoint:  rs.CustomS3.Endpoint,
		CustomRegion:    rs.CustomS3.Region,
		CustomBucket:    rs.CustomS3.Bucket,
		CustomAccessKey: rs.CustomS3.AccessKey,
		CustomHasSecret: strings.TrimSpace(rs.CustomS3.SecretKey) != "",
		CustomPathStyle: rs.CustomS3.PathStyle,
		Schedule:        rs.Schedule,
		ScheduleHourUTC: rs.ScheduleHourUTC,
		ScheduleWeekday: rs.ScheduleWeekday,
		LocalRetention:  rs.LocalRetention,
		RemoteRetention: rs.RemoteRetention,
		NotifyOnFailure: rs.NotifyOnFailure,
		LastScheduledAt: rs.LastScheduledAt,
		LastError:       rs.LastError,
		S3Ready:         s3Ready,
	}
	if s3Ready {
		view.S3TargetLabel = s3Cfg.Bucket
		if rs.S3Prefix != "" {
			view.S3TargetLabel += "/" + rs.S3Prefix
		}
	}

	for _, m := range backup.AllComponents() {
		if m.Sensitive {
			continue
		}
		view.ManualComponents = append(view.ManualComponents, backupComponentOption{
			ID:               string(m.ID),
			Label:            m.Label,
			Description:      m.Description,
			Checked:          m.DefaultOn && !(m.ID == backup.ComponentUploads && csActive),
			CloudStorageNote: m.ID == backup.ComponentUploads && csActive,
		})
		view.ScheduleComponents = append(view.ScheduleComponents, backupComponentOption{
			ID:      string(m.ID),
			Label:   m.Label,
			Checked: backup.HasComponent(rs.ScheduleComponents, m.ID),
		})
	}

	for hour := 0; hour < 24; hour++ {
		view.Hours = append(view.Hours, selectIntOption{
			Value:    hour,
			Label:    fmt.Sprintf("%02d:00 UTC", hour),
			Selected: hour == rs.ScheduleHourUTC,
		})
	}
	weekdays := []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	for idx, label := range weekdays {
		view.Weekdays = append(view.Weekdays, selectIntOption{
			Value:    idx,
			Label:    label,
			Selected: idx == rs.ScheduleWeekday,
		})
	}

	if list, err := bp.ListBackups(); err == nil {
		for _, b := range list {
			view.LocalBackups = append(view.LocalBackups, localBackupRow{
				ID:        b.ID,
				Filename:  b.Filename,
				Kind:      b.Kind,
				SizeLabel: fmt.Sprintf("%.1f KB", float64(b.SizeBytes)/1024.0),
				Note:      b.Note,
				CreatedAt: b.CreatedAt,
			})
		}
	} else {
		slog.Warn("list local backups failed", "err", err)
	}

	if s3Ready && rs.S3Prefix != "" {
		if client, cErr := backup.NewS3Client(s3Cfg, h.StorageHTTPClient); cErr == nil {
			listCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			objs, lErr := backup.ListRemoteBackups(listCtx, client, rs.S3Prefix)
			cancel()
			if lErr != nil {
				view.RemoteListError = lErr.Error()
			} else {
				for _, o := range objs {
					view.RemoteBackups = append(view.RemoteBackups, remoteBackupRow{
						Key:          o.Key,
						EscapedKey:   url.QueryEscape(o.Key),
						SizeLabel:    fmt.Sprintf("%.1f KB", float64(o.Size)/1024.0),
						LastModified: o.LastModified.UTC().Format(time.RFC3339),
					})
				}
			}
		}
	}
	return view
}

func (h *Handler) handleSettingsDataGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Cookie")

	allowsBackup := h.allowsLocalBackup()
	hasMigratedBackupSchedule := false
	if !allowsBackup && h.Site != nil {
		rs := backup.LoadRemoteSettings(h.Site)
		if rs.Schedule != "" && rs.Schedule != "off" {
			hasMigratedBackupSchedule = true
		}
	}

	data := map[string]any{
		"runtime_mode":                 h.runtimeModeName(),
		"allows_local_backup":          allowsBackup,
		"has_migrated_backup_schedule": hasMigratedBackupSchedule,
		"wp_report":                    h.latestWordPressReportView(),
		"backup_import_report":         h.latestBackupContentImportReport(),
	}
	if allowsBackup {
		data["backup"] = h.buildBackupSettingsView(r)
	}
	h.render(w, r, "settings_data.html", "settings-data", data)
}

func (h *Handler) handleSettingsDataImportWordPress(w http.ResponseWriter, r *http.Request) {
	redirectTo := core.URL(r.Context(), "/admin/settings/data#import")
	r.Body = http.MaxBytesReader(w, r.Body, (32<<20)+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		setFlash(w, r, "error", "WXR upload failed: "+core.PublicError(h.Config, "invalid multipart upload", err))
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	if r.MultipartForm != nil {
		defer func() {
			if rmErr := r.MultipartForm.RemoveAll(); rmErr != nil {
				slog.Debug("remove wxr multipart temp files failed", "err", rmErr)
			}
		}()
	}
	f, hdr, err := r.FormFile("wxr_file")
	if err != nil {
		setFlash(w, r, "error", "Please select a WordPress WXR (.xml) file.")
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			slog.Debug("close wxr upload failed", "err", closeErr)
		}
	}()

	authorID := ""
	filterUnsafe := true
	if u := auth.CurrentUser(r.Context()); u != nil {
		authorID = u.ID
		filterUnsafe = !auth.Can(u, "content:unfiltered_html")
	}
	downloadMedia := r.FormValue("download_media") == "1"
	srcName := ""
	if hdr != nil {
		srcName = hdr.Filename
	}

	report, err := h.coreWordPressImporter().ImportWXRWithOptions(f, authorID, native.WordPressImportOptions{
		SourceName:         srcName,
		DownloadMedia:      downloadMedia,
		BasePath:           core.BasePath(r.Context()),
		FilterUnsafeBlocks: filterUnsafe,
		HTTPClient:         h.ImportHTTPClient,
	})
	if err != nil {
		setFlash(w, r, "error", core.PublicError(h.Config, "WordPress import failed", err))
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	setFlash(w, r, "success", fmt.Sprintf("WordPress import completed: %d imported, %d skipped, %d media imported, %d errors.",
		report.Imported, report.Skipped, report.MediaImported, len(report.Errors)))
	http.Redirect(w, r, redirectTo, http.StatusFound)
}

func (h *Handler) handleSettingsDataImportBackup(w http.ResponseWriter, r *http.Request) {
	redirectTo := core.URL(r.Context(), "/admin/settings/data#import")
	r.Body = http.MaxBytesReader(w, r.Body, maxBackupContentImportBytes+(2<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		setFlash(w, r, "error", "Backup archive upload failed: "+core.PublicError(h.Config, "file too large or invalid upload", err))
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	if r.MultipartForm != nil {
		defer func() {
			if rmErr := r.MultipartForm.RemoveAll(); rmErr != nil {
				slog.Debug("remove backup import multipart temp files failed", "err", rmErr)
			}
		}()
	}

	if r.FormValue("confirm_overwrite") != "1" {
		setFlash(w, r, "error", "Please confirm that existing content, menus, settings, and media will be overwritten.")
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}

	f, hdr, err := r.FormFile("backup_zip")
	if err != nil {
		setFlash(w, r, "error", "Please select a TypeDock backup (.zip) archive.")
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			slog.Debug("close backup_zip upload failed", "err", closeErr)
		}
	}()

	srcName := ""
	if hdr != nil {
		srcName = hdr.Filename
		if !strings.HasSuffix(strings.ToLower(srcName), ".zip") {
			setFlash(w, r, "error", "Only .zip TypeDock backup archives are supported.")
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
	}

	tmpDir := os.TempDir()
	if h.Config != nil && strings.TrimSpace(h.Config.EffectiveWorkDir()) != "" {
		tmpDir = filepath.Join(h.Config.EffectiveWorkDir(), "tmp")
		if mkErr := os.MkdirAll(tmpDir, 0o700); mkErr != nil {
			setFlash(w, r, "error", "Could not prepare temporary upload directory.")
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
	}
	tmpFile, err := os.CreateTemp(tmpDir, "td-backup-import-*.zip")
	if err != nil {
		setFlash(w, r, "error", "Could not buffer uploaded archive.")
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	tmpPath := tmpFile.Name()
	defer func() {
		if rmErr := os.Remove(tmpPath); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Debug("remove temp backup import file failed", "path", tmpPath, "err", rmErr)
		}
	}()

	written, copyErr := io.Copy(tmpFile, io.LimitReader(f, maxBackupContentImportBytes+1))
	closeErr := tmpFile.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		setFlash(w, r, "error", "Failed to read uploaded archive: "+core.PublicError(h.Config, "upload read error", err))
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	if written == 0 {
		setFlash(w, r, "error", "Uploaded backup archive is empty.")
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	if written > maxBackupContentImportBytes {
		setFlash(w, r, "error", fmt.Sprintf("Backup archive exceeds maximum size of %d MB.", maxBackupContentImportBytes>>20))
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}

	newURL := ""
	if h.Config != nil {
		newURL = strings.TrimSpace(h.Config.AppURL)
	}
	if newURL == "" && r.Host != "" {
		scheme := "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		newURL = scheme + "://" + r.Host + core.BasePath(r.Context())
	}

	authorID := currentUserID(r)
	res, err := backup.ImportContentFromArchive(r.Context(), h.Config, h.DB, h.Media, tmpPath, backup.ContentImportOptions{
		DefaultAuthorID: authorID,
		BasePath:        core.BasePath(r.Context()),
		NewURL:          newURL,
		RewriteURLs:     r.FormValue("rewrite_urls") == "1",
	})
	if err != nil {
		setFlash(w, r, "error", "Backup content import failed: "+core.PublicError(h.Config, "invalid backup archive or import error", err))
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}

	if h.Embeds != nil {
		h.Embeds.ClearCache()
	}
	if h.Site != nil {
		h.Site.InvalidateCache()
		if h.usesPackageStore() {
			h.Site.BumpSyncGen("content")
		}
	}
	h.saveBackupContentImportReport(res, srcName, authorID, "completed")
	setFlash(w, r, "success", fmt.Sprintf("TypeDock backup imported: %d posts, %d pages, %d media imported (%d skipped).",
		res.PostsImported, res.PagesImported, res.MediaImported, res.MediaSkipped))
	http.Redirect(w, r, redirectTo, http.StatusFound)
}

func (h *Handler) requireLocalBackupAllowed(w http.ResponseWriter) bool {
	if h.allowsLocalBackup() {
		return true
	}
	http.Error(w, fmt.Sprintf("Built-in backups are disabled in %s mode; use external database snapshots and object storage protection.", h.runtimeModeName()), http.StatusForbidden)
	return false
}

func (h *Handler) handleSettingsDataBackupCreate(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalBackupAllowed(w) {
		return
	}
	redirectTo := core.URL(r.Context(), "/admin/settings/data#backup")
	if err := r.ParseForm(); err != nil {
		setFlash(w, r, "error", "Invalid form data.")
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	action := strings.ToLower(strings.TrimSpace(r.FormValue("action")))
	if action == "" {
		action = "local"
	}
	comps := native.ParseBackupFormComponents(r, "components")
	includeSecrets := r.FormValue("include_secrets") == "1"
	excludeBundled := r.FormValue("exclude_bundled") == "1" || len(r.Form["components"]) == 0
	note := strings.TrimSpace(r.FormValue("note"))

	if action == "download" {
		if includeSecrets && !backup.HasComponent(comps, backup.ComponentSecrets) {
			comps = append(comps, backup.ComponentSecrets)
		}
		tmpFile := filepath.Join(os.TempDir(), "typedock-dl-"+core.NewID()+".zip")
		res, err := backup.Create(r.Context(), h.Config, h.DB, backup.CreateOptions{
			Components:     comps,
			Note:           note,
			OutputPath:     tmpFile,
			ExcludeBundled: excludeBundled,
		})
		if err != nil {
			setFlash(w, r, "error", "Backup creation failed: "+err.Error())
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
		defer func() {
			if rmErr := os.Remove(res.Path); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Warn("cleanup temp download backup failed", "path", res.Path, "err", rmErr)
			}
		}()
		dlName, nameErr := backup.GenerateBackupFilename(time.Now().UTC())
		if nameErr != nil {
			dlName = fmt.Sprintf("typedock-backup-%s-%s.zip", time.Now().UTC().Format("20060102-150405"), res.ID)
		}
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, dlName))
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Cache-Control", "private, no-store")
		http.ServeFile(w, r, res.Path)
		return
	}

	var safeComps []backup.Component
	for _, c := range comps {
		if c != backup.ComponentSecrets {
			safeComps = append(safeComps, c)
		}
	}
	if len(safeComps) == 0 {
		safeComps = backup.DefaultComponents()
	}

	bp := h.coreBackupService()
	rec, err := bp.CreateBackupWithOptions(r.Context(), backup.CreateOptions{
		Components:     safeComps,
		Note:           note,
		ExcludeBundled: excludeBundled,
	})
	if err != nil {
		setFlash(w, r, "error", "Backup creation failed: "+err.Error())
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}

	if action == "s3" {
		rs := backup.LoadRemoteSettings(h.Site)
		prefix := backup.EnsurePrefix(h.Site, &rs, time.Now().UTC())
		s3Cfg, err := backup.ResolveS3Config(h.Site, rs)
		if err != nil {
			setFlash(w, r, "error", err.Error())
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
		client, err := backup.NewS3Client(s3Cfg, h.StorageHTTPClient)
		if err != nil {
			setFlash(w, r, "error", err.Error())
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
		localPath := filepath.Join(h.Config.BackupsDir(), rec.Filename)
		s3Key, err := backup.UploadToS3(r.Context(), client, prefix, localPath)
		if err != nil {
			setFlash(w, r, "error", "S3 upload failed: "+err.Error())
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
		if rs.LocalRetention == 0 {
			if delErr := bp.DeleteBackup(rec.ID); delErr != nil {
				slog.Warn("remove local backup after S3 upload failed", "id", rec.ID, "err", delErr)
			}
		}
		setFlash(w, r, "success", "Uploaded backup to S3: "+s3Key)
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}

	setFlash(w, r, "success", "Created backup "+rec.Filename+".")
	http.Redirect(w, r, redirectTo, http.StatusFound)
}

func (h *Handler) handleSettingsDataBackupDownload(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalBackupAllowed(w) {
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	var filename string
	if err := h.DB.QueryRow(`SELECT filename FROM backups WHERE id = ?`, id).Scan(&filename); err != nil {
		http.NotFound(w, r)
		return
	}
	clean := filepath.Base(filename)
	fullPath := filepath.Join(h.Config.BackupsDir(), clean)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, clean))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeFile(w, r, fullPath)
}

func (h *Handler) handleSettingsDataBackupDelete(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalBackupAllowed(w) {
		return
	}
	redirectTo := core.URL(r.Context(), "/admin/settings/data#backup")
	if err := h.coreBackupService().DeleteBackup(strings.TrimSpace(r.FormValue("id"))); err != nil {
		setFlash(w, r, "error", "Failed to delete backup: "+err.Error())
	} else {
		setFlash(w, r, "success", "Backup deleted.")
	}
	http.Redirect(w, r, redirectTo, http.StatusFound)
}

func (h *Handler) handleSettingsDataBackupSettings(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalBackupAllowed(w) {
		return
	}
	redirectTo := core.URL(r.Context(), "/admin/settings/data#backup")
	if err := r.ParseForm(); err != nil {
		setFlash(w, r, "error", "Invalid form data.")
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}

	s3Mode := strings.TrimSpace(r.FormValue("s3_mode"))
	if s3Mode != backup.S3ModeReuseCloudStorage && s3Mode != backup.S3ModeCustom {
		s3Mode = backup.S3ModeOff
	}
	prefix := s3client.NormalizePrefix(r.FormValue("s3_prefix"))
	if s3Mode != backup.S3ModeOff && prefix == "" {
		prefix = backup.GenerateS3BackupPrefix(time.Now().UTC())
	}

	sched := strings.TrimSpace(r.FormValue("schedule"))
	if sched != "daily" && sched != "weekly" {
		sched = "off"
	}
	hour := native.ParseFormIntDefault(r.FormValue("schedule_hour_utc"), 3)
	weekday := native.ParseFormIntDefault(r.FormValue("schedule_weekday"), 0)
	localRet := native.ParseFormIntDefault(r.FormValue("local_retention"), 3)
	remoteRet := native.ParseFormIntDefault(r.FormValue("remote_retention"), 14)

	if s3Mode == backup.S3ModeOff && localRet < 1 {
		setFlash(w, r, "error", "Local retention must be at least 1 when S3 offsite storage is disabled.")
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}

	schedComps := native.ParseBackupFormComponents(r, "schedule_components")
	var safeSched []string
	for _, c := range schedComps {
		if c != backup.ComponentSecrets {
			safeSched = append(safeSched, string(c))
		}
	}

	sets := []struct {
		k string
		v any
	}{
		{"plugin.backup.s3_mode", s3Mode},
		{"plugin.backup.s3_prefix", prefix},
		{"plugin.backup.s3_endpoint", strings.TrimSpace(r.FormValue("s3_endpoint"))},
		{"plugin.backup.s3_region", strings.TrimSpace(r.FormValue("s3_region"))},
		{"plugin.backup.s3_bucket", strings.TrimSpace(r.FormValue("s3_bucket"))},
		{"plugin.backup.s3_access_key", strings.TrimSpace(r.FormValue("s3_access_key"))},
		{"plugin.backup.s3_path_style", native.BoolFlagStr(r.FormValue("s3_path_style") == "1")},
		{"plugin.backup.schedule", sched},
		{"plugin.backup.schedule_hour_utc", hour},
		{"plugin.backup.schedule_weekday", weekday},
		{"plugin.backup.schedule_components", strings.Join(safeSched, ",")},
		{"plugin.backup.local_retention", localRet},
		{"plugin.backup.remote_retention", remoteRet},
		{"plugin.backup.notify_on_failure", native.BoolFlagStr(r.FormValue("notify_on_failure") == "1")},
	}
	for _, item := range sets {
		if err := h.Site.Set(item.k, item.v, "plugin:backup"); err != nil {
			setFlash(w, r, "error", "Failed to save backup settings: "+err.Error())
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
	}
	if sec := strings.TrimSpace(r.FormValue("s3_secret_key")); sec != "" {
		if err := h.Site.Set("plugin.backup.s3_secret_key", sec, "plugin:backup"); err != nil {
			setFlash(w, r, "error", "Failed to save backup S3 secret key: "+err.Error())
			http.Redirect(w, r, redirectTo, http.StatusFound)
			return
		}
	}
	setFlash(w, r, "success", "Backup and schedule settings saved.")
	http.Redirect(w, r, redirectTo, http.StatusFound)
}

func (h *Handler) handleSettingsDataBackupTestS3(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalBackupAllowed(w) {
		return
	}
	redirectTo := core.URL(r.Context(), "/admin/settings/data#backup")
	rs := backup.LoadRemoteSettings(h.Site)
	s3Cfg, err := backup.ResolveS3Config(h.Site, rs)
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	client, err := backup.NewS3Client(s3Cfg, h.StorageHTTPClient)
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	if err := client.TestConnection(); err != nil {
		setFlash(w, r, "error", "S3 connection failed: "+err.Error())
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	setFlash(w, r, "success", "S3 backup bucket connection succeeded.")
	http.Redirect(w, r, redirectTo, http.StatusFound)
}

func (h *Handler) handleSettingsDataBackupRemoteDownload(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalBackupAllowed(w) {
		return
	}
	bp := h.coreBackupService()
	rs := backup.LoadRemoteSettings(h.Site)
	key, err := bp.ValidateRemoteKey(rs, r.URL.Query().Get("key"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s3Cfg, err := backup.ResolveS3Config(h.Site, rs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	client, err := backup.NewS3Client(s3Cfg, h.StorageHTTPClient)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	tmpPath := filepath.Join(os.TempDir(), "typedock-s3dl-"+core.NewID()+".zip")
	if err := client.DownloadFile(r.Context(), key, tmpPath); err != nil {
		http.Error(w, "download failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer func() {
		if rmErr := os.Remove(tmpPath); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Warn("cleanup temp remote download failed", "path", tmpPath, "err", rmErr)
		}
	}()
	clean := filepath.Base(key)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, clean))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeFile(w, r, tmpPath)
}

func (h *Handler) handleSettingsDataBackupRemoteDelete(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalBackupAllowed(w) {
		return
	}
	redirectTo := core.URL(r.Context(), "/admin/settings/data#backup")
	bp := h.coreBackupService()
	rs := backup.LoadRemoteSettings(h.Site)
	key, err := bp.ValidateRemoteKey(rs, r.FormValue("key"))
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	s3Cfg, err := backup.ResolveS3Config(h.Site, rs)
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	client, err := backup.NewS3Client(s3Cfg, h.StorageHTTPClient)
	if err != nil {
		setFlash(w, r, "error", err.Error())
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	if err := client.DeleteObjectContext(r.Context(), key); err != nil {
		setFlash(w, r, "error", "Failed to delete remote S3 backup: "+err.Error())
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	setFlash(w, r, "success", "Remote S3 backup deleted.")
	http.Redirect(w, r, redirectTo, http.StatusFound)
}
