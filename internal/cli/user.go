package cli

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/typedock/typedock/internal/auth"
)

type userListItem struct {
	ID               string `json:"id"`
	Email            string `json:"email"`
	Name             string `json:"name"`
	Role             string `json:"role"`
	Kind             string `json:"kind"`
	TwoFactorEnabled bool   `json:"two_factor_enabled"`
	Locked           bool   `json:"locked"`
	LockedUntil      string `json:"locked_until,omitempty"`
	LoginAttempts    int    `json:"login_attempts"`
	LastLoginAt      string `json:"last_login_at,omitempty"`
}

// RunUser executes `-cli user <list|reset-password|unlock|disable-2fa> ...`.
func RunUser(args []string, authSvc *auth.Service, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: typedock -cli user <list|reset-password|unlock|disable-2fa> [flags]")
	}
	sub := strings.TrimSpace(args[0])
	subArgs := args[1:]
	switch sub {
	case "list":
		return runUserList(subArgs, authSvc, stdout, stderr)
	case "reset-password":
		return runUserResetPassword(subArgs, authSvc, stdin, stdout, stderr)
	case "unlock":
		return runUserUnlock(subArgs, authSvc, stdout, stderr)
	case "disable-2fa":
		return runUserDisable2FA(subArgs, authSvc, stdout, stderr)
	default:
		return fmt.Errorf("unknown user subcommand %q (supported: list, reset-password, unlock, disable-2fa)", sub)
	}
}

