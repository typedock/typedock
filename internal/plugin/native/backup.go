package native

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/plugin"
)

// BackupRecord represents a row in the backups table.
type BackupRecord struct {
	ID        string
	Filename  string
	SizeBytes int64
	Kind      string
	Note      string
	CreatedAt string
}

// BackupPlugin creates downloadable full ZIP backups (SQLite DB + uploads + site_options).
type BackupPlugin struct {
	ctx *plugin.NativeContext
}

func NewBackupPlugin() *BackupPlugin { return &BackupPlugin{} }

func (p *BackupPlugin) Manifest() *plugin.Manifest {
	return &plugin.Manifest{
		Slug:        "backup",
		Name:        "Backup & Export",
		Version:     "1.0.0",
		Description: "Creates full ZIP archives of the SQLite database, uploads, and site options.",
		Author:      "TypeDock",
		Native:      true,
	}
}

func (p *BackupPlugin) Init(ctx *plugin.NativeContext) error {
	p.ctx = ctx
	ctx.RegisterAdminMenu("Backups")
	ctx.RegisterAdminRoute("GET", "/", p.handleIndex)
	ctx.RegisterAdminRoute("POST", "/create", p.handleCreate)
	ctx.RegisterAdminRoute("GET", "/download", p.handleDownload)
	ctx.RegisterAdminRoute("POST", "/delete", p.handleDelete)
	return nil
}

func (p *BackupPlugin) Shutdown() error { return nil }

