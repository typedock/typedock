package native

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/backup"
	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/db"
	"github.com/typedock/typedock/internal/mail"
	"github.com/typedock/typedock/internal/plugin"
	"github.com/typedock/typedock/internal/s3client"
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

// BackupPlugin creates portable multi-DB ZIP backups with selective components,
// optional S3/R2 offsite storage, and scheduled automated backups.
type BackupPlugin struct {
	ctx            *plugin.NativeContext
	mailSvc        *mail.Service
	TestHTTPClient *http.Client // optional override for unit tests
	schedMu        sync.Mutex
	stopCtx        context.Context
	stopCancel     context.CancelFunc
	bgWG           sync.WaitGroup
}

func NewBackupPlugin() *BackupPlugin { return &BackupPlugin{} }

// NewCoreBackupService creates a BackupPlugin initialized for direct core/admin use
// without registering it as a toggleable plugin in plugin.Manager.
func NewCoreBackupService(cfg *core.Config, database *db.DB, site *content.SiteService, mailSvc *mail.Service) *BackupPlugin {
	stopCtx, stopCancel := context.WithCancel(context.Background())
	return &BackupPlugin{
		ctx: &plugin.NativeContext{
			Slug:   "backup",
			Config: cfg,
			DB:     database,
			Site:   site,
		},
		mailSvc:    mailSvc,
		stopCtx:    stopCtx,
		stopCancel: stopCancel,
	}
}

func (p *BackupPlugin) Manifest() *plugin.Manifest {
	return &plugin.Manifest{
		Slug:        "backup",
		Name:        "Backup & Export",
		Version:     "2.0.0",
		Description: "Creates portable multi-DB ZIP backups with selective components, S3/R2 offsite uploads, and scheduled retention.",
		Author:      "TypeDock",
		Native:      true,
	}
}

func (p *BackupPlugin) Init(ctx *plugin.NativeContext) error {
	p.ctx = ctx
	p.stopCtx, p.stopCancel = context.WithCancel(context.Background())
	ctx.RegisterAdminMenu("Backups")
	ctx.RegisterAdminRoute("GET", "/", p.handleIndex)
	ctx.RegisterAdminRoute("POST", "/create", p.handleCreate)
	ctx.RegisterAdminRoute("GET", "/download", p.handleDownload)
	ctx.RegisterAdminRoute("POST", "/delete", p.handleDelete)
	ctx.RegisterAdminRoute("POST", "/settings", p.handleSaveSettings)
	ctx.RegisterAdminRoute("POST", "/test-s3", p.handleTestS3)
	ctx.RegisterAdminRoute("GET", "/remote/download", p.handleRemoteDownload)
	ctx.RegisterAdminRoute("POST", "/remote/delete", p.handleRemoteDelete)

	if ctx.Manager != nil && ctx.Manager.Queue != nil {
		ctx.Manager.Queue.RegisterPeriodic("backup:scheduled", p.handlePeriodicTick)
	}
	return nil
}

func (p *BackupPlugin) Shutdown() error {
	if p.ctx != nil && p.ctx.Manager != nil && p.ctx.Manager.Queue != nil {
		p.ctx.Manager.Queue.UnregisterPeriodic("backup:scheduled")
	}
	if p.stopCancel != nil {
		p.stopCancel()
	}
	p.bgWG.Wait()
	return nil
}

// HandlePeriodicTick runs scheduled backups synchronously when given a generous deadline
// (e.g. CLI queue-work cron) or asynchronously with a 10-minute bounded budget when called
// from a short-lived ticker/piggyback context so large uploads do not time out prematurely.
func (p *BackupPlugin) HandlePeriodicTick(ctx context.Context) error {
	return p.handlePeriodicTick(ctx)
}

