package common

import (
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

type EmailConfig struct {
	Provider               string
	SystemName             string
	SMTPServer             string
	SMTPPort               int
	SMTPAccount            string
	SMTPFrom               string
	SMTPToken              string
	SMTPSSLEnabled         bool
	SMTPStartTLSEnabled    bool
	SMTPInsecureSkipVerify bool
	SMTPForceAuthLogin     bool
	ResendApiKey           string
	ResendFrom             string
}

func GetCurrentEmailConfig() EmailConfig {
	OptionMapRWMutex.RLock()
	provider := OptionMap["EmailProvider"]
	systemName := SystemName
	resendKey := OptionMap["ResendApiKey"]
	resendFrom := OptionMap["ResendFrom"]
	server := SMTPServer
	if server == "" && OptionMap["SMTPServer"] != "" {
		server = OptionMap["SMTPServer"]
	}
	port := SMTPPort
	if port == 0 && OptionMap["SMTPPort"] != "" {
		port, _ = strconv.Atoi(OptionMap["SMTPPort"])
	}
	account := SMTPAccount
	if account == "" && OptionMap["SMTPAccount"] != "" {
		account = OptionMap["SMTPAccount"]
	}
	from := SMTPFrom
	if from == "" && OptionMap["SMTPFrom"] != "" {
		from = OptionMap["SMTPFrom"]
	}
	token := SMTPToken
	if token == "" && OptionMap["SMTPToken"] != "" {
		token = OptionMap["SMTPToken"]
	}
	sslEnabled := SMTPSSLEnabled
	if val, ok := OptionMap["SMTPSSLEnabled"]; ok && val != "" {
		sslEnabled = val == "true"
	}
	startTLSEnabled := SMTPStartTLSEnabled
	if val, ok := OptionMap["SMTPStartTLSEnabled"]; ok && val != "" {
		startTLSEnabled = val == "true"
	}
	insecureSkipVerify := SMTPInsecureSkipVerify
	if val, ok := OptionMap["SMTPInsecureSkipVerify"]; ok && val != "" {
		insecureSkipVerify = val == "true"
	}
	forceAuthLogin := SMTPForceAuthLogin
	if val, ok := OptionMap["SMTPForceAuthLogin"]; ok && val != "" {
		forceAuthLogin = val == "true"
	}
	OptionMapRWMutex.RUnlock()

	return EmailConfig{
		Provider:               provider,
		SystemName:             systemName,
		SMTPServer:             server,
		SMTPPort:               port,
		SMTPAccount:            account,
		SMTPFrom:               from,
		SMTPToken:              token,
		SMTPSSLEnabled:         sslEnabled,
		SMTPStartTLSEnabled:    startTLSEnabled,
		SMTPInsecureSkipVerify: insecureSkipVerify,
		SMTPForceAuthLogin:     forceAuthLogin,
		ResendApiKey:           resendKey,
		ResendFrom:             resendFrom,
	}
}

// A delivery must use the same server, TLS policy and credentials throughout,
// even if the administrator edits the mail settings during the handshake.
type smtpSettings struct {
	server             string
	port               int
	from               string
	username           string
	password           string
	implicitTLS        bool
	startTLS           bool
	insecureSkipVerify bool
	forceLogin         bool
}

func smtpSettingsSnapshot() smtpSettings {
	OptionMapRWMutex.RLock()
	defer OptionMapRWMutex.RUnlock()
	return smtpSettings{
		server:             SMTPServer,
		port:               SMTPPort,
		from:               SMTPFrom,
		username:           SMTPAccount,
		password:           SMTPToken,
		implicitTLS:        SMTPSSLEnabled || (SMTPPort == 465 && !SMTPStartTLSEnabled),
		startTLS:           SMTPStartTLSEnabled,
		insecureSkipVerify: SMTPInsecureSkipVerify,
		forceLogin:         SMTPForceAuthLogin,
	}
}

func generateMessageID(from string) (string, error) {
	addr := from
	if parsed, err := mail.ParseAddress(from); err == nil && parsed.Address != "" {
		addr = parsed.Address
	}
	_, domain, ok := strings.Cut(addr, "@")
	if !ok || domain == "" {
		return "", fmt.Errorf("invalid SMTP account")
	}
	return fmt.Sprintf("<%d.%s@%s>", time.Now().UnixNano(), GetRandomString(12), domain), nil
}

func (s smtpSettings) newClient(addr string) (*smtp.Client, error) {
	// Bound the whole exchange, including the greeting, TLS handshake and DATA.
	deadline := time.Now().Add(20 * time.Second)
	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()
		return nil, err
	}
	config := &tls.Config{
		ServerName:         s.server,
		InsecureSkipVerify: s.insecureSkipVerify, // #nosec G402 -- admin-controlled SMTP compatibility option.
	}
	if s.implicitTLS {
		conn = tls.Client(conn, config)
	}
	client, err := smtp.NewClient(conn, s.server)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if s.startTLS && !s.implicitTLS {
		if supported, _ := client.Extension("STARTTLS"); !supported {
			_ = client.Close()
			return nil, fmt.Errorf("SMTP server does not support STARTTLS")
		}
		if err := client.StartTLS(config); err != nil {
			_ = client.Close()
			return nil, err
		}
	}
	return client, nil
}