// CreateBackup generates a ZIP backup inside storage/backups and records it in the backups table.
func (p *BackupPlugin) CreateBackup(note string) (*BackupRecord, error) {
	if p.ctx == nil || p.ctx.Config == nil || p.ctx.DB == nil {
		return nil, fmt.Errorf("backup plugin not initialized")
	}
	dir := p.ctx.Config.BackupsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	stamp := time.Now().UTC().Format("20060102-150405")
	id := core.NewID()
	filename := fmt.Sprintf("typedock-backup-%s-%s.zip", stamp, id[:8])
	zipPath := filepath.Join(dir, filename)

	// Take a consistent SQLite snapshot using VACUUM INTO when possible
	snapPath := filepath.Join(dir, ".snap-"+id+".db")
	defer os.Remove(snapPath)
	escapedSnap := strings.ReplaceAll(snapPath, "'", "''")
	if _, err := p.ctx.DB.Exec(fmt.Sprintf("VACUUM INTO '%s'", escapedSnap)); err != nil {
		// Fallback to direct file copy if VACUUM INTO fails (e.g. older sqlite/in-memory)
		if src, rerr := os.ReadFile(p.ctx.Config.DBSQLitePath); rerr == nil {
			_ = os.WriteFile(snapPath, src, 0o600)
		}
	}

	zf, err := os.Create(zipPath)
	if err != nil {
		return nil, err
	}
	zw := zip.NewWriter(zf)

	// 1. Add SQLite database snapshot
	if _, err := os.Stat(snapPath); err == nil {
		if err := addFileToZip(zw, snapPath, "cms.db"); err != nil {
			_ = zw.Close()
			_ = zf.Close()
			_ = os.Remove(zipPath)
			return nil, err
		}
	}

	// 2. Add site_options.json export
	if p.ctx.Site != nil {
		opts := p.ctx.Site.All()
		if raw, err := json.MarshalIndent(opts, "", "  "); err == nil {
			if w, err := zw.Create("site_options.json"); err == nil {
				_, _ = w.Write(raw)
			}
		}
	}

	// 3. Add uploads directory
	uploadsDir := p.ctx.Config.UploadsDir()
	if st, err := os.Stat(uploadsDir); err == nil && st.IsDir() {
		_ = filepath.Walk(uploadsDir, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil || info.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(uploadsDir, path)
			if err != nil {
				return nil
			}
			return addFileToZip(zw, path, "uploads/"+filepath.ToSlash(rel))
		})
	}

	if err := zw.Close(); err != nil {
		_ = zf.Close()
		_ = os.Remove(zipPath)
		return nil, err
	}
	if err := zf.Close(); err != nil {
		return nil, err
	}

	fi, err := os.Stat(zipPath)
	if err != nil {
		return nil, err
	}

	rec := &BackupRecord{
		ID:        id,
		Filename:  filename,
		SizeBytes: fi.Size(),
		Kind:      "full",
		Note:      strings.TrimSpace(note),
		CreatedAt: core.NowUTC(),
	}
	_, err = p.ctx.DB.Exec(
		`INSERT INTO backups (id, filename, size_bytes, kind, note, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.Filename, rec.SizeBytes, rec.Kind, rec.Note, rec.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (p *BackupPlugin) ListBackups() ([]BackupRecord, error) {
	rows, err := p.ctx.DB.Query(`SELECT id, filename, size_bytes, kind, COALESCE(note, ''), created_at FROM backups ORDER BY created_at DESC LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BackupRecord
	for rows.Next() {
		var r BackupRecord
		if err := rows.Scan(&r.ID, &r.Filename, &r.SizeBytes, &r.Kind, &r.Note, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (p *BackupPlugin) DeleteBackup(id string) error {
	var filename string
	err := p.ctx.DB.QueryRow(`SELECT filename FROM backups WHERE id = ?`, id).Scan(&filename)
	if err != nil {
		return err
	}
	clean := filepath.Base(filename)
	if clean != "" && clean != "." && clean != ".." {
		_ = os.Remove(filepath.Join(p.ctx.Config.BackupsDir(), clean))
	}
	_, err = p.ctx.DB.Exec(`DELETE FROM backups WHERE id = ?`, id)
	return err
}

func addFileToZip(zw *zip.Writer, srcPath, zipName string) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	w, err := zw.Create(zipName)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, in)
	return err
}

func (p *BackupPlugin) handleIndex(w http.ResponseWriter, r *http.Request) {
	tr := adminLabel(r)
	list, _ := p.ListBackups()
	base := core.URL(r.Context(), "/admin/plugins/backup/_frame")
	csrf := html.EscapeString(auth.CSRFToken(r.Context()))
	msg := html.EscapeString(r.URL.Query().Get("msg"))
	errMsg := html.EscapeString(r.URL.Query().Get("err"))

	var rows strings.Builder
	for _, b := range list {
		rows.WriteString(fmt.Sprintf(
			`<tr><td><code>%s</code></td><td>%.1f KB</td><td>%s</td><td>%s</td><td>`+
				`<a class="btn" href="%s/download?id=%s">%s</a> `+
				`<form method="post" action="%s/delete" style="display:inline;margin:0">`+
				`<input type="hidden" name="_csrf_token" value="%s">`+
				`<input type="hidden" name="id" value="%s">`+
				`<button type="submit" class="del">%s</button></form></td></tr>`,
			html.EscapeString(b.Filename), float64(b.SizeBytes)/1024.0,
			html.EscapeString(b.Note), html.EscapeString(b.CreatedAt),
			html.EscapeString(base), html.EscapeString(b.ID), tr("native.backup.download", "Download"),
			html.EscapeString(base), csrf, html.EscapeString(b.ID), tr("native.backup.delete", "Delete"),
		))
	}
	if len(list) == 0 {
		rows.WriteString(`<tr><td colspan="5" style="color:#64748b">` + tr("native.backup.empty", "No backups yet.") + `</td></tr>`)
	}

	banner := ""
	if msg != "" {
		banner = `<div class="ok">` + msg + `</div>`
	} else if errMsg != "" {
		banner = `<div class="err">` + errMsg + `</div>`
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>
body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#fff}
h2{margin:0 0 14px;font-size:18px}input{padding:8px 10px;border:1px solid #cbd5e1;border-radius:6px;font-size:13px;width:260px}
button,.btn{background:#0f172a;color:#fff;border:0;padding:8px 14px;border-radius:6px;cursor:pointer;font-size:13px;text-decoration:none;display:inline-block}
button.del{background:#ef4444;padding:5px 10px;font-size:12px}
table{width:100%%;border-collapse:collapse;font-size:13px;margin-top:20px}th,td{padding:9px 10px;border-bottom:1px solid #e2e8f0;text-align:left}
.ok{background:#dcfce7;color:#166534;padding:9px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
.err{background:#fee2e2;color:#991b1b;padding:9px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
</style></head><body><h2>%s</h2>%s
<form method="post" action="%s/create" style="display:flex;gap:8px;align-items:center">
<input type="hidden" name="_csrf_token" value="%s">
<input type="text" name="note" placeholder="%s">
<button type="submit">%s</button></form>
<table><thead><tr><th>%s</th><th>%s</th><th>%s</th><th>%s</th><th>%s</th></tr></thead><tbody>%s</tbody></table>
</body></html>`,
		tr("native.backup.title", "Site Backups"),
		banner,
		html.EscapeString(base),
		csrf,
		tr("native.backup.note_hint", "Optional note (e.g. before upgrade)"),
		tr("native.backup.create", "Create Full Backup (.zip)"),
		tr("native.backup.archive", "Archive"),
		tr("native.backup.size", "Size"),
		tr("native.backup.note", "Note"),
		tr("native.backup.created", "Created"),
		tr("native.backup.actions", "Actions"),
		rows.String())
}

func (p *BackupPlugin) handleCreate(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/backup/_frame/")
	rec, err := p.CreateBackup(r.FormValue("note"))
	if err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}
	redirectWithMsg(w, r, base, "msg", "Created "+rec.Filename)
}

func (p *BackupPlugin) handleDownload(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	var filename string
	if err := p.ctx.DB.QueryRow(`SELECT filename FROM backups WHERE id = ?`, id).Scan(&filename); err != nil {
		http.NotFound(w, r)
		return
	}
	clean := filepath.Base(filename)
	fullPath := filepath.Join(p.ctx.Config.BackupsDir(), clean)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, clean))
	w.Header().Set("Content-Type", "application/zip")
	http.ServeFile(w, r, fullPath)
}

func (p *BackupPlugin) handleDelete(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/backup/_frame/")
	_ = p.DeleteBackup(strings.TrimSpace(r.FormValue("id")))
	redirectWithMsg(w, r, base, "msg", "Backup deleted")
}