func (p *BackupPlugin) handlePeriodicTick(ctx context.Context) error {
	if p.ctx == nil || p.ctx.Site == nil {
		return nil
	}
	now := time.Now().UTC()
	rs := backup.LoadRemoteSettings(p.ctx.Site)
	if !backup.IsScheduleDue(rs, now) {
		return nil
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 2*time.Minute {
		parent := p.stopCtx
		if parent == nil {
			parent = context.Background()
		}
		if parent.Err() != nil {
			return nil
		}
		p.bgWG.Add(1)
		go func() {
			defer p.bgWG.Done()
			runCtx, cancel := context.WithTimeout(parent, 10*time.Minute)
			defer cancel()
			if _, err := p.RunScheduledIfDue(runCtx, time.Now().UTC()); err != nil {
				slog.Warn("background scheduled backup failed", "err", err)
			}
		}()
		return nil
	}
	_, err := p.RunScheduledIfDue(ctx, now)
	return err
}

// CreateBackup generates a portable ZIP backup with default safe components inside BackupsDir
// and records it in the backups table.
func (p *BackupPlugin) CreateBackup(note string) (*BackupRecord, error) {
	return p.CreateBackupWithOptions(context.Background(), backup.CreateOptions{
		Components:     backup.DefaultComponents(),
		Note:           note,
		ExcludeBundled: true,
	})
}

// CreateBackupWithOptions generates a portable ZIP backup and records it in the backups table.
func (p *BackupPlugin) CreateBackupWithOptions(ctx context.Context, opts backup.CreateOptions) (*BackupRecord, error) {
	if p.ctx == nil || p.ctx.Config == nil || p.ctx.DB == nil {
		return nil, fmt.Errorf("backup plugin not initialized")
	}
	res, err := backup.Create(ctx, p.ctx.Config, p.ctx.DB, opts)
	if err != nil {
		return nil, err
	}
	kind := "portable"
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(opts.Note)), "scheduled") {
		kind = "scheduled"
	}
	rec := &BackupRecord{
		ID:        res.ID,
		Filename:  res.Filename,
		SizeBytes: res.SizeBytes,
		Kind:      kind,
		Note:      strings.TrimSpace(opts.Note),
		CreatedAt: res.Manifest.CreatedAt,
	}
	_, err = p.ctx.DB.Exec(
		`INSERT INTO backups (id, filename, size_bytes, kind, note, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.Filename, rec.SizeBytes, rec.Kind, rec.Note, rec.CreatedAt,
	)
	if err != nil {
		if rmErr := os.Remove(res.Path); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Warn("remove unrecorded backup archive failed", "path", res.Path, "err", rmErr)
		}
		return nil, err
	}
	return rec, nil
}

// RunScheduledIfDue checks whether a scheduled backup is due at nowUTC and runs it if so.
func (p *BackupPlugin) RunScheduledIfDue(ctx context.Context, nowUTC time.Time) (bool, error) {
	if p.ctx == nil || p.ctx.Config == nil || p.ctx.DB == nil || p.ctx.Site == nil {
		return false, nil
	}
	if !p.schedMu.TryLock() {
		return false, nil
	}
	defer p.schedMu.Unlock()

	rs := backup.LoadRemoteSettings(p.ctx.Site)
	if !backup.IsScheduleDue(rs, nowUTC) {
		return false, nil
	}

	// Record attempt timestamp up front (for retry cooldown), while last_scheduled_at
	// is persisted only after the scheduled run succeeds completely.
	if err := p.ctx.Site.Set("plugin.backup.last_attempt_at", nowUTC.UTC().Format(time.RFC3339), "plugin:backup"); err != nil {
		return false, err
	}

	// Automated schedules never include secrets.
	var safeComps []backup.Component
	for _, c := range rs.ScheduleComponents {
		if c != backup.ComponentSecrets {
			safeComps = append(safeComps, c)
		}
	}
	if len(safeComps) == 0 {
		safeComps = backup.DefaultComponents()
	}

	rec, err := p.CreateBackupWithOptions(ctx, backup.CreateOptions{
		Components:     safeComps,
		Note:           "scheduled (" + rs.Schedule + ")",
		ExcludeBundled: true,
	})
	if err != nil {
		p.recordScheduleFailure(ctx, rs, err)
		return true, err
	}

	localPath := filepath.Join(p.ctx.Config.BackupsDir(), rec.Filename)
	s3Uploaded := false
	if rs.S3Mode != backup.S3ModeOff {
		prefix := backup.EnsurePrefix(p.ctx.Site, &rs, nowUTC)
		s3Cfg, resolveErr := backup.ResolveS3Config(p.ctx.Site, rs)
		if resolveErr != nil {
			p.recordScheduleFailure(ctx, rs, resolveErr)
			return true, resolveErr
		}
		client, clientErr := backup.NewS3Client(s3Cfg, p.TestHTTPClient)
		if clientErr != nil {
			p.recordScheduleFailure(ctx, rs, clientErr)
			return true, clientErr
		}
		if _, upErr := backup.UploadToS3(ctx, client, prefix, localPath); upErr != nil {
			p.recordScheduleFailure(ctx, rs, upErr)
			return true, upErr
		}
		s3Uploaded = true
		if rs.RemoteRetention > 0 {
			if _, pruneErr := backup.PruneRemoteBackups(ctx, client, prefix, rs.RemoteRetention); pruneErr != nil {
				p.recordScheduleFailure(ctx, rs, pruneErr)
				return true, pruneErr
			}
		}
	}

	// Never delete the last local backup unless a remote S3 upload was confirmed in this run.
	effectiveLocalKeep := rs.LocalRetention
	if !s3Uploaded && effectiveLocalKeep < 1 {
		effectiveLocalKeep = 1
	}
	if err := p.pruneLocalRecords(effectiveLocalKeep); err != nil {
		p.recordScheduleFailure(ctx, rs, err)
		return true, err
	}

	if err := p.ctx.Site.Set("plugin.backup.last_scheduled_at", nowUTC.UTC().Format(time.RFC3339), "plugin:backup"); err != nil {
		return true, err
	}
	if err := p.ctx.Site.Set("plugin.backup.last_error", "", "plugin:backup"); err != nil {
		return true, err
	}
	return true, nil
}

func (p *BackupPlugin) pruneLocalRecords(keepCount int) error {
	removed, err := backup.PruneLocalBackups(p.ctx.Config.BackupsDir(), keepCount)
	if err != nil {
		return err
	}
	for _, name := range removed {
		if _, delErr := p.ctx.DB.Exec(`DELETE FROM backups WHERE filename = ?`, name); delErr != nil {
			return delErr
		}
	}
	return nil
}

func (p *BackupPlugin) recordScheduleFailure(ctx context.Context, rs backup.RemoteSettings, cause error) {
	if p.ctx == nil || p.ctx.Site == nil {
		return
	}
	msg := cause.Error()
	if err := p.ctx.Site.Set("plugin.backup.last_error", core.TruncateUTF8Bytes(msg, 500), "plugin:backup"); err != nil {
		return
	}
	mSvc := p.mailSvc
	if mSvc == nil && p.ctx.Manager != nil {
		mSvc = p.ctx.Manager.Mail
	}
	if !rs.NotifyOnFailure || mSvc == nil {
		return
	}
	st := mSvc.LoadSettings()
	to := strings.TrimSpace(st.NotifyEmail)
	if to == "" {
		to = strings.TrimSpace(st.FromEmail)
	}
	if to == "" {
		return
	}
	siteName := p.ctx.Site.GetString("site.name", "TypeDock")
	notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if mailErr := mSvc.SendContext(notifyCtx, mail.Message{
		To:      []string{to},
		Subject: fmt.Sprintf("[%s] Scheduled backup failed", siteName),
		Body:    fmt.Sprintf("Scheduled backup failed at %s:\n\n%s\n", core.NowUTC(), msg),
	}); mailErr != nil {
		slog.Warn("scheduled backup failure notification email failed", "to", to, "err", mailErr)
	}
}

func (p *BackupPlugin) ListBackups() (out []BackupRecord, err error) {
	rows, err := p.ctx.DB.Query(`SELECT id, filename, size_bytes, kind, COALESCE(note, ''), created_at FROM backups ORDER BY created_at DESC LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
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
		if rmErr := os.Remove(filepath.Join(p.ctx.Config.BackupsDir(), clean)); rmErr != nil && !os.IsNotExist(rmErr) {
			return rmErr
		}
	}
	_, err = p.ctx.DB.Exec(`DELETE FROM backups WHERE id = ?`, id)
	return err
}

