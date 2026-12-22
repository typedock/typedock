package backup

import (
	"fmt"
	"strings"
)

const (
	// FormatVersion is the current portable backup archive format version.
	FormatVersion = 1
	// ManifestFilename is the archive root manifest entry name.
	ManifestFilename = "manifest.json"
	// SecretsFilename is the optional archive entry containing APP_KEY for secret re-sealing.
	SecretsFilename = "secrets.json"
)

// FileEntry records integrity metadata for a single file inside the backup archive.
type FileEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest describes the contents and compatibility metadata of a portable backup ZIP.
type Manifest struct {
	FormatVersion   int            `json:"format_version"`
	TypeDockVersion string         `json:"typedock_version"`
	SchemaVersion   string         `json:"schema_version"`
	SourceDBDriver  string         `json:"source_db_driver"`
	AppURL          string         `json:"app_url,omitempty"`
	AppBasePath     string         `json:"app_base_path,omitempty"`
	CreatedAt       string         `json:"created_at"`
	Note            string         `json:"note,omitempty"`
	Components      []Component    `json:"components"`
	IncludesSecrets bool           `json:"includes_secrets"`
	TableCounts     map[string]int `json:"table_counts,omitempty"`
	Files           []FileEntry    `json:"files"`
}

// Validate checks basic structural validity of the manifest.
func (m *Manifest) Validate() error {
	if m == nil {
		return fmt.Errorf("missing backup manifest")
	}
	if m.FormatVersion != FormatVersion {
		return fmt.Errorf("unsupported backup format version %d (expected %d)", m.FormatVersion, FormatVersion)
	}
	if strings.TrimSpace(m.CreatedAt) == "" {
		return fmt.Errorf("backup manifest missing created_at")
	}
	if len(m.Components) == 0 {
		return fmt.Errorf("backup manifest lists no components")
	}
	return nil
}

// HasComponent reports whether the archive contains component c.
func (m *Manifest) HasComponent(c Component) bool {
	if m == nil {
		return false
	}
	return HasComponent(m.Components, c)
}

// SecretsPayload is stored in secrets.json ONLY when the backup includes ComponentSecrets.
// During restore, SourceAppKey is used to decrypt encrypted DB secrets and re-encrypt them
// under the destination instance's APP_KEY without modifying destination config files.
type SecretsPayload struct {
	SourceAppKey string `json:"source_app_key"`
}
