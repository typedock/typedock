package admin

import (
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/typedock/typedock/internal/core"
	"github.com/typedock/typedock/internal/mail"
)

func (h *Handler) registerMailRoutes(
	mux *http.ServeMux,
	requirePerm func(perm string, fn http.HandlerFunc) http.Handler,
) {
	mux.Handle("GET /admin/settings/mail", requirePerm("settings:manage", h.handleSettingsMailGet))
	mux.Handle("POST /admin/settings/mail", requirePerm("settings:manage", h.handleSettingsMailPost))
	mux.Handle("POST /admin/settings/mail/test", requirePerm("settings:manage", h.handleSettingsMailTest))
}

func (h *Handler) handleSettingsMailGet(w http.ResponseWriter, r *http.Request) {
	var st mail.Settings
	providerSlug, providerName, hasProvider := "", "", false
	if h.Mail != nil {
		st = h.Mail.LoadSettings()
		providerSlug, providerName, hasProvider = h.Mail.ActiveProvider()
	}
	h.render(w, r, "settings_mail.html", "mail", map[string]any{
		"mail":                   st,
		"configured":             h.Mail != nil && h.Mail.IsConfigured(),
		"mail_provider_slug":     providerSlug,
		"mail_provider_name":     providerName,
		"has_mail_provider":      hasProvider,
		"allowed_sendmail_paths": mail.AllowedSendmailPaths,
		"sendmail_env_override":  strings.TrimSpace(os.Getenv("SENDMAIL_PATH")) != "",
	})
}

func (h *Handler) handleSettingsMailPost(w http.ResponseWriter, r *http.Request) {
	if h.Mail == nil {
		http.NotFound(w, r)
		return
	}
	port, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("smtp_port")))
	in := mail.Settings{
		Driver:         r.FormValue("driver"),
		FromEmail:      r.FormValue("from_email"),
		FromName:       r.FormValue("from_name"),
		NotifyEmail:    r.FormValue("notify_email"),
		SMTPHost:       r.FormValue("smtp_host"),
		SMTPPort:       port,
		SMTPEncryption: r.FormValue("smtp_encryption"),
		SMTPUsername:   r.FormValue("smtp_username"),
		SendmailPath:   r.FormValue("sendmail_path"),
	}
	newPass := r.FormValue("smtp_password")
	clearPass := r.FormValue("clear_password") == "1"

	if err := h.Mail.SaveSettings(in, newPass, clearPass); err != nil {
		setFlash(w, r, "error", "Failed to save mail settings: "+core.PublicError(h.Config, "invalid settings", err))
	} else {
		setFlash(w, r, "success", "Mail settings saved.")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/mail"), http.StatusFound)
}

func (h *Handler) handleSettingsMailTest(w http.ResponseWriter, r *http.Request) {
	if h.Mail == nil {
		http.NotFound(w, r)
		return
	}
	to := strings.TrimSpace(r.FormValue("test_to"))
	var recipients []string
	if to != "" {
		recipients = []string{to}
	}
	siteName := h.Site.Info().Name
	if siteName == "" {
		siteName = "TypeDock"
	}
	err := h.Mail.Send(mail.Message{
		To:      recipients,
		Subject: "[" + siteName + "] Test Email",
		Body:    "This is a test email from " + siteName + " (TypeDock).\n\nIf you received this message, your mail transport is working properly.",
	})
	if err != nil {
		setFlash(w, r, "error", "Test email failed: "+core.PublicError(h.Config, "check SMTP/sendmail configuration and server logs", err))
	} else {
		target := to
		if target == "" {
			target = h.Mail.DefaultNotifyEmail()
		}
		setFlash(w, r, "success", "Test email sent to "+target+".")
	}
	http.Redirect(w, r, core.URL(r.Context(), "/admin/settings/mail"), http.StatusFound)
}
