package backup

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/content"
	"github.com/typedock/typedock/internal/s3client"
)

const (
	// S3ModeOff stores backups locally only.
	S3ModeOff = "off"
	// S3ModeReuseCloudStorage shares endpoint/bucket/credentials with the cloud-storage plugin.
	S3ModeReuseCloudStorage = "cloud-storage"
	// S3ModeCustom uses dedicated backup-only S3/R2 credentials.
	S3ModeCustom = "custom"
	// ScheduledRetryCooldown is the minimum wait before retrying a failed scheduled backup slot.
	ScheduledRetryCooldown = 15 * time.Minute
)

var managedBackupFilenameRe = regexp.MustCompile(`^typedock-backup-\d{8}-\d{6}-[0-9a-f]{8,}\.zip$`)

// IsManagedBackupFilename reports whether name matches TypeDock's generated backup archive naming pattern.
// Retention pruning only deletes managed archives so user-uploaded or unrelated ZIP files are never removed.
func IsManagedBackupFilename(name string) bool {
	base := filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), `\`, "/"))
	return managedBackupFilenameRe.MatchString(base)
}

// RemoteSettings holds S3 remote backup and scheduling preferences persisted in site_options.
type RemoteSettings struct {
	S3Mode             string
	S3Prefix           string
	CustomS3           s3client.Config
	Schedule           string // "off", "daily", "weekly"
	ScheduleHourUTC    int    // 0-23
	ScheduleWeekday    int    // 0=Sunday .. 6=Saturday (for weekly)
	ScheduleComponents []Component
	LocalRetention     int // 0 = delete local immediately after confirmed S3 upload
	RemoteRetention    int // 0 = unlimited
	NotifyOnFailure    bool
	LastScheduledAt    string // timestamp of last SUCCESSFUL scheduled backup
	LastAttemptAt      string // timestamp of last ATTEMPTED scheduled backup
	LastError          string
}

// LoadRemoteSettings reads backup remote & schedule settings from site_options.
func LoadRemoteSettings(site *content.SiteService) RemoteSettings {
	rs := RemoteSettings{
		S3Mode:             S3ModeOff,
		Schedule:           "off",
		ScheduleHourUTC:    3,
		ScheduleWeekday:    0,
		ScheduleComponents: DefaultComponents(),
		LocalRetention:     3,
		RemoteRetention:    14,
		NotifyOnFailure:    true,
	}
	if site == nil {
		return rs
	}
	if v := strings.TrimSpace(site.GetString("plugin.backup.s3_mode", "")); v != "" {
		rs.S3Mode = v
	}
	rs.S3Prefix = s3client.NormalizePrefix(site.GetString("plugin.backup.s3_prefix", ""))
	rs.CustomS3 = s3client.Config{
		Endpoint:  site.GetString("plugin.backup.s3_endpoint", ""),
		Region:    site.GetString("plugin.backup.s3_region", "auto"),
		Bucket:    site.GetString("plugin.backup.s3_bucket", ""),
		AccessKey: site.GetString("plugin.backup.s3_access_key", ""),
		SecretKey: site.GetString("plugin.backup.s3_secret_key", ""),
		PathStyle: site.GetString("plugin.backup.s3_path_style", "1") == "1",
	}
	if v := strings.TrimSpace(site.GetString("plugin.backup.schedule", "")); v != "" {
		rs.Schedule = v
	}
	rs.ScheduleHourUTC = clampInt(site.GetInt("plugin.backup.schedule_hour_utc", 3), 0, 23)
	rs.ScheduleWeekday = clampInt(site.GetInt("plugin.backup.schedule_weekday", 0), 0, 6)
	if rawComps := strings.TrimSpace(site.GetString("plugin.backup.schedule_components", "")); rawComps != "" {
		if parsed, err := ParseComponents(rawComps); err == nil {
			// Automated schedules never include secrets by default.
			var safe []Component
			for _, c := range parsed {
				if c != ComponentSecrets {
					safe = append(safe, c)
				}
			}
			if len(safe) > 0 {
				rs.ScheduleComponents = safe
			}
		}
	}
	rs.LocalRetention = clampInt(site.GetInt("plugin.backup.local_retention", 3), 0, 1000)
	rs.RemoteRetention = clampInt(site.GetInt("plugin.backup.remote_retention", 14), 0, 1000)
	rs.NotifyOnFailure = site.GetString("plugin.backup.notify_on_failure", "1") == "1"
	rs.LastScheduledAt = strings.TrimSpace(site.GetString("plugin.backup.last_scheduled_at", ""))
	rs.LastAttemptAt = strings.TrimSpace(site.GetString("plugin.backup.last_attempt_at", ""))
	rs.LastError = strings.TrimSpace(site.GetString("plugin.backup.last_error", ""))
	return rs
}

// ResolveS3Config resolves the effective S3 configuration based on S3Mode and ensures a prefix is populated.
func ResolveS3Config(site *content.SiteService, rs RemoteSettings) (s3client.Config, error) {
	switch rs.S3Mode {
	case S3ModeReuseCloudStorage:
		if site == nil {
			return s3client.Config{}, errors.New("site options unavailable for cloud-storage S3 reuse")
		}
		cfg := s3client.Config{
			Endpoint:  site.GetString("plugin.cloud-storage.endpoint", ""),
			Region:    site.GetString("plugin.cloud-storage.region", "auto"),
			Bucket:    site.GetString("plugin.cloud-storage.bucket", ""),
			AccessKey: site.GetString("plugin.cloud-storage.access_key", ""),
			SecretKey: site.GetString("plugin.cloud-storage.secret_key", ""),
			PathStyle: site.GetString("plugin.cloud-storage.path_style", "1") == "1",
			Prefix:    s3client.NormalizePrefix(rs.S3Prefix),
		}
		if !cfg.IsConfigured() {
			return s3client.Config{}, errors.New("cloud-storage S3 settings are incomplete")
		}
		return cfg, nil
	case S3ModeCustom:
		cfg := rs.CustomS3
		cfg.Prefix = s3client.NormalizePrefix(rs.S3Prefix)
		if !cfg.IsConfigured() {
			return s3client.Config{}, errors.New("custom backup S3 settings are incomplete")
		}
		return cfg, nil
	default:
		return s3client.Config{}, errors.New("S3 remote backup is disabled")
	}
}

// EnsurePrefix returns rs.S3Prefix if already set, otherwise generates and persists a new date-random prefix.
func EnsurePrefix(site *content.SiteService, rs *RemoteSettings, now time.Time) string {
	if p := s3client.NormalizePrefix(rs.S3Prefix); p != "" {
		rs.S3Prefix = p
		return p
	}
	p := GenerateS3BackupPrefix(now)
	rs.S3Prefix = p
	if site != nil {
		if err := site.Set("plugin.backup.s3_prefix", p, "plugin:backup"); err != nil {
			slog.Warn("persist generated backup s3 prefix failed", "prefix", p, "err", err)
		}
	}
	return p
}

// NewS3Client builds an S3 client with optional HTTP client override (for tests).
func NewS3Client(cfg s3client.Config, httpClient *http.Client) (*s3client.Client, error) {
	c := s3client.New(cfg)
	if _, err := c.ObjectURL(""); err != nil {
		return nil, err
	}
	if httpClient != nil {
		c.HTTPClient = httpClient
	}
	return c, nil
}

// UploadToS3 uploads localZipPath under the configured prefix and returns the full S3 object key.
func UploadToS3(ctx context.Context, client *s3client.Client, prefix, localZipPath string) (string, error) {
	key := s3client.JoinKey(prefix, filepath.Base(localZipPath))
	if err := client.PutFile(ctx, key, "application/zip", localZipPath); err != nil {
		return "", err
	}
	return key, nil
}

// ListRemoteBackups lists backup ZIP archives under prefix, newest first.
func ListRemoteBackups(ctx context.Context, client *s3client.Client, prefix string) ([]s3client.ObjectInfo, error) {
	objs, err := client.ListObjects(ctx, prefix)
	if err != nil {
		return nil, err
	}
	var zips []s3client.ObjectInfo
	for _, o := range objs {
		if strings.HasSuffix(strings.ToLower(o.Key), ".zip") {
			zips = append(zips, o)
		}
	}
	sort.Slice(zips, func(i, j int) bool {
		if !zips[i].LastModified.Equal(zips[j].LastModified) {
			return zips[i].LastModified.After(zips[j].LastModified)
		}
		return zips[i].Key > zips[j].Key
	})
	return zips, nil
}

// PruneRemoteBackups removes the oldest managed TypeDock backup archives in S3 beyond keepCount.
// Unrelated ZIP objects under the same prefix are never deleted.
func PruneRemoteBackups(ctx context.Context, client *s3client.Client, prefix string, keepCount int) (int, error) {
	if keepCount <= 0 {
		return 0, nil
	}
	list, err := ListRemoteBackups(ctx, client, prefix)
	if err != nil {
		return 0, err
	}
	var managed []s3client.ObjectInfo
	for _, item := range list {
		if IsManagedBackupFilename(item.Key) {
			managed = append(managed, item)
		}
	}
	if len(managed) <= keepCount {
		return 0, nil
	}
	deleted := 0
	for _, old := range managed[keepCount:] {
		if err := client.DeleteObjectContext(ctx, old.Key); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

// PruneLocalBackups removes the oldest managed TypeDock backup ZIP files in dir beyond keepCount.
// User-uploaded or unrelated ZIP files (such as manually placed recovery archives) are preserved.
func PruneLocalBackups(dir string, keepCount int) ([]string, error) {
	if keepCount < 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	type localZip struct {
		name    string
		modTime time.Time
	}
	var zips []localZip
	for _, e := range entries {
		if e.IsDir() || !IsManagedBackupFilename(e.Name()) {
			continue
		}
		fi, statErr := e.Info()
		if statErr != nil {
			continue
		}
		zips = append(zips, localZip{name: e.Name(), modTime: fi.ModTime()})
	}
	sort.Slice(zips, func(i, j int) bool {
		if !zips[i].modTime.Equal(zips[j].modTime) {
			return zips[i].modTime.After(zips[j].modTime)
		}
		return zips[i].name > zips[j].name
	})
	if len(zips) <= keepCount {
		return nil, nil
	}
	var removed []string
	for _, old := range zips[keepCount:] {
		if err := os.Remove(filepath.Join(dir, old.name)); err != nil && !os.IsNotExist(err) {
			return removed, err
		}
		removed = append(removed, old.name)
	}
	return removed, nil
}

// IsScheduleDue reports whether a scheduled backup should run at nowUTC.
// Failed attempts are retried after ScheduledRetryCooldown until a run succeeds in the current slot.
func IsScheduleDue(rs RemoteSettings, nowUTC time.Time) bool {
	nowUTC = nowUTC.UTC()
	var slot time.Time
	switch rs.Schedule {
	case "daily":
		if nowUTC.Hour() < rs.ScheduleHourUTC {
			return false
		}
		slot = time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), rs.ScheduleHourUTC, 0, 0, 0, time.UTC)
	case "weekly":
		daysSince := (int(nowUTC.Weekday()) - rs.ScheduleWeekday + 7) % 7
		slotDate := nowUTC.AddDate(0, 0, -daysSince)
		slot = time.Date(slotDate.Year(), slotDate.Month(), slotDate.Day(), rs.ScheduleHourUTC, 0, 0, 0, time.UTC)
		if nowUTC.Before(slot) {
			return false
		}
	default:
		return false
	}

	// Already succeeded in this slot -> not due.
	if rs.LastScheduledAt != "" {
		if lastSuccess, err := time.Parse(time.RFC3339, rs.LastScheduledAt); err == nil && !lastSuccess.UTC().Before(slot) {
			return false
		}
	}

	// Failed/recent attempt cooldown -> wait before retrying.
	if rs.LastAttemptAt != "" {
		if lastAttempt, err := time.Parse(time.RFC3339, rs.LastAttemptAt); err == nil {
			if nowUTC.Sub(lastAttempt.UTC()) < ScheduledRetryCooldown {
				return false
			}
		}
	}
	return true
}

func clampInt(v, minVal, maxVal int) int {
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}