// CloudStorageActive reports whether standard-mode S3/R2 cloud storage credentials are configured.
func (p *BackupPlugin) CloudStorageActive() bool {
	return p.cloudStorageActive()
}

func (p *BackupPlugin) cloudStorageActive() bool {
	if p.ctx == nil || p.ctx.Site == nil {
		return false
	}
	return strings.TrimSpace(p.ctx.Site.GetString("plugin.cloud-storage.endpoint", "")) != "" &&
		strings.TrimSpace(p.ctx.Site.GetString("plugin.cloud-storage.bucket", "")) != "" &&
		strings.TrimSpace(p.ctx.Site.GetString("plugin.cloud-storage.access_key", "")) != "" &&
		strings.TrimSpace(p.ctx.Site.GetString("plugin.cloud-storage.secret_key", "")) != ""
}

func (p *BackupPlugin) handleIndex(w http.ResponseWriter, r *http.Request) {
	tr := adminLabel(r)
	list, listErr := p.ListBackups()
	if listErr != nil {
		slog.Warn("list local backups failed", "err", listErr)
	}
	rs := backup.LoadRemoteSettings(p.ctx.Site)
	csActive := p.cloudStorageActive()
	base := core.URL(r.Context(), "/admin/plugins/backup/_frame")
	csrf := html.EscapeString(auth.CSRFToken(r.Context()))
	msg := html.EscapeString(r.URL.Query().Get("msg"))
	errMsg := html.EscapeString(r.URL.Query().Get("err"))

	s3Cfg, s3Err := backup.ResolveS3Config(p.ctx.Site, rs)
	s3Ready := rs.S3Mode != backup.S3ModeOff && s3Err == nil

	// Fetch remote S3 backup list when S3 is configured.
	var remoteList []s3client.ObjectInfo
	var remoteListErr string
	if s3Ready && rs.S3Prefix != "" {
		if client, cErr := backup.NewS3Client(s3Cfg, p.TestHTTPClient); cErr == nil {
			listCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			objs, lErr := backup.ListRemoteBackups(listCtx, client, rs.S3Prefix)
			cancel()
			if lErr != nil {
				remoteListErr = lErr.Error()
			} else {
				remoteList = objs
			}
		}
	}

	banner := ""
	if msg != "" {
		banner = `<div class="ok">` + msg + `</div>`
	} else if errMsg != "" {
		banner = `<div class="err">` + errMsg + `</div>`
	}

	// Render manual backup component checkboxes.
	var compChecks strings.Builder
	for _, m := range backup.AllComponents() {
		if m.Sensitive {
			continue // rendered in dedicated direct-download-only warning box
		}
		checked := ""
		if m.DefaultOn && !(m.ID == backup.ComponentUploads && csActive) {
			checked = " checked"
		}
		extra := ""
		if m.ID == backup.ComponentUploads && csActive {
			extra = ` <span class="badge">Cloud Storage active</span>`
		}
		compChecks.WriteString(fmt.Sprintf(
			`<label class="chk"><input type="checkbox" name="components" value="%s"%s> <strong>%s</strong>%s<span class="desc">%s</span></label>`,
			html.EscapeString(string(m.ID)), checked, html.EscapeString(m.Label), extra, html.EscapeString(m.Description),
		))
	}

	// Render schedule component checkboxes (never includes secrets).
	var schedChecks strings.Builder
	for _, m := range backup.AllComponents() {
		if m.Sensitive {
			continue
		}
		checked := ""
		if backup.HasComponent(rs.ScheduleComponents, m.ID) {
			checked = " checked"
		}
		schedChecks.WriteString(fmt.Sprintf(
			`<label class="chk-inline"><input type="checkbox" name="schedule_components" value="%s"%s> %s</label>`,
			html.EscapeString(string(m.ID)), checked, html.EscapeString(m.Label),
		))
	}

	// Local backups table rows.
	var localRows strings.Builder
	for _, b := range list {
		localRows.WriteString(fmt.Sprintf(
			`<tr><td><code>%s</code><div class="sub">%s</div></td><td>%.1f KB</td><td>%s</td><td>%s</td><td class="act">`+
				`<a class="btn sm" href="%s/download?id=%s">%s</a> `+
				`<form method="post" action="%s/delete" style="display:inline;margin:0">`+
				`<input type="hidden" name="_csrf_token" value="%s">`+
				`<input type="hidden" name="id" value="%s">`+
				`<button type="submit" class="del">%s</button></form></td></tr>`,
			html.EscapeString(b.Filename), html.EscapeString(b.Kind),
			float64(b.SizeBytes)/1024.0,
			html.EscapeString(b.Note), html.EscapeString(b.CreatedAt),
			html.EscapeString(base), html.EscapeString(b.ID), tr("native.backup.download", "Download"),
			html.EscapeString(base), csrf, html.EscapeString(b.ID), tr("native.backup.delete", "Delete"),
		))
	}
	if len(list) == 0 {
		localRows.WriteString(`<tr><td colspan="5" style="color:#64748b">` + tr("native.backup.empty", "No local backups yet.") + `</td></tr>`)
	}

	// Remote S3 table section.
	var remoteSection strings.Builder
	if s3Ready {
		remoteSection.WriteString(`<section class="card"><h3>Remote S3 / R2 Backups <code>` + html.EscapeString(s3Cfg.Bucket+"/"+rs.S3Prefix) + `</code></h3>`)
		if remoteListErr != "" {
			remoteSection.WriteString(`<div class="err">Failed to list S3 backups: ` + html.EscapeString(remoteListErr) + `</div>`)
		} else {
			remoteSection.WriteString(`<table><thead><tr><th>S3 Key</th><th>Size</th><th>Modified (UTC)</th><th>Actions</th></tr></thead><tbody>`)
			if len(remoteList) == 0 {
				remoteSection.WriteString(`<tr><td colspan="4" style="color:#64748b">No backups in S3 yet.</td></tr>`)
			}
			for _, o := range remoteList {
				qKey := url.QueryEscape(o.Key)
				remoteSection.WriteString(fmt.Sprintf(
					`<tr><td><code>%s</code></td><td>%.1f KB</td><td>%s</td><td class="act">`+
						`<a class="btn sm" href="%s/remote/download?key=%s">Download</a> `+
						`<form method="post" action="%s/remote/delete" style="display:inline;margin:0">`+
						`<input type="hidden" name="_csrf_token" value="%s">`+
						`<input type="hidden" name="key" value="%s">`+
						`<button type="submit" class="del">Delete</button></form></td></tr>`,
					html.EscapeString(o.Key), float64(o.Size)/1024.0, o.LastModified.UTC().Format(time.RFC3339),
					html.EscapeString(base), qKey,
					html.EscapeString(base), csrf, html.EscapeString(o.Key),
				))
			}
			remoteSection.WriteString(`</tbody></table>`)
		}
		remoteSection.WriteString(`</section>`)
	}

	s3UploadBtn := ""
	if s3Ready {
		s3UploadBtn = `<button type="submit" name="action" value="s3" class="sec">Upload to S3 / R2</button>`
	}

	secretPlaceholder := ""
	if rs.CustomS3.SecretKey != "" {
		secretPlaceholder = "Leave blank to keep existing secret key"
	}

	schedStatus := ""
	if rs.LastScheduledAt != "" {
		schedStatus = `<p class="hint">Last scheduled run: <code>` + html.EscapeString(rs.LastScheduledAt) + `</code>`
		if rs.LastError != "" {
			schedStatus += ` — <span style="color:#b91c1c">Error: ` + html.EscapeString(rs.LastError) + `</span>`
		}
		schedStatus += `</p>`
	}

	sel := func(cur, want string) string {
		if cur == want {
			return " selected"
		}
		return ""
	}
	chk := func(v bool) string {
		if v {
			return " checked"
		}
		return ""
	}

	var hourOpts strings.Builder
	for h := 0; h < 24; h++ {
		s := ""
		if h == rs.ScheduleHourUTC {
			s = " selected"
		}
		hourOpts.WriteString(fmt.Sprintf(`<option value="%d"%s>%02d:00 UTC</option>`, h, s, h))
	}
	weekdays := []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	var dayOpts strings.Builder
	for i, name := range weekdays {
		s := ""
		if i == rs.ScheduleWeekday {
			s = " selected"
		}
		dayOpts.WriteString(fmt.Sprintf(`<option value="%d"%s>%s</option>`, i, s, name))
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	if _, wErr := fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><style>
body{font-family:system-ui,-apple-system,sans-serif;margin:0;padding:24px;color:#0f172a;background:#f8fafc}
h2{margin:0 0 16px;font-size:20px}h3{margin:0 0 12px;font-size:15px}
.card{background:#fff;border:1px solid #e2e8f0;border-radius:10px;padding:18px 20px;margin-bottom:18px}
.grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(260px,1fr));gap:8px;margin-bottom:12px}
label.chk{display:block;border:1px solid #e2e8f0;border-radius:8px;padding:8px 10px;font-size:13px;cursor:pointer;background:#fff}
label.chk .desc{display:block;font-size:11px;color:#64748b;margin-top:2px}
label.chk-inline{display:inline-flex;align-items:center;gap:4px;margin:4px 12px 4px 0;font-size:13px}
label.field{display:block;font-size:13px;font-weight:600;margin:10px 0 4px}
input[type=text],input[type=url],input[type=password],input[type=number],select{padding:8px 10px;border:1px solid #cbd5e1;border-radius:6px;font-size:13px;width:100%%;max-width:420px;box-sizing:border-box}
.row{display:flex;flex-wrap:wrap;gap:10px;align-items:center;margin-top:12px}
button,.btn{background:#0f172a;color:#fff;border:0;padding:8px 14px;border-radius:6px;cursor:pointer;font-size:13px;text-decoration:none;display:inline-block}
button.sec{background:#2563eb}button.muted{background:#475569}button.del{background:#ef4444;padding:5px 10px;font-size:12px}.btn.sm{padding:5px 10px;font-size:12px}
.warn-box{background:#fffbeb;border:1px solid #fcd34d;color:#92400e;padding:10px 12px;border-radius:8px;font-size:12px;margin:10px 0}
.badge{display:inline-block;background:#dbeafe;color:#1d4ed8;font-size:10px;padding:1px 6px;border-radius:999px;margin-left:4px}
.ok{background:#dcfce7;color:#166534;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
.err{background:#fee2e2;color:#991b1b;padding:10px 12px;border-radius:6px;margin-bottom:14px;font-size:13px}
.hint{font-size:12px;color:#64748b;margin:4px 0 0}.sub{font-size:11px;color:#64748b;margin-top:2px}
table{width:100%%;border-collapse:collapse;font-size:13px}th,td{padding:9px 10px;border-bottom:1px solid #e2e8f0;text-align:left;vertical-align:top}
td.act{white-space:nowrap}
</style></head><body><h2>%s</h2>%s

<section class="card">
<h3>Create Portable Backup (.zip)</h3>
<p class="hint">Portable backups work across SQLite, MySQL, PostgreSQL, and libSQL, and can be restored from the Install Wizard or CLI.</p>
<form method="post" action="%s/create">
<input type="hidden" name="_csrf_token" value="%s">
<div class="grid">%s</div>
<label class="chk-inline"><input type="checkbox" name="exclude_bundled" value="1" checked> Exclude bundled default themes, plugins &amp; embeds</label>
<div class="warn-box">
<label style="cursor:pointer"><input type="checkbox" name="include_secrets" value="1"> <strong>Include secrets (APP_KEY, SMTP password, 2FA &amp; external credentials) — Direct ZIP Download ONLY</strong></label>
<div style="margin-top:4px">Secrets are never uploaded to S3 or saved to the server backups folder. Store downloaded secret-bearing archives securely.</div>
</div>
<div class="row">
<input type="text" name="note" placeholder="%s" style="max-width:280px">
<button type="submit" name="action" value="download">Download ZIP Now</button>
<button type="submit" name="action" value="local" class="muted">Save Locally</button>
%s
</div>
</form>
</section>

<section class="card">
<h3>S3 / R2 Offsite Storage &amp; Scheduled Backups</h3>
%s
<form method="post" action="%s/settings">
<input type="hidden" name="_csrf_token" value="%s">
<label class="field">S3 Destination</label>
<select name="s3_mode">
<option value="off"%s>Disabled (local only)</option>
<option value="cloud-storage"%s>Reuse Cloud Storage plugin S3 settings</option>
<option value="custom"%s>Custom S3 / R2 bucket for backups</option>
</select>
<label class="field">S3 Backup Prefix (auto-generated with date + random suffix if blank)</label>
<input type="text" name="s3_prefix" value="%s" placeholder="e.g. backups/20261222-a1b2c3d4e5f6">

<details style="margin-top:10px"%s><summary style="cursor:pointer;font-size:13px;font-weight:600">Custom S3 / R2 Credentials</summary>
<label class="field">Endpoint URL</label><input type="url" name="s3_endpoint" value="%s" placeholder="https://&lt;account&gt;.r2.cloudflarestorage.com">
<label class="field">Region</label><input type="text" name="s3_region" value="%s" placeholder="auto">
<label class="field">Bucket</label><input type="text" name="s3_bucket" value="%s">
<label class="field">Access Key ID</label><input type="text" name="s3_access_key" value="%s">
<label class="field">Secret Access Key</label><input type="password" name="s3_secret_key" value="" placeholder="%s" autocomplete="new-password">
<label class="chk-inline" style="margin-top:8px"><input type="checkbox" name="s3_path_style" value="1"%s> Use Path-Style URLs (recommended for R2 / MinIO)</label>
</details>

<hr style="border:0;border-top:1px solid #e2e8f0;margin:16px 0">
<label class="field">Automatic Schedule (secrets are always excluded from scheduled runs)</label>
<div class="row" style="margin-top:4px">
<select name="schedule" style="max-width:160px">
<option value="off"%s>Disabled</option>
<option value="daily"%s>Daily</option>
<option value="weekly"%s>Weekly</option>
</select>
<select name="schedule_weekday" style="max-width:140px">%s</select>
<select name="schedule_hour_utc" style="max-width:140px">%s</select>
</div>
<label class="field">Scheduled Components</label>
<div>%s</div>
<div class="row">
<div><label class="field" style="margin-top:0">Local Retention (0 = delete after S3 upload)</label><input type="number" name="local_retention" min="0" max="1000" value="%d" style="max-width:160px"></div>
<div><label class="field" style="margin-top:0">S3 Retention (0 = unlimited)</label><input type="number" name="remote_retention" min="0" max="1000" value="%d" style="max-width:160px"></div>
</div>
<label class="chk-inline" style="margin-top:10px"><input type="checkbox" name="notify_on_failure" value="1"%s> Email admin when a scheduled backup fails</label>
<div class="row">
<button type="submit">Save S3 &amp; Schedule Settings</button>
</div>
</form>
<form method="post" action="%s/test-s3" style="margin-top:10px">
<input type="hidden" name="_csrf_token" value="%s">
<button type="submit" class="muted">Test S3 Connection</button>
</form>
</section>

<section class="card">
<h3>Local Backups</h3>
<table><thead><tr><th>Archive</th><th>Size</th><th>Note</th><th>Created</th><th>Actions</th></tr></thead><tbody>%s</tbody></table>
</section>

%s
</body></html>`,
		tr("native.backup.title", "Site Backups"),
		banner,
		html.EscapeString(base),
		csrf,
		compChecks.String(),
		tr("native.backup.note_hint", "Optional note (e.g. before upgrade)"),
		s3UploadBtn,
		schedStatus,
		html.EscapeString(base),
		csrf,
		sel(rs.S3Mode, backup.S3ModeOff),
		sel(rs.S3Mode, backup.S3ModeReuseCloudStorage),
		sel(rs.S3Mode, backup.S3ModeCustom),
		html.EscapeString(rs.S3Prefix),
		func() string {
			if rs.S3Mode == backup.S3ModeCustom {
				return " open"
			}
			return ""
		}(),
		html.EscapeString(rs.CustomS3.Endpoint),
		html.EscapeString(rs.CustomS3.Region),
		html.EscapeString(rs.CustomS3.Bucket),
		html.EscapeString(rs.CustomS3.AccessKey),
		html.EscapeString(secretPlaceholder),
		chk(rs.CustomS3.PathStyle),
		sel(rs.Schedule, "off"),
		sel(rs.Schedule, "daily"),
		sel(rs.Schedule, "weekly"),
		dayOpts.String(),
		hourOpts.String(),
		schedChecks.String(),
		rs.LocalRetention,
		rs.RemoteRetention,
		chk(rs.NotifyOnFailure),
		html.EscapeString(base),
		csrf,
		localRows.String(),
		remoteSection.String(),
	); wErr != nil {
		slog.Debug("write backup index response", "err", wErr)
	}
}

// ParseBackupFormComponents parses a comma/multi-value backup component form field, falling back to defaults.
func ParseBackupFormComponents(r *http.Request, fieldName string) []backup.Component {
	rawVals := r.Form[fieldName]
	if len(rawVals) == 0 {
		return backup.DefaultComponents()
	}
	parsed, err := backup.ParseComponents(strings.Join(rawVals, ","))
	if err != nil {
		return backup.DefaultComponents()
	}
	return parsed
}

func (p *BackupPlugin) handleCreate(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/backup/_frame/")
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, base, "err", "Invalid form data")
		return
	}
	action := strings.ToLower(strings.TrimSpace(r.FormValue("action")))
	if action == "" {
		action = "local"
	}
	comps := ParseBackupFormComponents(r, "components")
	includeSecrets := r.FormValue("include_secrets") == "1"
	excludeBundled := r.FormValue("exclude_bundled") == "1" || len(r.Form["components"]) == 0
	note := strings.TrimSpace(r.FormValue("note"))

	// Secrets are permitted ONLY on direct ZIP downloads, never on server-stored or S3 backups.
	if action == "download" {
		if includeSecrets && !backup.HasComponent(comps, backup.ComponentSecrets) {
			comps = append(comps, backup.ComponentSecrets)
		}
		tmpFile := filepath.Join(os.TempDir(), "typedock-dl-"+core.NewID()+".zip")
		res, err := backup.Create(r.Context(), p.ctx.Config, p.ctx.DB, backup.CreateOptions{
			Components:     comps,
			Note:           note,
			OutputPath:     tmpFile,
			ExcludeBundled: excludeBundled,
		})
		if err != nil {
			redirectWithMsg(w, r, base, "err", err.Error())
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

	// Strip secrets for server-side / S3 actions.
	var safeComps []backup.Component
	for _, c := range comps {
		if c != backup.ComponentSecrets {
			safeComps = append(safeComps, c)
		}
	}
	if len(safeComps) == 0 {
		safeComps = backup.DefaultComponents()
	}

	rec, err := p.CreateBackupWithOptions(r.Context(), backup.CreateOptions{
		Components:     safeComps,
		Note:           note,
		ExcludeBundled: excludeBundled,
	})
	if err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}

	if action == "s3" {
		rs := backup.LoadRemoteSettings(p.ctx.Site)
		prefix := backup.EnsurePrefix(p.ctx.Site, &rs, time.Now().UTC())
		s3Cfg, err := backup.ResolveS3Config(p.ctx.Site, rs)
		if err != nil {
			redirectWithMsg(w, r, base, "err", err.Error())
			return
		}
		client, err := backup.NewS3Client(s3Cfg, p.TestHTTPClient)
		if err != nil {
			redirectWithMsg(w, r, base, "err", err.Error())
			return
		}
		localPath := filepath.Join(p.ctx.Config.BackupsDir(), rec.Filename)
		s3Key, err := backup.UploadToS3(r.Context(), client, prefix, localPath)
		if err != nil {
			redirectWithMsg(w, r, base, "err", "S3 upload failed: "+err.Error())
			return
		}
		if rs.LocalRetention == 0 {
			if delErr := p.DeleteBackup(rec.ID); delErr != nil {
				slog.Warn("remove local backup after S3 upload failed", "id", rec.ID, "err", delErr)
			}
		}
		redirectWithMsg(w, r, base, "msg", "Uploaded to S3: "+s3Key)
		return
	}

	redirectWithMsg(w, r, base, "msg", "Created "+rec.Filename)
}

func (p *BackupPlugin) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/backup/_frame/")
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, base, "err", "Invalid form data")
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
	hour := ParseFormIntDefault(r.FormValue("schedule_hour_utc"), 3)
	weekday := ParseFormIntDefault(r.FormValue("schedule_weekday"), 0)
	localRet := ParseFormIntDefault(r.FormValue("local_retention"), 3)
	remoteRet := ParseFormIntDefault(r.FormValue("remote_retention"), 14)
	if s3Mode == backup.S3ModeOff && localRet < 1 {
		redirectWithMsg(w, r, base, "err", "Local retention must be at least 1 when S3 offsite storage is disabled.")
		return
	}

	schedComps := ParseBackupFormComponents(r, "schedule_components")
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
		{"plugin.backup.s3_path_style", BoolFlagStr(r.FormValue("s3_path_style") == "1")},
		{"plugin.backup.schedule", sched},
		{"plugin.backup.schedule_hour_utc", hour},
		{"plugin.backup.schedule_weekday", weekday},
		{"plugin.backup.schedule_components", strings.Join(safeSched, ",")},
		{"plugin.backup.local_retention", localRet},
		{"plugin.backup.remote_retention", remoteRet},
		{"plugin.backup.notify_on_failure", BoolFlagStr(r.FormValue("notify_on_failure") == "1")},
	}
	for _, item := range sets {
		if err := p.ctx.Site.Set(item.k, item.v, "plugin:backup"); err != nil {
			redirectWithMsg(w, r, base, "err", "Failed to save settings: "+err.Error())
			return
		}
	}
	if sec := strings.TrimSpace(r.FormValue("s3_secret_key")); sec != "" {
		if err := p.ctx.Site.Set("plugin.backup.s3_secret_key", sec, "plugin:backup"); err != nil {
			redirectWithMsg(w, r, base, "err", "Failed to save S3 secret key: "+err.Error())
			return
		}
	}
	redirectWithMsg(w, r, base, "msg", "Backup settings saved")
}

func (p *BackupPlugin) handleTestS3(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/backup/_frame/")
	rs := backup.LoadRemoteSettings(p.ctx.Site)
	s3Cfg, err := backup.ResolveS3Config(p.ctx.Site, rs)
	if err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}
	client, err := backup.NewS3Client(s3Cfg, p.TestHTTPClient)
	if err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}
	if err := client.TestConnection(); err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}
	redirectWithMsg(w, r, base, "msg", "S3 bucket connection succeeded")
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
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeFile(w, r, fullPath)
}

func (p *BackupPlugin) handleDelete(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/backup/_frame/")
	if err := p.DeleteBackup(strings.TrimSpace(r.FormValue("id"))); err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}
	redirectWithMsg(w, r, base, "msg", "Backup deleted")
}

// ValidateRemoteKey checks that key is safely scoped under rs.S3Prefix.
func (p *BackupPlugin) ValidateRemoteKey(rs backup.RemoteSettings, key string) (string, error) {
	return p.validateRemoteKey(rs, key)
}

func (p *BackupPlugin) validateRemoteKey(rs backup.RemoteSettings, key string) (string, error) {
	key = strings.TrimLeft(strings.TrimSpace(key), "/")
	prefix := s3client.NormalizePrefix(rs.S3Prefix)
	if key == "" || prefix == "" || !strings.HasPrefix(key, prefix+"/") || strings.Contains(key, "..") {
		return "", errors.New("invalid remote backup key")
	}
	return key, nil
}

func (p *BackupPlugin) handleRemoteDownload(w http.ResponseWriter, r *http.Request) {
	rs := backup.LoadRemoteSettings(p.ctx.Site)
	key, err := p.validateRemoteKey(rs, r.URL.Query().Get("key"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s3Cfg, err := backup.ResolveS3Config(p.ctx.Site, rs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	client, err := backup.NewS3Client(s3Cfg, p.TestHTTPClient)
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

func (p *BackupPlugin) handleRemoteDelete(w http.ResponseWriter, r *http.Request) {
	base := core.URL(r.Context(), "/admin/plugins/backup/_frame/")
	rs := backup.LoadRemoteSettings(p.ctx.Site)
	key, err := p.validateRemoteKey(rs, r.FormValue("key"))
	if err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}
	s3Cfg, err := backup.ResolveS3Config(p.ctx.Site, rs)
	if err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}
	client, err := backup.NewS3Client(s3Cfg, p.TestHTTPClient)
	if err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}
	if err := client.DeleteObjectContext(r.Context(), key); err != nil {
		redirectWithMsg(w, r, base, "err", err.Error())
		return
	}
	redirectWithMsg(w, r, base, "msg", "Remote S3 backup deleted")
}

// BoolFlagStr converts a boolean flag to the "1"/"0" site_options string convention.
func BoolFlagStr(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

// ParseFormIntDefault parses a trimmed integer form value or returns def.
func ParseFormIntDefault(raw string, def int) int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return def
	}
	return v
}
