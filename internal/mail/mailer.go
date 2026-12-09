package mail

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/smtp"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/typedock/typedock/internal/content"
)

const (
	DriverDisabled = "disabled"
	DriverSMTP     = "smtp"
	DriverSendmail = "sendmail"

	EncStartTLS = "starttls"
	EncTLS      = "tls"
	EncNone     = "none"

	encPrefix = "v1:"
)

// Settings holds persisted site-wide mail transport settings.
type Settings struct {
	Driver         string
	FromEmail      string
	FromName       string
	NotifyEmail    string
	SMTPHost       string
	SMTPPort       int
	SMTPEncryption string
	SMTPUsername   string
	SMTPPassword   string // decrypted in-memory only; never rendered back into HTML
	HasPassword    bool
	SendmailPath   string
}

// Message represents an outbound plain-text UTF-8 email.
type Message struct {
	To      []string
	ReplyTo string
	Subject string
	Body    string
}

// Service manages mail configuration (in site_options) and message delivery.
type Service struct {
	Site                *content.SiteService
	AppKey              string
	SendFunc            func(Settings, Message) error                  // optional test override
	SendFuncContext     func(context.Context, Settings, Message) error // optional context-aware test override
	ProviderInfo        func() (slug string, name string, ok bool)     // optional active provides:["mail"] plugin hook
	ProviderSend        func(Settings, Message) error                  // optional active provides:["mail"] plugin sender
	ProviderSendContext func(context.Context, Settings, Message) error // optional context-aware active provides:["mail"] plugin sender
}

func NewService(site *content.SiteService, appKey string) *Service {
	return &Service{Site: site, AppKey: appKey}
}

func (s *Service) LoadSettings() Settings {
	st := Settings{
		Driver:         DriverDisabled,
		SMTPPort:       587,
		SMTPEncryption: EncStartTLS,
		SendmailPath:   "/usr/sbin/sendmail",
	}
	if s == nil || s.Site == nil {
		return st
	}
	if v := strings.TrimSpace(s.Site.GetString("mail.driver", "")); v != "" {
		st.Driver = v
	}
	st.FromEmail = strings.TrimSpace(s.Site.GetString("mail.from_email", ""))
	st.FromName = strings.TrimSpace(s.Site.GetString("mail.from_name", ""))
	if st.FromName == "" {
		st.FromName = strings.TrimSpace(s.Site.GetString("site.name", ""))
	}
	st.NotifyEmail = strings.TrimSpace(s.Site.GetString("mail.notify_email", ""))
	st.SMTPHost = strings.TrimSpace(s.Site.GetString("mail.smtp_host", ""))
	if p, err := strconv.Atoi(strings.TrimSpace(s.Site.GetString("mail.smtp_port", ""))); err == nil && p > 0 && p <= 65535 {
		st.SMTPPort = p
	}
	if enc := strings.TrimSpace(s.Site.GetString("mail.smtp_encryption", "")); enc != "" {
		st.SMTPEncryption = enc
	}
	st.SMTPUsername = strings.TrimSpace(s.Site.GetString("mail.smtp_username", ""))
	if rawEnc := strings.TrimSpace(s.Site.GetString("mail.smtp_password_enc", "")); rawEnc != "" {
		st.HasPassword = true
		if dec, err := decryptString(s.AppKey, rawEnc); err == nil {
			st.SMTPPassword = dec
		}
	}
	if sp := strings.TrimSpace(s.Site.GetString("mail.sendmail_path", "")); sp != "" {
		st.SendmailPath = sp
	}
	return st
}

func (s *Service) SaveSettings(in Settings, newPassword string, clearPassword bool) error {
	if s == nil || s.Site == nil {
		return errors.New("mail service not configured")
	}
	driver := strings.ToLower(strings.TrimSpace(in.Driver))
	switch driver {
	case DriverDisabled, DriverSMTP, DriverSendmail:
	default:
		driver = DriverDisabled
	}
	enc := strings.ToLower(strings.TrimSpace(in.SMTPEncryption))
	switch enc {
	case EncStartTLS, EncTLS, EncNone:
	default:
		enc = EncStartTLS
	}
	port := in.SMTPPort
	if port <= 0 || port > 65535 {
		if enc == EncTLS {
			port = 465
		} else {
			port = 587
		}
	}
	sendmailPath := strings.TrimSpace(in.SendmailPath)
	if sendmailPath == "" {
		sendmailPath = "/usr/sbin/sendmail"
	}

	kv := map[string]string{
		"mail.driver":          driver,
		"mail.from_email":      sanitizeHeaderValue(in.FromEmail),
		"mail.from_name":       sanitizeHeaderValue(in.FromName),
		"mail.notify_email":    sanitizeHeaderValue(in.NotifyEmail),
		"mail.smtp_host":       strings.TrimSpace(in.SMTPHost),
		"mail.smtp_port":       strconv.Itoa(port),
		"mail.smtp_encryption": enc,
		"mail.smtp_username":   strings.TrimSpace(in.SMTPUsername),
		"mail.sendmail_path":   sendmailPath,
	}
	for k, v := range kv {
		if err := s.Site.Set(k, v, "mail"); err != nil {
			return err
		}
	}
	if clearPassword {
		if err := s.Site.Set("mail.smtp_password_enc", "", "mail"); err != nil {
			return err
		}
	} else if newPassword != "" {
		sealed, err := encryptString(s.AppKey, newPassword)
		if err != nil {
			return err
		}
		if err := s.Site.Set("mail.smtp_password_enc", sealed, "mail"); err != nil {
			return err
		}
	}
	return nil
}

