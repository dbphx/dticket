package mail

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeSMTP speaks just enough SMTP (no STARTTLS) to receive messages.
type fakeSMTP struct {
	ln    net.Listener
	mu    sync.Mutex
	conns int
	cmds  []string
	data  []string
}

func startFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	f := &fakeSMTP{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeSMTP) port() int { return f.ln.Addr().(*net.TCPAddr).Port }

func (f *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	f.mu.Lock()
	f.conns++
	f.mu.Unlock()
	r := bufio.NewReader(c)
	w := func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
	w("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		f.mu.Lock()
		f.cmds = append(f.cmds, line)
		f.mu.Unlock()
		switch cmd := strings.ToUpper(strings.SplitN(line, " ", 2)[0]); cmd {
		case "EHLO":
			w("250-fake")
			w("250-AUTH PLAIN")
			w("250 8BITMIME")
		case "RCPT":
			switch {
			case strings.Contains(line, "reject@"):
				w("550 5.1.1 no such user")
			case strings.Contains(line, "busy@"):
				w("451 4.3.0 try later")
			default:
				w("250 ok")
			}
		case "HELO", "MAIL", "RSET", "NOOP":
			w("250 ok")
		case "AUTH":
			w("235 ok")
		case "DATA":
			w("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(strings.TrimPrefix(l, "."))
			}
			f.mu.Lock()
			f.data = append(f.data, b.String())
			f.mu.Unlock()
			w("250 queued")
		case "QUIT":
			w("221 bye")
			return
		default:
			w("502 no")
		}
	}
}

func decodePart(t *testing.T, p *multipart.Part) string {
	t.Helper()
	b, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
	require.NoError(t, err)
	return string(b)
}

func TestSMTPSenderDelivers(t *testing.T) {
	f := startFakeSMTP(t)
	s, err := NewSMTPSender(SMTPConfig{Host: "127.0.0.1", Port: f.port(), User: "u", Password: "p", From: "DTicket <no-reply@dticket.local>"})
	require.NoError(t, err)
	subject, html, text, err := Render(sample())
	require.NoError(t, err)
	d, err := s.Send(context.Background(), Message{ID: "m-1", To: "buyer@example.com", Subject: subject, HTML: html, Text: text})
	require.NoError(t, err)
	require.Equal(t, DeliverySent, d)

	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.data, 1)
	require.Contains(t, f.cmds, "MAIL FROM:<no-reply@dticket.local> BODY=8BITMIME")
	require.Contains(t, f.cmds, "RCPT TO:<buyer@example.com>")
	require.Contains(t, f.cmds, "AUTH PLAIN "+base64.StdEncoding.EncodeToString([]byte("\x00u\x00p")))

	msg, err := mail.ReadMessage(strings.NewReader(f.data[0]))
	require.NoError(t, err)
	to, err := mail.ParseAddress(msg.Header.Get("To"))
	require.NoError(t, err)
	require.Equal(t, "buyer@example.com", to.Address)
	from, err := mail.ParseAddress(msg.Header.Get("From"))
	require.NoError(t, err)
	require.Equal(t, "no-reply@dticket.local", from.Address)
	require.Equal(t, "DTicket", from.Name)
	require.True(t, strings.HasPrefix(msg.Header.Get("Subject"), "=?utf-8?q?"), "Q-encoded: %s", msg.Header.Get("Subject"))
	dec, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	require.NoError(t, err)
	require.Equal(t, "Vé của bạn — Đêm nhạc Trịnh", dec)
	require.Equal(t, "<m-1@dticket.local>", msg.Header.Get("Message-Id"))

	mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	require.NoError(t, err)
	require.Equal(t, "multipart/alternative", mt)
	mr := multipart.NewReader(msg.Body, params["boundary"])
	parts := map[string]string{}
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		ct, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		parts[ct] = decodePart(t, p)
	}
	require.Equal(t, text, parts["text/plain"])
	require.Equal(t, html, parts["text/html"])
	for _, want := range []string{"Đêm nhạc Trịnh", "20:00, 28/12/2026", "Nhà hát Lớn", "Ghế VIP", "Ghế A-1", "7K3M9QX2TB", "0123456789",
		"ABCDEFGHJK", "1.500.000 ₫"} {
		require.Contains(t, parts["text/plain"], want)
		require.Contains(t, parts["text/html"], want)
	}
}

