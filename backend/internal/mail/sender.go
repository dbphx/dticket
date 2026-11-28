package mail

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Message is one e-mail to deliver (an email_message row).
type Message struct {
	ID, To, Subject, HTML, Text string
}

// Delivery is the status a successful Send leaves the message in.
type Delivery string

const (
	DeliverySent   Delivery = "SENT"   // handed to the SMTP server
	DeliveryLogged Delivery = "LOGGED" // SMTP not configured: kept (dev), a log line written
)

// Sender delivers a message.
type Sender interface {
	Send(ctx context.Context, m Message) (Delivery, error)
}

// ErrHeaderInjection: an address or the subject carries CR / LF (refused at send time, defence in depth).
// Permanent.
var ErrHeaderInjection = errors.New("mail: CR / LF in a header value")

type permanentError struct{ err error }

func (p permanentError) Error() string { return p.err.Error() }
func (p permanentError) Unwrap() error { return p.err }

// Permanent marks err as one a retry cannot fix (the message is FAILED at once).
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err}
}

// IsPermanent: err was marked Permanent, is ErrHeaderInjection, or is a 5xx SMTP reply.
func IsPermanent(err error) bool {
	var p permanentError
	var tp *textproto.Error
	switch {
	case err == nil:
		return false
	case errors.As(err, &p), errors.Is(err, ErrHeaderInjection):
		return true
	case errors.As(err, &tp):
		return tp.Code >= 500 && tp.Code < 600
	}
	return false
}

// MaskAddr hides the local part of an e-mail address for logs and last_error: "nguyen@example.com" →
// "n***@example.com". Text without an "@" is masked to its first character.
func MaskAddr(a string) string {
	at := strings.LastIndexByte(a, '@')
	if at < 0 {
		at = len(a)
	}
	local, rest := a[:at], a[at:]
	if local == "" {
		return "***" + rest
	}
	_, n := utf8.DecodeRuneInString(local)
	return local[:n] + "***" + rest
}

// MaskErr is err's text without e-mail addresses (a net/smtp error can echo the recipient).
func MaskErr(err error) string {
	if err == nil {
		return ""
	}
	return addrRe.ReplaceAllStringFunc(err.Error(), MaskAddr)
}

var addrRe = regexp.MustCompile(`[^\s<>"',;:()]+@[^\s<>"',;:()]+`)

func hasCRLF(s ...string) bool {
	for _, v := range s {
		if strings.ContainsAny(v, "\r\n") {
			return true
		}
	}
	return false
}

// LogSender is the sender without SMTP (SMTP_HOST unset): the message stays LOGGED; the log line carries the
// recipient, the subject and the message id, never the body.
type LogSender struct{ Log *slog.Logger }

func (l LogSender) Send(_ context.Context, m Message) (Delivery, error) {
	if hasCRLF(m.To, m.Subject) {
		return "", ErrHeaderInjection
	}
	log := l.Log
	if log == nil {
		log = slog.Default()
	}
	log.Info("mail logged (SMTP not configured)", "to", MaskAddr(m.To), "subject", m.Subject, "messageId", m.ID)
	return DeliveryLogged, nil
}

// SMTPConfig is the SMTP_* configuration.
type SMTPConfig struct {
	Host     string // SMTP_HOST
	Port     int    // SMTP_PORT (587)
	User     string // SMTP_USER: PLAIN auth only when set
	Password string // SMTP_PASSWORD
	From     string // SMTP_FROM ("DTicket <no-reply@dticket.local>")
	// DialTimeout bounds the TCP connect (default 10 s); the whole exchange is bounded by IOTimeout (default
	// 30 s) or the ctx deadline, whichever is first.
	DialTimeout, IOTimeout time.Duration
	// TLS overrides the STARTTLS config (tests); nil → ServerName = Host.
	TLS *tls.Config
}

// SMTPSender delivers over SMTP: STARTTLS when the server offers it, PLAIN auth when a user is set.
type SMTPSender struct {
	cfg  SMTPConfig
	from *mail.Address
}