// ActiveProvider returns the slug and display name of the active "mail" capability plugin, if any.
func (s *Service) ActiveProvider() (slug string, name string, ok bool) {
	if s == nil || s.ProviderInfo == nil || (s.ProviderSend == nil && s.ProviderSendContext == nil) {
		return "", "", false
	}
	return s.ProviderInfo()
}

// IsConfigured reports whether a mail transport (or active "mail" plugin) is enabled and minimally configured.
func (s *Service) IsConfigured() bool {
	if s == nil {
		return false
	}
	if _, _, ok := s.ActiveProvider(); ok {
		return true
	}
	st := s.LoadSettings()
	if st.FromEmail == "" {
		return false
	}
	switch st.Driver {
	case DriverSMTP:
		return st.SMTPHost != ""
	case DriverSendmail:
		return st.SendmailPath != ""
	default:
		return false
	}
}

// DefaultNotifyEmail returns the configured default notification recipient(s).
func (s *Service) DefaultNotifyEmail() string {
	if s == nil {
		return ""
	}
	return s.LoadSettings().NotifyEmail
}

// Send delivers a plain-text UTF-8 email using the active "mail" plugin provider or configured transport.
func (s *Service) Send(msg Message) error {
	return s.SendContext(context.Background(), msg)
}

// SendContext delivers a plain-text UTF-8 email while honoring ctx cancellation/deadlines.
func (s *Service) SendContext(ctx context.Context, msg Message) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return errors.New("mail service unavailable")
	}
	st := s.LoadSettings()
	_, _, hasProvider := s.ActiveProvider()
	if !hasProvider && st.Driver == DriverDisabled {
		return errors.New("mail sending is disabled in Mail Settings")
	}

	recipients := ParseAddresses(msg.To)
	if len(recipients) == 0 && st.NotifyEmail != "" {
		recipients = ParseAddresses([]string{st.NotifyEmail})
	}
	if len(recipients) == 0 {
		return errors.New("no recipient email address specified")
	}
	msg.To = recipients
	msg.ReplyTo = sanitizeHeaderValue(msg.ReplyTo)
	if msg.ReplyTo != "" && !IsValidEmail(msg.ReplyTo) {
		msg.ReplyTo = ""
	}

	if s.SendFuncContext != nil || s.SendFunc != nil {
		if !hasProvider && (st.FromEmail == "" || !IsValidEmail(st.FromEmail)) {
			return errors.New("invalid or missing From Email in Mail Settings")
		}
		if s.SendFuncContext != nil {
			return s.SendFuncContext(ctx, st, msg)
		}
		return s.SendFunc(st, msg)
	}

	if hasProvider {
		if s.ProviderSendContext != nil {
			return s.ProviderSendContext(ctx, st, msg)
		}
		return s.ProviderSend(st, msg)
	}

	if st.FromEmail == "" || !IsValidEmail(st.FromEmail) {
		return errors.New("invalid or missing From Email in Mail Settings")
	}

	raw := BuildMIMEMessage(st.FromName, st.FromEmail, msg)
	switch st.Driver {
	case DriverSMTP:
		return sendSMTPContext(ctx, st, recipients, raw)
	case DriverSendmail:
		return sendSendmailContext(ctx, st, raw)
	default:
		return fmt.Errorf("unsupported mail driver %q", st.Driver)
	}
}

// ParseAddresses splits comma/semicolon-separated address strings and returns valid emails.
func ParseAddresses(inputs []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, item := range inputs {
		parts := strings.FieldsFunc(item, func(r rune) bool {
			return r == ',' || r == ';' || r == '\n'
		})
		for _, p := range parts {
			addr := strings.TrimSpace(p)
			if addr == "" || !IsValidEmail(addr) {
				continue
			}
			key := strings.ToLower(addr)
			if !seen[key] {
				seen[key] = true
				out = append(out, addr)
			}
		}
	}
	return out
}

// IsValidEmail performs a practical header-safe email sanity check.
func IsValidEmail(addr string) bool {
	if addr == "" || len(addr) > 254 || strings.ContainsAny(addr, " \t\r\n<>") {
		return false
	}
	at := strings.IndexByte(addr, '@')
	if at <= 0 || at != strings.LastIndexByte(addr, '@') {
		return false
	}
	domain := addr[at+1:]
	if len(domain) < 3 || !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return false
	}
	return true
}