func runUserList(args []string, authSvc *auth.Service, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("user list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	includeAll := fs.Bool("all", false, "Include non-interactive service accounts")
	asJSON := fs.Bool("json", false, "Output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	users, err := authSvc.ListUsers()
	if err != nil {
		return err
	}
	items := make([]userListItem, 0, len(users))
	for _, u := range users {
		if !*includeAll && u.IsServiceAccount() {
			continue
		}
		items = append(items, userListItem{
			ID:               u.ID,
			Email:            u.Email,
			Name:             u.EffectiveName(),
			Role:             u.Role,
			Kind:             u.Kind,
			TwoFactorEnabled: u.TwoFactorEnabled,
			Locked:           auth.IsUserLocked(u),
			LockedUntil:      u.LockedUntil,
			LoginAttempts:    u.LoginAttempts,
			LastLoginAt:      u.LastLoginAt,
		})
	}

	if *asJSON {
		return WriteJSON(stdout, map[string]any{"users": items})
	}
	if len(items) == 0 {
		_, err = fmt.Fprintln(stdout, "No users found.")
		return err
	}
	for _, it := range items {
		state := "active"
		if it.Locked {
			state = "LOCKED"
		}
		tfa := "off"
		if it.TwoFactorEnabled {
			tfa = "on"
		}
		if _, err := fmt.Fprintf(stdout, "%s  %-28s  role=%-11s  2fa=%-3s  status=%s\n",
			it.ID, it.Email, it.Role, tfa, state,
		); err != nil {
			return err
		}
	}
	return nil
}

func runUserResetPassword(args []string, authSvc *auth.Service, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("user reset-password", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		email         = fs.String("email", "", "Target user email address (required)")
		password      = fs.String("password", "", "New password (min 8 chars; prefer -password-stdin or -generate to avoid shell history)")
		passwordStdin = fs.Bool("password-stdin", false, "Read new password from standard input")
		generate      = fs.Bool("generate", false, "Generate a random password and print it once")
		asJSON        = fs.Bool("json", false, "Output JSON")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	targetEmail := strings.TrimSpace(*email)
	if targetEmail == "" {
		return errors.New("-email is required")
	}

	modes := 0
	if *password != "" {
		modes++
	}
	if *passwordStdin {
		modes++
	}
	if *generate {
		modes++
	}
	if modes == 0 {
		return errors.New("specify one of -password, -password-stdin, or -generate")
	}
	if modes > 1 {
		return errors.New("-password, -password-stdin, and -generate are mutually exclusive")
	}

	u, err := authSvc.GetUserByEmail(targetEmail)
	if err != nil {
		return err
	}
	if u.IsServiceAccount() {
		return auth.ErrServiceAccountLogin
	}

	newPassword := *password
	generatedPassword := ""
	switch {
	case *passwordStdin:
		if stdin == nil {
			return errors.New("stdin is unavailable")
		}
		reader := bufio.NewReader(stdin)
		line, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("read password from stdin: %w", readErr)
		}
		newPassword = strings.TrimRight(line, "\r\n")
	case *generate:
		gen, genErr := generateRecoveryPassword()
		if genErr != nil {
			return genErr
		}
		newPassword = gen
		generatedPassword = gen
	}

	if err := auth.ValidatePassword(newPassword); err != nil {
		return err
	}

	resetErr := authSvc.ResetPassword(u.ID, newPassword)
	var cleanupErr *auth.CleanupError
	isCleanupOnly := errors.As(resetErr, &cleanupErr)
	if resetErr != nil && !isCleanupOnly {
		return resetErr
	}

	if *asJSON {
		payload := map[string]any{
			"user_id":          u.ID,
			"email":            u.Email,
			"password_updated": true,
			"unlocked":         true,
			"sessions_revoked": !isCleanupOnly,
		}
		if generatedPassword != "" {
			payload["generated_password"] = generatedPassword
		}
		if isCleanupOnly {
			payload["cleanup_error"] = cleanupErr.Err.Error()
		}
		if err := WriteJSON(stdout, payload); err != nil {
			return err
		}
		if isCleanupOnly {
			return cleanupErr
		}
		return nil
	}

	if isCleanupOnly {
		if generatedPassword != "" {
			if _, err := fmt.Fprintf(stdout, "Password reset for %s (account unlocked), but post-update cleanup failed: %v\nGenerated password (save now, shown once): %s\n", u.Email, cleanupErr.Err, generatedPassword); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(stdout, "Password reset for %s (account unlocked), but post-update cleanup failed: %v\n", u.Email, cleanupErr.Err); err != nil {
				return err
			}
		}
		return cleanupErr
	}

	if generatedPassword != "" {
		_, err = fmt.Fprintf(stdout, "Password reset for %s (account unlocked, active sessions revoked).\nGenerated password (save now, shown once): %s\n", u.Email, generatedPassword)
		return err
	}
	_, err = fmt.Fprintf(stdout, "Password reset for %s (account unlocked, active sessions revoked).\n", u.Email)
	return err
}

func runUserUnlock(args []string, authSvc *auth.Service, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("user unlock", flag.ContinueOnError)
	fs.SetOutput(stderr)
	email := fs.String("email", "", "Target user email address (required)")
	asJSON := fs.Bool("json", false, "Output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	targetEmail := strings.TrimSpace(*email)
	if targetEmail == "" {
		return errors.New("-email is required")
	}
	u, err := authSvc.GetUserByEmail(targetEmail)
	if err != nil {
		return err
	}
	if err := authSvc.ClearLoginAttempts(u.ID); err != nil {
		return err
	}

	if *asJSON {
		return WriteJSON(stdout, map[string]any{
			"user_id":  u.ID,
			"email":    u.Email,
			"unlocked": true,
		})
	}
	_, err = fmt.Fprintf(stdout, "Unlocked account %s\n", u.Email)
	return err
}

func runUserDisable2FA(args []string, authSvc *auth.Service, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("user disable-2fa", flag.ContinueOnError)
	fs.SetOutput(stderr)
	email := fs.String("email", "", "Target user email address (required)")
	asJSON := fs.Bool("json", false, "Output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	targetEmail := strings.TrimSpace(*email)
	if targetEmail == "" {
		return errors.New("-email is required")
	}
	u, err := authSvc.GetUserByEmail(targetEmail)
	if err != nil {
		return err
	}
	if u.IsServiceAccount() {
		return auth.ErrServiceAccountLogin
	}
	if err := authSvc.DisableTOTP(u.ID); err != nil {
		return err
	}
	revokeErr := authSvc.RevokeUserSessions(u.ID)
	if *asJSON {
		payload := map[string]any{
			"user_id":          u.ID,
			"email":            u.Email,
			"two_factor_reset": true,
			"sessions_revoked": revokeErr == nil,
		}
		if revokeErr != nil {
			payload["cleanup_error"] = revokeErr.Error()
		}
		if err := WriteJSON(stdout, payload); err != nil {
			return err
		}
		if revokeErr != nil {
			return &auth.CleanupError{Action: "2FA disabled", Err: revokeErr}
		}
		return nil
	}
	if revokeErr != nil {
		if _, err := fmt.Fprintf(stdout, "Disabled 2FA for %s, but revoking active sessions failed: %v\n", u.Email, revokeErr); err != nil {
			return err
		}
		return &auth.CleanupError{Action: "2FA disabled", Err: revokeErr}
	}
	_, err = fmt.Fprintf(stdout, "Disabled 2FA for %s (active sessions revoked).\n", u.Email)
	return err
}

func generateRecoveryPassword() (string, error) {
	buf := make([]byte, 18)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
