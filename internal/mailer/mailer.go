// Package mailer sends transactional and newsletter email over SMTP.
package mailer

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"strings"
	"time"

	"blogfreely/internal/config"
)

// Mailer is safe for concurrent use as long as the underlying SMTP server is.
type Mailer struct {
	cfg     config.SMTP
	enabled bool
}

func New(cfg config.SMTP) *Mailer {
	return &Mailer{cfg: cfg, enabled: cfg.Enabled && cfg.Host != ""}
}

func (m *Mailer) Enabled() bool { return m.enabled }

// Send delivers an HTML email with a plain-text alternative. headers are
// optional extra top-level headers (for example List-Unsubscribe).
func (m *Mailer) Send(to, subject, htmlBody, textBody string, headers map[string]string) error {
	if !m.enabled {
		return errors.New("mail is not configured")
	}
	from := m.cfg.From
	if from == "" {
		from = "blogfreely@" + m.cfg.Host
	}
	fromHeader := from
	if m.cfg.FromName != "" {
		fromHeader = fmt.Sprintf("%s <%s>", mime.QEncoding.Encode("utf-8", m.cfg.FromName), from)
	}
	var msg bytes.Buffer
	fmt.Fprintf(&msg, "From: %s\r\n", fromHeader)
	fmt.Fprintf(&msg, "To: %s\r\n", to)
	fmt.Fprintf(&msg, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&msg, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&msg, "Message-ID: <%d.%s@%s>\r\n", time.Now().UnixNano(), randomID(), m.cfg.Host)
	fmt.Fprintf(&msg, "MIME-Version: 1.0\r\n")
	for k, v := range headers {
		fmt.Fprintf(&msg, "%s: %s\r\n", k, v)
	}
	boundary := "bf-" + randomID()
	fmt.Fprintf(&msg, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", boundary)
	writePart := func(kind, body string) {
		fmt.Fprintf(&msg, "--%s\r\n", boundary)
		fmt.Fprintf(&msg, "Content-Type: %s; charset=utf-8\r\n", kind)
		fmt.Fprintf(&msg, "Content-Transfer-Encoding: base64\r\n\r\n")
		enc := base64.StdEncoding.EncodeToString([]byte(body))
		for len(enc) > 76 {
			fmt.Fprintf(&msg, "%s\r\n", enc[:76])
			enc = enc[76:]
		}
		fmt.Fprintf(&msg, "%s\r\n", enc)
	}
	writePart("text/plain", textBody)
	writePart("text/html", htmlBody)
	fmt.Fprintf(&msg, "--%s--\r\n", boundary)

	return m.deliver(from, []string{to}, msg.Bytes())
}

func (m *Mailer) deliver(from string, to []string, msg []byte) error {
	addr := net.JoinHostPort(m.cfg.Host, fmt.Sprint(m.cfg.Port))
	mode := strings.ToLower(m.cfg.TLSMode)
	if mode == "tls" {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 15 * time.Second}, "tcp", addr, &tls.Config{ServerName: m.cfg.Host, MinVersion: tls.VersionTLS12})
		if err != nil {
			return err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(45 * time.Second))
		c, err := smtp.NewClient(conn, m.cfg.Host)
		if err != nil {
			return err
		}
		defer c.Close()
		return m.sendWithClient(c, from, to, msg)
	}

	conn, err := net.DialTimeout("tcp", addr, 15*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(45 * time.Second))
	c, err := smtp.NewClient(conn, m.cfg.Host)
	if err != nil {
		return err
	}
	defer c.Close()
	if mode != "none" {
		// auto and starttls both require STARTTLS. Silently sending mail in
		// clear text after a failed upgrade would expose reset links and
		// newsletter contents.
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("smtp server does not support STARTTLS")
		}
		if err := c.StartTLS(&tls.Config{ServerName: m.cfg.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	return m.sendWithClient(c, from, to, msg)
}

func (m *Mailer) sendWithClient(c *smtp.Client, from string, to []string, msg []byte) error {
	if m.cfg.Username != "" {
		auth := smtp.PlainAuth("", m.cfg.Username, m.cfg.Password, m.cfg.Host)
		if err := c.Auth(auth); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}
	if err := c.Mail(from); err != nil {
		return err
	}
	for _, rcpt := range to {
		if err := c.Rcpt(rcpt); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

func randomID() string {
	b := make([]byte, 9)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprint(time.Now().UnixNano())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