func TestSMTPSenderNoAuthWithoutUser(t *testing.T) {
	f := startFakeSMTP(t)
	s, err := NewSMTPSender(SMTPConfig{Host: "127.0.0.1", Port: f.port(), From: "no-reply@dticket.local"})
	require.NoError(t, err)
	_, err = s.Send(context.Background(), Message{ID: "m-2", To: "a@b.vn", Subject: "s", HTML: "h", Text: "t"})
	require.NoError(t, err)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cmds {
		require.False(t, strings.HasPrefix(c, "AUTH"), c)
	}
}

func TestSendRefusesHeaderInjection(t *testing.T) {
	f := startFakeSMTP(t)
	s, err := NewSMTPSender(SMTPConfig{Host: "127.0.0.1", Port: f.port(), From: "no-reply@dticket.local"})
	require.NoError(t, err)
	for _, m := range []Message{
		{ID: "x", To: "a@b.vn\r\nBcc: evil@x.vn", Subject: "s"},
		{ID: "x", To: "a@b.vn\n", Subject: "s"},
		{ID: "x", To: "a@b.vn", Subject: "s\r\nBcc: evil@x.vn"},
	} {
		_, err := s.Send(context.Background(), m)
		require.ErrorIs(t, err, ErrHeaderInjection)
		_, err = LogSender{Log: slog.New(slog.DiscardHandler)}.Send(context.Background(), m)
		require.ErrorIs(t, err, ErrHeaderInjection)
	}
	_, err = NewSMTPSender(SMTPConfig{Host: "h", From: "a@b.vn\r\nBcc: x@y.vn"})
	require.ErrorIs(t, err, ErrHeaderInjection)
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Zero(t, f.conns, "never reaches the SMTP server")
}

func TestSMTPSenderDownIsAnError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	s, err := NewSMTPSender(SMTPConfig{Host: "127.0.0.1", Port: port, From: "no-reply@dticket.local"})
	require.NoError(t, err)
	_, err = s.Send(context.Background(), Message{ID: "x", To: "a@b.vn", Subject: "s"})
	require.ErrorContains(t, err, "smtp dial 127.0.0.1:"+strconv.Itoa(port))
	require.Equal(t, 10*time.Second, s.cfg.DialTimeout)
}

func TestLogSender(t *testing.T) {
	var b strings.Builder
	d, err := LogSender{Log: slog.New(slog.NewTextHandler(&b, nil))}.Send(context.Background(),
		Message{ID: "m-9", To: "a@b.vn", Subject: "Vé", HTML: "<p>SECRET-BODY</p>", Text: "SECRET-BODY"})
	require.NoError(t, err)
	require.Equal(t, DeliveryLogged, d)
	require.Contains(t, b.String(), "m-9")
	require.Contains(t, b.String(), "a***@b.vn")
	require.NotContains(t, b.String(), "SECRET-BODY")
}

func TestTruncate(t *testing.T) {
	require.Equal(t, "abc", truncate("abc", 5))
	require.Equal(t, "ab", truncate("abé", 3), "never cuts a rune")
}

