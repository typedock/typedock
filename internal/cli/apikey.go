package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os/user"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/auth"
	"github.com/typedock/typedock/internal/core"
)

type apiKeyCreateOutput struct {
	ID               string   `json:"id"`
	Key              string   `json:"key,omitempty"`
	KeyFile          string   `json:"key_file,omitempty"`
	KeyPrefix        string   `json:"key_prefix"`
	Name             string   `json:"name"`
	ServiceAccountID string   `json:"service_account_id"`
	Scopes           []string `json:"scopes"`
	Purpose          string   `json:"purpose"`
	CreatedBy        string   `json:"created_by"`
	ExpiresAt        string   `json:"expires_at"`
	CreatedAt        string   `json:"created_at"`
}

type apiKeyListItem struct {
	ID             string   `json:"id"`
	UserID         string   `json:"user_id"`
	OwnerName      string   `json:"owner_name,omitempty"`
	ServiceAccount bool     `json:"service_account"`
	Name           string   `json:"name"`
	KeyPrefix      string   `json:"key_prefix"`
	Scopes         []string `json:"scopes"`
	Purpose        string   `json:"purpose,omitempty"`
	CreatedBy      string   `json:"created_by,omitempty"`
	ExpiresAt      string   `json:"expires_at,omitempty"`
	Expired        bool     `json:"expired"`
	LastUsedAt     string   `json:"last_used_at,omitempty"`
	CreatedAt      string   `json:"created_at"`
}

// RunAPIKey executes `-cli apikey <create|list|revoke> ...`.
func RunAPIKey(args []string, authSvc *auth.Service, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: typedock -cli apikey <create|list|revoke> [flags]")
	}
	sub := strings.TrimSpace(args[0])
	subArgs := args[1:]
	switch sub {
	case "create":
		return runAPIKeyCreate(subArgs, authSvc, stdout, stderr)
	case "list":
		return runAPIKeyList(subArgs, authSvc, stdout, stderr)
	case "revoke":
		return runAPIKeyRevoke(subArgs, authSvc, stdout, stderr)
	default:
		return fmt.Errorf("unknown apikey subcommand %q (supported: create, list, revoke)", sub)
	}
}

func runAPIKeyCreate(args []string, authSvc *auth.Service, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("apikey create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		name      = fs.String("name", "", "Service account / API key name (required)")
		scopesRaw = fs.String("scopes", "", "Comma-separated permission scopes (required)")
		expires   = fs.String("expires", "", "Expiry duration or timestamp, e.g. 90d, 24h, 2027-01-01 (required)")
		purpose   = fs.String("purpose", "", "Purpose of this API key (defaults to 'service account: <name>')")
		createdBy = fs.String("created-by", "", "Creator identifier (defaults to cli:<os-user>)")
		outFile   = fs.String("out", "", "Write plaintext API key JSON to a 0600 file and omit plaintext from stdout")
		asJSON    = fs.Bool("json", false, "Output JSON")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	purposeSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "purpose" {
			purposeSet = true
		}
	})

	trimmedName := strings.TrimSpace(*name)
	if trimmedName == "" {
		return errors.New("-name is required")
	}
	scopes := ParseScopeList(*scopesRaw)
	if len(scopes) == 0 {
		return fmt.Errorf("-scopes is required (valid scopes: %s)", strings.Join(auth.ValidScopes(), ", "))
	}
	expTime, err := auth.ParseExpiry(*expires)
	if err != nil {
		return err
	}

	resolvedPurpose := strings.TrimSpace(*purpose)
	if !purposeSet {
		resolvedPurpose = "service account: " + trimmedName
	} else if resolvedPurpose == "" {
		return errors.New("-purpose cannot be empty")
	}

	resolvedCreator := strings.TrimSpace(*createdBy)
	if resolvedCreator == "" {
		resolvedCreator = defaultCLICreator()
	}

	targetFile := strings.TrimSpace(*outFile)
	if targetFile != "" {
		if err := rejectSymlink(targetFile); err != nil {
			return err
		}
	}

	sa, err := authSvc.FindOrCreateServiceAccount(trimmedName)
	if err != nil {
		return err
	}

	plainKey, keyRec, err := authSvc.CreateAPIKeyWithOptions(auth.APIKeyCreateOptions{
		UserID:          sa.ID,
		Name:            trimmedName,
		Permissions:     scopes,
		Purpose:         resolvedPurpose,
		CreatedBy:       resolvedCreator,
		ExpiresAt:       core.FormatTime(expTime),
		RequireScopes:   true,
		RequireMetadata: true,
		ValidateScopes:  true,
	})
	if err != nil {
		return err
	}

	out := apiKeyCreateOutput{
		ID:               keyRec.ID,
		Key:              plainKey,
		KeyPrefix:        keyRec.KeyPrefix,
		Name:             keyRec.Name,
		ServiceAccountID: sa.ID,
		Scopes:           keyRec.Permissions,
		Purpose:          keyRec.Purpose,
		CreatedBy:        keyRec.CreatedBy,
		ExpiresAt:        keyRec.ExpiresAt,
		CreatedAt:        keyRec.CreatedAt,
	}

	if targetFile != "" {
		if err := WritePrivateJSONFile(targetFile, out); err != nil {
			revokeErr := authSvc.RevokeAPIKey(keyRec.ID, "")
			return errors.Join(fmt.Errorf("write api key file %q: %w", targetFile, err), revokeErr)
		}
		out.Key = ""
		out.KeyFile = targetFile
		if *asJSON {
			return WriteJSON(stdout, out)
		}
		_, err = fmt.Fprintf(stdout,
			"Created API key (written to 0600 file; plaintext omitted from stdout):\n  id:         %s\n  name:       %s\n  key_prefix: %s\n  key_file:   %s\n  scopes:     %s\n  purpose:    %s\n  created_by: %s\n  expires_at: %s\n",
			out.ID, out.Name, out.KeyPrefix, out.KeyFile, strings.Join(out.Scopes, ","), out.Purpose, out.CreatedBy, out.ExpiresAt,
		)
		return err
	}

	if *asJSON {
		return WriteJSON(stdout, out)
	}
	_, err = fmt.Fprintf(stdout,
		"Created API key (save now, plaintext shown once):\n  id:         %s\n  name:       %s\n  key:        %s\n  scopes:     %s\n  purpose:    %s\n  created_by: %s\n  expires_at: %s\n",
		out.ID, out.Name, out.Key, strings.Join(out.Scopes, ","), out.Purpose, out.CreatedBy, out.ExpiresAt,
	)
	return err
}