// NewSMTPSender validates the From address.
func NewSMTPSender(cfg SMTPConfig) (*SMTPSender, error) {
	if cfg.Host == "" {
		return nil, errors.New("mail: SMTP host is empty")
	}
	if cfg.Port == 0 {
		cfg.Port = 587
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 10 * time.Second
	}
	if cfg.IOTimeout <= 0 {
		cfg.IOTimeout = 30 * time.Second
	}
	if hasCRLF(cfg.From) {
		return nil, ErrHeaderInjection
	}
	from, err := mail.ParseAddress(cfg.From)
	if err != nil {
		return nil, fmt.Errorf("mail: SMTP_FROM %q: %w", cfg.From, err)
	}
	return &SMTPSender{cfg: cfg, from: from}, nil
}

func (s *SMTPSender) Send(ctx context.Context, m Message) (Delivery, error) {
	if hasCRLF(m.To, m.Subject) {
		return "", ErrHeaderInjection
	}
	to, err := mail.ParseAddress(m.To)
	if err != nil {
		return "", Permanent(fmt.Errorf("mail: recipient %q: %w", MaskAddr(m.To), err))
	}
	body, err := s.build(m, to)
	if err != nil {
		return "", err
	}
	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	d := net.Dialer{Timeout: s.cfg.DialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", fmt.Errorf("smtp dial %s: %w", addr, err)
	}
	deadline := time.Now().Add(s.cfg.IOTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	c, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		_ = conn.Close()
		return "", fmt.Errorf("smtp greeting: %w", err)
	}
	defer c.Close()
	if err := c.Hello(helloName(s.from.Address)); err != nil {
		return "", fmt.Errorf("smtp hello: %w", err)
	}
	if ok, _ := c.Extension("STARTTLS"); ok {
		tc := s.cfg.TLS
		if tc == nil {
			tc = &tls.Config{ServerName: s.cfg.Host, MinVersion: tls.VersionTLS12}
		}
		if err := c.StartTLS(tc); err != nil {
			return "", fmt.Errorf("smtp starttls: %w", err)
		}
	}
	if s.cfg.User != "" {
		if err := c.Auth(smtp.PlainAuth("", s.cfg.User, s.cfg.Password, s.cfg.Host)); err != nil {
			return "", fmt.Errorf("smtp auth: %w", err)
		}
	}
	if err := c.Mail(s.from.Address); err != nil {
		return "", fmt.Errorf("smtp mail from: %w", err)
	}
	if err := c.Rcpt(to.Address); err != nil {
		return "", fmt.Errorf("smtp rcpt to: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return "", fmt.Errorf("smtp data: %w", err)
	}
	if _, err := w.Write(body); err != nil {
		return "", fmt.Errorf("smtp data write: %w", err)
	}
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("smtp data end: %w", err)
	}
	_ = c.Quit()
	return DeliverySent, nil
}

// helloName is the domain of the From address (EHLO argument), "localhost" when it has none.
func helloName(from string) string {
	if at := strings.LastIndexByte(from, '@'); at >= 0 && at < len(from)-1 {
		return from[at+1:]
	}
	return "localhost"
}

// build writes the RFC 5322 message: multipart/alternative, a text and an HTML part, both UTF-8 base64.
func (s *SMTPSender) build(m Message, to *mail.Address) ([]byte, error) {
	var rb [12]byte
	if _, err := rand.Read(rb[:]); err != nil {
		return nil, err
	}
	boundary := "dticket-" + hex.EncodeToString(rb[:])
	var b bytes.Buffer
	h := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	h("From", s.from.String())
	h("To", to.String())
	h("Subject", mime.QEncoding.Encode("utf-8", m.Subject))
	h("Date", time.Now().Format(time.RFC1123Z))
	h("Message-ID", "<"+m.ID+"@"+helloName(s.from.Address)+">")
	h("MIME-Version", "1.0")
	h("Content-Type", `multipart/alternative; boundary="`+boundary+`"`)
	b.WriteString("\r\n")
	part := func(ct, content string) {
		b.WriteString("--" + boundary + "\r\n")
		h("Content-Type", ct+"; charset=utf-8")
		h("Content-Transfer-Encoding", "base64")
		b.WriteString("\r\n")
		enc := base64.StdEncoding.EncodeToString([]byte(content))
		for len(enc) > 76 {
			b.WriteString(enc[:76] + "\r\n")
			enc = enc[76:]
		}
		b.WriteString(enc + "\r\n")
	}
	part("text/plain", m.Text)
	part("text/html", m.HTML)
	b.WriteString("--" + boundary + "--\r\n")
	return b.Bytes(), nil
}