func TestSMTPSenderTitleWithLineBreakSends(t *testing.T) {
	f := startFakeSMTP(t)
	s, err := NewSMTPSender(SMTPConfig{Host: "127.0.0.1", Port: f.port(), From: "no-reply@dticket.local"})
	require.NoError(t, err)
	m := sample()
	m.EventTitle = "A\r\nBcc: x@y"
	subject, html, text, err := Render(m)
	require.NoError(t, err)
	_, err = s.Send(context.Background(), Message{ID: "m-3", To: "a@b.vn", Subject: subject, HTML: html, Text: text})
	require.NoError(t, err)
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.data, 1)
	msg, err := mail.ReadMessage(strings.NewReader(f.data[0]))
	require.NoError(t, err)
	require.Empty(t, msg.Header.Get("Bcc"))
	dec, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	require.NoError(t, err)
	require.Equal(t, "Vé của bạn — A Bcc: x@y", dec)
}

// Permanent: header injection, an unparsable recipient, a 5xx SMTP reply. A 4xx or a dial error is not.
func TestPermanentErrors(t *testing.T) {
	f := startFakeSMTP(t)
	s, err := NewSMTPSender(SMTPConfig{Host: "127.0.0.1", Port: f.port(), From: "no-reply@dticket.local"})
	require.NoError(t, err)
	_, err = s.Send(context.Background(), Message{ID: "x", To: "a@b.vn", Subject: "s\r\nBcc: e@x.vn"})
	require.True(t, IsPermanent(err))
	_, err = s.Send(context.Background(), Message{ID: "x", To: "not an address", Subject: "s"})
	require.True(t, IsPermanent(err), "%v", err)
	_, err = s.Send(context.Background(), Message{ID: "x", To: "reject@b.vn", Subject: "s"})
	require.ErrorContains(t, err, "550")
	require.True(t, IsPermanent(err), "%v", err)
	_, err = s.Send(context.Background(), Message{ID: "x", To: "busy@b.vn", Subject: "s"})
	require.ErrorContains(t, err, "451")
	require.False(t, IsPermanent(err), "%v", err)
	require.False(t, IsPermanent(errors.New("smtp dial: connection refused")))
}

func TestMaskAddr(t *testing.T) {
	require.Equal(t, "n***@example.com", MaskAddr("nguyen@example.com"))
	require.Equal(t, "a***@b.vn", MaskAddr("a@b.vn"))
	require.Equal(t, "Đ***@b.vn", MaskAddr("Đạt@b.vn"))
	require.Equal(t, "***@b.vn", MaskAddr("@b.vn"))
	require.Equal(t, "x***", MaskAddr("xyz"))
	require.Equal(t, "n***@example.com", MaskAddr(MaskAddr("nguyen@example.com")), "idempotent")
	require.Equal(t, `smtp rcpt to: 550 <n***@example.com> unknown`, MaskErr(errors.New(`smtp rcpt to: 550 <nguyen@example.com> unknown`)))
	require.Equal(t, `mail: recipient "n***@x.vn": bad`, MaskErr(errors.New(`mail: recipient "nguyen@x.vn": bad`)))
	require.Equal(t, "", MaskErr(nil))
}

func TestLogSenderMasksRecipient(t *testing.T) {
	var b strings.Builder
	_, err := LogSender{Log: slog.New(slog.NewTextHandler(&b, nil))}.Send(context.Background(), Message{ID: "m-1", To: "nguyen@example.com", Subject: "Vé"})
	require.NoError(t, err)
	require.NotContains(t, b.String(), "nguyen")
	require.Contains(t, b.String(), "n***@example.com")
}

func TestSMTPSenderBadRecipientErrorIsMasked(t *testing.T) {
	s, err := NewSMTPSender(SMTPConfig{Host: "127.0.0.1", From: "x@y.vn"})
	require.NoError(t, err)
	_, err = s.Send(context.Background(), Message{To: "nguyen@@example.com", Subject: "s"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "nguyen")
}

func TestRetryDelay(t *testing.T) {
	require.Equal(t, []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, time.Hour},
		[]time.Duration{RetryDelay(1), RetryDelay(2), RetryDelay(3), RetryDelay(4), RetryDelay(9)})
	require.Equal(t, time.Minute, RetryDelay(0))
	require.Equal(t, 5, MaxAttempts)
}
