package notify

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

// emailDialTimeout / emailSessionTimeout bound the connection setup and the whole
// SMTP session respectively. net/smtp has no timeout mechanism of its own; without
// these two, a stuck peer would hang the delivery goroutine forever — and since the
// dispatcher processes serially on a single goroutine, that would stall the entire
// notification system.
const (
	emailDialTimeout    = 10 * time.Second
	emailSessionTimeout = 45 * time.Second
)

// emailChannel implements SMTP email delivery.
type emailChannel struct{}

func (emailChannel) Kind() string { return KindEmail }

// Email has no platform rate limit, but it shouldn't be used to spam; use a
// generous default.
func (emailChannel) DefaultRatePerMin() int { return 60 }

// Mask only the password. The SMTP host, account and recipients are not secrets;
// masking them would only make editing annoying.
func (emailChannel) SecretKeys() []string { return []string{"password"} }

// host/port decide which server the password is handed to; tls decides whether the
// transport is encrypted. A change to any of the three requires re-declaring the
// password — which also makes the "turn off TLS" step require credentials explicitly
// rather than being a casual edit.
func (emailChannel) DestinationKeys() []string { return []string{"host", "port", "tls"} }

func (emailChannel) Validate(cfg map[string]any) error {
	if cfgString(cfg, "host") == "" {
		return errors.New("Missing SMTP server address")
	}
	port := cfgInt(cfg, "port")
	if port <= 0 || port > 65535 {
		return errors.New("Invalid SMTP port (must be 1-65535)")
	}
	if cfgString(cfg, "from") == "" {
		return errors.New("Missing sender address")
	}
	if len(cfgStrings(cfg, "to")) == 0 {
		return errors.New("At least one recipient address is required")
	}
	return nil
}