func sanitizeHeaderValue(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

// BuildMIMEMessage constructs an RFC 5322 UTF-8 MIME email payload.
func BuildMIMEMessage(fromName, fromEmail string, msg Message) []byte {
	var b bytes.Buffer
	cleanFrom := sanitizeHeaderValue(fromEmail)
	cleanName := sanitizeHeaderValue(fromName)
	if cleanName != "" {
		fmt.Fprintf(&b, "From: %s <%s>\r\n", mime.BEncoding.Encode("UTF-8", cleanName), cleanFrom)
	} else {
		fmt.Fprintf(&b, "From: %s\r\n", cleanFrom)
	}
	fmt.Fprintf(&b, "To: %s\r\n", strings.Join(msg.To, ", "))
	if msg.ReplyTo != "" {
		fmt.Fprintf(&b, "Reply-To: %s\r\n", sanitizeHeaderValue(msg.ReplyTo))
	}
	subj := sanitizeHeaderValue(msg.Subject)
	if subj == "" {
		subj = "(No subject)"
	}
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.BEncoding.Encode("UTF-8", subj))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().UTC().Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("\r\n")

	encoded := base64.StdEncoding.EncodeToString([]byte(msg.Body))
	for i := 0; i < len(encoded); i += 76 {
		end := i + 76
		if end > len(encoded) {
			end = len(encoded)
		}
		b.WriteString(encoded[i:end])
		b.WriteString("\r\n")
	}
	return b.Bytes()
}

func sendSMTPContext(ctx context.Context, st Settings, recipients []string, raw []byte) error {
	if st.SMTPHost == "" {
		return errors.New("SMTP host is required")
	}
	addr := net.JoinHostPort(st.SMTPHost, strconv.Itoa(st.SMTPPort))
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	tlsCfg := &tls.Config{ServerName: st.SMTPHost, MinVersion: tls.VersionTLS12}

	var conn net.Conn
	var err error
	if st.SMTPEncryption == EncTLS {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("SMTP connect %s: %w", addr, err)
	}
	deadline := time.Now().Add(20 * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		if closeErr := conn.Close(); closeErr != nil {
			return fmt.Errorf("SMTP deadline: %w (close: %v)", err, closeErr)
		}
		return fmt.Errorf("SMTP deadline: %w", err)
	}
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			if setErr := conn.SetDeadline(time.Now()); setErr != nil {
				return
			}
		case <-stopWatch:
		}
	}()

	client, err := smtp.NewClient(conn, st.SMTPHost)
	if err != nil {
		conn.Close()
		return fmt.Errorf("SMTP handshake: %w", err)
	}
	defer client.Close()

	if st.SMTPEncryption == EncStartTLS {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("SMTP STARTTLS: %w", err)
			}
		}
	}

	if st.SMTPUsername != "" {
		auth := smtp.PlainAuth("", st.SMTPUsername, st.SMTPPassword, st.SMTPHost)
		if err := client.Auth(auth); err != nil {
			// Fallback to AUTH LOGIN for servers that do not advertise PLAIN
			if err2 := client.Auth(&loginAuth{username: st.SMTPUsername, password: st.SMTPPassword}); err2 != nil {
				return fmt.Errorf("SMTP auth failed: %w", err)
			}
		}
	}

	if err := client.Mail(st.FromEmail); err != nil {
		return fmt.Errorf("SMTP MAIL FROM: %w", err)
	}
	for _, rcpt := range recipients {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("SMTP RCPT TO %s: %w", rcpt, err)
		}
	}
	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA: %w", err)
	}
	if _, err := wc.Write(raw); err != nil {
		_ = wc.Close()
		return fmt.Errorf("SMTP write: %w", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("SMTP commit: %w", err)
	}
	_ = client.Quit()
	return nil
}

func sendSendmailContext(ctx context.Context, st Settings, raw []byte) error {
	path := strings.TrimSpace(st.SendmailPath)
	if path == "" {
		path = "/usr/sbin/sendmail"
	}
	if strings.ContainsAny(path, " \t\r\n;|&$`") {
		return errors.New("invalid sendmail path")
	}
	cmd := exec.CommandContext(ctx, path, "-t", "-i", "-f", st.FromEmail)
	cmd.Stdin = bytes.NewReader(raw)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return fmt.Errorf("sendmail failed: %v (%s)", err, detail)
		}
		return fmt.Errorf("sendmail failed: %w", err)
	}
	return nil
}

// loginAuth implements SMTP AUTH LOGIN for servers that require it over PLAIN.
type loginAuth struct {
	username, password string
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
	switch {
	case strings.Contains(prompt, "username"):
		return []byte(a.username), nil
	case strings.Contains(prompt, "password"):
		return []byte(a.password), nil
	default:
		return nil, fmt.Errorf("unexpected AUTH LOGIN challenge: %q", string(fromServer))
	}
}

func deriveMailKey(appKey string) []byte {
	sum := sha256.Sum256([]byte("typedock-mail-secret:" + appKey))
	return sum[:]
}

func encryptString(appKey, plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	block, err := aes.NewCipher(deriveMailKey(appKey))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return encPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

func decryptString(appKey, payload string) (string, error) {
	if payload == "" {
		return "", nil
	}
	if !strings.HasPrefix(payload, encPrefix) {
		return "", errors.New("unsupported secret envelope")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(payload, encPrefix))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(deriveMailKey(appKey))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("ciphertext too short")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