func runAPIKeyList(args []string, authSvc *auth.Service, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("apikey list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "Output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	keys, err := authSvc.ListAPIKeys("")
	if err != nil {
		return err
	}
	users, err := authSvc.ListUsers()
	if err != nil {
		return err
	}
	userByID := make(map[string]*auth.User, len(users))
	for _, u := range users {
		userByID[u.ID] = u
	}

	now := time.Now().UTC()
	items := make([]apiKeyListItem, 0, len(keys))
	for _, k := range keys {
		item := apiKeyListItem{
			ID:         k.ID,
			UserID:     k.UserID,
			Name:       k.Name,
			KeyPrefix:  k.KeyPrefix,
			Scopes:     k.Permissions,
			Purpose:    k.Purpose,
			CreatedBy:  k.CreatedBy,
			ExpiresAt:  k.ExpiresAt,
			LastUsedAt: k.LastUsedAt,
			CreatedAt:  k.CreatedAt,
		}
		if item.Scopes == nil {
			item.Scopes = []string{}
		}
		if owner := userByID[k.UserID]; owner != nil {
			item.OwnerName = owner.EffectiveName()
			item.ServiceAccount = owner.IsServiceAccount()
		}
		if k.ExpiresAt != "" {
			if exp, perr := core.ParseTime(k.ExpiresAt); perr != nil || now.After(exp) {
				item.Expired = true
			}
		}
		items = append(items, item)
	}

	if *asJSON {
		return WriteJSON(stdout, map[string]any{"keys": items})
	}
	if len(items) == 0 {
		_, err = fmt.Fprintln(stdout, "No API keys found.")
		return err
	}
	for _, it := range items {
		kind := "human"
		if it.ServiceAccount {
			kind = "service"
		}
		expLabel := it.ExpiresAt
		if expLabel == "" {
			expLabel = "never"
		} else if it.Expired {
			expLabel += " (EXPIRED)"
		}
		if _, err := fmt.Fprintf(stdout, "%s  %s...  [%s]  name=%q  scopes=%s  expires=%s\n",
			it.ID, it.KeyPrefix, kind, it.Name, strings.Join(it.Scopes, ","), expLabel,
		); err != nil {
			return err
		}
	}
	return nil
}

func runAPIKeyRevoke(args []string, authSvc *auth.Service, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("apikey revoke", flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("id", "", "API key ID to revoke (required)")
	asJSON := fs.Bool("json", false, "Output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	targetID := strings.TrimSpace(*id)
	if targetID == "" {
		return errors.New("-id is required")
	}
	if _, err := authSvc.GetAPIKeyByID(targetID); err != nil {
		return err
	}
	if err := authSvc.RevokeAPIKey(targetID, ""); err != nil {
		return err
	}
	if *asJSON {
		return WriteJSON(stdout, map[string]any{"revoked": true, "id": targetID})
	}
	_, err := fmt.Fprintf(stdout, "Revoked API key %s\n", targetID)
	return err
}

// ParseScopeList splits a comma-separated scope list, trimming whitespace and dropping empties.
func ParseScopeList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func defaultCLICreator() string {
	if u, err := user.Current(); err == nil && strings.TrimSpace(u.Username) != "" {
		return "cli:" + strings.TrimSpace(u.Username)
	}
	return "cli"
}