func SendEmailWithConfig(cfg EmailConfig, subject string, receiver string, content string) error {
	// One selector controls delivery. Never fall back to a second provider:
	// a failed response does not prove that the first provider did not send.
	switch cfg.Provider {
	case "resend":
		return sendResendEmail(cfg.ResendApiKey, cfg.ResendFrom, cfg.SystemName, subject, receiver, content)
	case "", "smtp": // Preserve existing installations without a selector.
	default:
		return NewMessage("Email sending method must be SMTP or Resend")
	}
	settings := smtpSettings{
		server:             cfg.SMTPServer,
		port:               cfg.SMTPPort,
		from:               cfg.SMTPFrom,
		username:           cfg.SMTPAccount,
		password:           cfg.SMTPToken,
		implicitTLS:        cfg.SMTPSSLEnabled || (cfg.SMTPPort == 465 && !cfg.SMTPStartTLSEnabled),
		startTLS:           cfg.SMTPStartTLSEnabled,
		insecureSkipVerify: cfg.SMTPInsecureSkipVerify,
		forceLogin:         cfg.SMTPForceAuthLogin,
	}
	if settings.from == "" { // for compatibility
		settings.from = settings.username
	}
	id, err := generateMessageID(settings.from)
	if err != nil {
		return err
	}
	if settings.server == "" && settings.username == "" {
		return NewMessage("SMTP server is not configured")
	}
	encodedSubject := fmt.Sprintf("=?UTF-8?B?%s?=", base64.StdEncoding.EncodeToString([]byte(subject)))
	mailContent := []byte(fmt.Sprintf("To: %s\r\n"+
		"From: %s <%s>\r\n"+
		"Subject: %s\r\n"+
		"Date: %s\r\n"+
		"Message-ID: %s\r\n"+ // 添加 Message-ID 头
		"Content-Type: text/html; charset=UTF-8\r\n\r\n%s\r\n",
		receiver, cfg.SystemName, settings.from, encodedSubject, time.Now().Format(time.RFC1123Z), id, content))
	addr := fmt.Sprintf("%s:%d", settings.server, settings.port)
	client, err := settings.newClient(addr)
	if err != nil {
		return err
	}
	defer client.Close()
	if settings.username != "" && settings.password != "" {
		if err = client.Auth(&smtpAutoAuth{smtpSettings: settings}); err != nil {
			return err
		}
	}
	if err = client.Mail(settings.from); err != nil {
		return err
	}
	for recipient := range strings.SplitSeq(receiver, ";") {
		if err = client.Rcpt(recipient); err != nil {
			return err
		}
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	_, err = w.Write(mailContent)
	if err != nil {
		return err
	}
	err = w.Close()
	if err != nil {
		return err
	}
	if err = client.Quit(); err != nil {
		// Some SMTP servers close the connection immediately after accepting DATA (250 OK)
		// without replying to QUIT; the message has already been accepted.
		SysLog(LogText("SMTP QUIT failed after message accepted for %s: %v", receiver, err))
	}
	return nil
}

func SendEmail(subject string, receiver string, content string) error {
	return SendEmailWithConfig(GetCurrentEmailConfig(), subject, receiver, content)
}