func (c emailChannel) Send(ctx context.Context, cfg map[string]any, m Message) (int, error) {
	if err := c.Validate(cfg); err != nil {
		return 0, Permanent(err)
	}
	host := cfgString(cfg, "host")
	port := cfgInt(cfg, "port")
	from := cfgString(cfg, "from")
	to := cfgStrings(cfg, "to")
	username := cfgString(cfg, "username")
	password := cfgString(cfg, "password")
	implicitTLS := cfgBool(cfg, "tls")

	msg, err := buildEmailMessage(from, to, m)
	if err != nil {
		return 0, Permanent(err)
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	client, err := emailDial(ctx, addr, host, implicitTLS)
	if err != nil {
		return 0, err
	}
	defer client.Close()

	// STARTTLS: upgrade if the peer supports it. Credentials must not be sent over a
	// plaintext session (see the auth note below).
	if !implicitTLS {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
				return 0, fmt.Errorf("STARTTLS failed: %w", err)
			}
		}
	}
	if username != "" {
		if err := client.Auth(smtp.PlainAuth("", username, password, host)); err != nil {
			// smtp.PlainAuth refuses to send credentials over an unencrypted
			// connection (unless the target is localhost). This is **correct**
			// security behavior and must not be bypassed, but the reason needs to be
			// spelled out — otherwise the user just sees "unencrypted connection" and
			// has no idea what to do.
			if strings.Contains(err.Error(), "unencrypted connection") {
				return 0, Permanent(fmt.Errorf("Refusing to send credentials: the connection is not encrypted. Enable TLS, or use port 465 (implicit TLS), or tick \"Enable TLS\" (%w)", err))
			}
			return 0, Permanent(fmt.Errorf("SMTP authentication failed: %w", err))
		}
	}
	if err := client.Mail(from); err != nil {
		return 0, smtpStageError(fmt.Sprintf("Sender %s was rejected", from), err)
	}
	for _, rcpt := range to {
		if err := client.Rcpt(rcpt); err != nil {
			return 0, smtpStageError(fmt.Sprintf("Recipient %s was rejected", rcpt), err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return 0, fmt.Errorf("SMTP DATA failed: %w", err)
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return 0, fmt.Errorf("Failed to write email body: %w", err)
	}
	if err := w.Close(); err != nil {
		return 0, fmt.Errorf("Failed to submit email: %w", err)
	}
	// A failed Quit doesn't change the fact that "the server has accepted the email",
	// so its error is ignored.
	_ = client.Quit()
	// Email has no length truncation (the full HTML body is sent), so the whole batch
	// counts as delivered.
	return len(m.Items), nil
}

// emailDial establishes an SMTP connection.
//
// implicitTLS=true uses the "TLS on connect" approach such as port 465; false
// connects in plaintext on 25/587 and then issues STARTTLS. The two must not be
// mixed: sending a plaintext greeting to port 465 gets you disconnected outright.
//
// The session deadline is set **at the point of dialing** (rather than patched in
// afterward), because net/smtp's Client hides the underlying connection in an
// unexported field that can't be reached from outside; once the connection is handed
// off you can only fall back on a deadline set in advance. This also covers blocking
// during the handshake. Control hooks blockInternalDial to share the same guard as
// the HTTP-family channels. Without it, SMTP would be the one hole in the entire SSRF
// defense: setting host to 169.254.169.254 or 127.0.0.1 would connect directly, and
// when smtp.NewClient's handshake fails it wraps the line returned by the peer into
// the error, which the delivery-history endpoint echoes back via last_error — a
// semi-blind read primitive; and the timing difference between "connection refused vs
// timeout" can be used to probe ports. The dial stage is the actual enforcement point
// and also covers DNS rebinding.
func emailDial(ctx context.Context, addr, host string, implicitTLS bool) (*smtp.Client, error) {
	d := &net.Dialer{Timeout: emailDialTimeout, Control: blockInternalDial}
	var conn net.Conn
	var err error
	if implicitTLS {
		conn, err = tls.DialWithDialer(d, "tcp", addr, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("Failed to connect to the SMTP server: %w", err)
	}
	_ = conn.SetDeadline(time.Now().Add(emailSessionTimeout))
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("SMTP handshake failed: %w", err)
	}
	return client, nil
}

// smtpStageError classifies a failure at some stage as "retryable" or "permanent"
// based on the SMTP reply code.
//
// Why the distinction is essential: SMTP's 4xx and 5xx mean completely different
// things —
//   - 4xx (450 greylisting, 451 local error, 452 storage full) are **transient**
//     rejections; the correct practice is to retry later — greylisting in particular,
//     which is hit on almost every first delivery.
//   - 5xx (550 user unknown, 553 bad address) are permanent rejections; retrying is
//     pointless.
//
// If everything were judged permanent, a mail server with greylisting enabled would
// make **every** push land in failed after its first attempt — and that's exactly the
// case automatic retry most needs to handle. The reply code is the first three digits
// of the error text; when no code can be extracted it's treated as retryable (better
// to try once more than to declare a possibly-transient fault dead just because it
// didn't parse).
func smtpStageError(what string, err error) error {
	code := smtpReplyCode(err.Error())
	if code >= 500 && code < 600 {
		return Permanent(fmt.Errorf("%s: %w", what, err))
	}
	return fmt.Errorf("%s: %w", what, err)
}

// smtpReplyCode extracts the leading three-digit reply code from SMTP error text,
// returning 0 if none is found. net/smtp doesn't export an error-code field, so it
// can only be read from the text; the format is "450 4.7.1 ...".
func smtpReplyCode(text string) int {
	if len(text) < 3 {
		return 0
	}
	n, err := strconv.Atoi(text[:3])
	if err != nil {
		return 0
	}
	return n
}

// buildEmailMessage assembles a complete RFC 5322 email.
//
// Base64-encoding the body has two reasons: first, SMTP mandates no line exceed 1000
// bytes, and an HTML body (especially digest emails) easily produces very long lines;
// second, base64 naturally never produces a line starting with ".", sparing us the
// hassle of SMTP dot-stuffing.
func buildEmailMessage(from string, to []string, m Message) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", strings.Join(to, ", "))
	// Subject lines must be RFC 2047 encoded, or clients show them as mojibake.
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", htmlTitle(m)))
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/html; charset=\"UTF-8\"\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	// Email has no hard length limit, so the body isn't truncated.
	b.WriteString("\r\n")
	encoded := base64.StdEncoding.EncodeToString([]byte(htmlBody(m, 0)))
	// base64 is folded at 76 characters, per RFC 2045.
	for len(encoded) > 76 {
		b.WriteString(encoded[:76] + "\r\n")
		encoded = encoded[76:]
	}
	b.WriteString(encoded + "\r\n")
	return b.String(), nil
}
