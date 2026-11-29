package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// allowLocalTargets decides whether messages may be delivered to loopback /
// link-local addresses.
//
// Denied by default. These address ranges are not where an IM robot or a public
// mail server would live, and what they can reach is sensitive: the admin port of
// another service on the same host, and the cloud environment's metadata endpoint
// (169.254.169.254, which can read instance credentials). The delivery address is set
// by an admin, but an admin session hijacked via XSS/CSRF, or a second person sharing
// the same JWT, could read response content back by editing the config — doJSON writes
// the first 200 bytes of a 4xx/5xx response body into last_error, and the
// delivery-history endpoint echoes it back, which is a semi-blind read primitive.
//
// But a "local SMTP relay" (postfix on 127.0.0.1:25) is a common self-hosted email
// setup, and a blanket rule would block people. So leave an explicit escape hatch
// rather than hard-coding an allowance: set BRTEX_NOTIFY_ALLOW_LOCAL=1 to allow.
//
// Exported as AllowLocalTargetsEnv so tests can turn it on explicitly — test cases in
// both this package and the server package heavily use httptest fake receivers on
// 127.0.0.1, which the guard would otherwise block entirely.
const AllowLocalTargetsEnv = "BRTEX_NOTIFY_ALLOW_LOCAL"

func allowLocalTargets() bool {
	v := strings.TrimSpace(os.Getenv(AllowLocalTargetsEnv))
	return v == "1" || strings.EqualFold(v, "true")
}

// isBlockedDialIP reports whether the target IP falls in an address range that is
// "not allowed to deliver to by default".
//
// It rejects only loopback, link-local (including cloud metadata 169.254.169.254),
// unspecified and multicast. It does **not** reject RFC1918 private networks: a
// self-hosted internal Mattermost / SMTP relay is a very common legitimate use, and
// blocking those too would make the feature outright unusable in real environments.
// This trade-off is deliberate — the guard must block genuinely sensitive targets
// without disabling normal deployments along with them.
func isBlockedDialIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	// IPv4-mapped IPv6 (::ffff:127.0.0.1) must be restored to IPv4 before checking,
	// otherwise it's a bypass.
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}

// blockInternalDial is the Control hook of http.Transport's dialer, checking the
// target address **at connection-establishment time**.
//
// Why it's placed in the dial stage rather than only validating when the config is
// saved: this is the actual enforcement point. It covers both ways of bypassing config
// validation — DNS rebinding (resolves to a public IP at validation time, resolves to
// an internal network at actual connect time) and redirects (although we already refuse
// cross-host jumps, same-host jumps can still point the path elsewhere).
func blockInternalDial(_, address string, _ syscall.RawConn) error {
	if allowLocalTargets() {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("Could not parse target address %q", host)
	}
	if isBlockedDialIP(ip) {
		return fmt.Errorf("Refusing to deliver to a loopback/link-local address %s (if you really must deliver to a local service, set %s=1)", ip, AllowLocalTargetsEnv)
	}
	return nil
}

// notifyTransport adds just a single dial guard on top of the default Transport. It
// uses Clone to keep all the default tuning (connection pool, HTTP/2, timeouts, proxy,
// etc.), avoiding any change in other behavior just to add one check.
var notifyTransport = func() *http.Transport {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Transport{}
	}
	clone := t.Clone()
	clone.DialContext = (&net.Dialer{Timeout: 10 * time.Second, Control: blockInternalDial}).DialContext
	return clone
}()

// httpClient is the client shared by all channel deliveries.
//
// Deliberately does **not** reuse the project's global egress proxy (the server-side
// GlobalProxy): that proxy is meant for pentest target traffic and is often an unstable
// tunnel, and notification availability shouldn't be held hostage by target-network
// flakiness. IM pushes connect directly. The timeout is set to 15 seconds — a peer
// slower than that is effectively already in a failed state.
//
// Cross-host redirects are refused: this feature's delivery addresses are all of the
// "a fixed endpoint" form and normally won't redirect to another host; and these
// vendors' credentials (DingTalk's access_token, WeCom's key, Telegram's bot token)
// are **right there in the URL**, so following a cross-host jump means handing the
// credentials to the redirect target. Same-host jumps (such as appending a trailing
// slash) are still allowed.
var httpClient = &http.Client{
	Timeout:   15 * time.Second,
	Transport: notifyTransport,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("Too many redirects")
		}
		if len(via) > 0 && req.URL.Host != via[0].URL.Host {
			return fmt.Errorf("Refusing cross-host redirect (%s → %s)", via[0].URL.Host, req.URL.Host)
		}
		return nil
	},
}

// respBodyLimit caps how much of the response body is read. An abnormal peer may spit
// back an oversized response, and we only need the error code and a short error
// description to display in the delivery history.
const respBodyLimit = 8 << 10

// doJSON sends one request and returns the response body (already length-capped).
//
// When payload is nil it sends an empty body (for GET, or platforms that don't require
// a body). The keys and values in headers are appended as-is, used for the general
// Webhook's custom headers.
//
// Error classification is this function's core responsibility: network-layer failures
// and 5xx/408/429 are classed as "retryable", and the remaining 4xx as "permanent" —
// retrying a 403 just floods the logs with the same error three times.
func doJSON(ctx context.Context, method, url string, headers map[string]string, payload any) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			// A serialization failure is a local bug (wrong config field type);
			// retrying won't help.
			return nil, Permanent(fmt.Errorf("Failed to build request body: %w", err))
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		// Illegal URL — most likely the user entered the address wrong, a permanent
		// failure. Here too we must not pass err through: url.Parse's error text
		// contains the full address.
		return nil, Permanent(fmt.Errorf("Illegal request address: %s", redactRequestTarget(url)))
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		// Connection refused, DNS failure, timeout — mostly transient faults; hand them
		// to backoff retry.
		//
		// The error text must be redacted before being passed out. Reason:
		// http.Client.Do returns a *url.Error whose Error() is `Op "full URL":
		// underlying error`, and this feature's vendor credentials are **right there in
		// the URL** (DingTalk access_token, WeCom key, Feishu hook id, Telegram
		// /bot<token>/). Unredacted, the credentials would flow along this error string
		// into four places: notification_deliveries' last_error (stored in plaintext),
		// the delivery-history endpoint's response (**bypassing the channel config's
		// masking**), the server logs, and the 502 text the test-send endpoint returns
		// to the frontend.
		return nil, fmt.Errorf("Request failed: %s", redactTransportError(err))
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, respBodyLimit))
	if readErr != nil {
		return nil, fmt.Errorf("Failed to read response: %w", readErr)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return raw, nil
	}
	// 429 (rate-limited) and 408 (timeout) are worth retrying; the other 4xx are
	// config or permission problems where retrying is pointless.
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout {
		return nil, fmt.Errorf("Peer rate-limited or timed out (HTTP %d): %s", resp.StatusCode, snippet(raw))
	}
	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("Peer service error (HTTP %d): %s", resp.StatusCode, snippet(raw))
	}
	return nil, Permanent(fmt.Errorf("Peer rejected the request (HTTP %d): %s", resp.StatusCode, snippet(raw)))
}

// snippet compresses the response body into one short line of text for error messages.
// A response may contain newlines and lots of whitespace, and dumping it straight into
// last_error would wreck the delivery-history page's layout.
func snippet(raw []byte) string {
	return OneLine(string(raw), 200)
}

// redactRequestTarget compresses a delivery address to "scheme://host/…" for use in
// error messages.
//
// This is the package's single address-redaction standard, deliberately made **blunt
// enough**: everything except scheme and host is dropped. The reason is that there's
// no "general and safe" way to tell which part of a URL is the credential:
//
//	DingTalk    credential in the query          /robot/send?access_token=xxx
//	WeCom       credential in the query          /cgi-bin/webhook/send?key=xxx
//	Feishu      credential in the **last path segment**  /open-apis/bot/v2/hook/<hook_id>
//	Telegram    credential in the **middle of the path**  /bot<token>/sendMessage
//
// "Keep only the useful part" would mean patching per channel, and missing any one
// vendor would be a credential leak. Keeping the host is already enough for
// troubleshooting (DNS failing to resolve, connection failures, and bad certs can all
// be localized), and which specific robot it is is recognized from the masked tail hint
// in the channel config.
//
// On a parse failure it returns a fixed placeholder — it never echoes the original
// string back out.
func redactRequestTarget(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(address unresolvable)"
	}
	return u.Scheme + "://" + u.Host + "/…"
}

// redactTransportError strips the address out of a transport-layer error, keeping only
// the underlying cause.
//
// A *url.Error has the shape {Op, URL, Err}, and its Error() prints the URL along with
// it. Here we take the Err field explicitly, bypassing its Error() — more reliable than
// doing string replacement afterward, since replacement would have to correctly handle
// the various URL-encoded/escaped variants and is easy to miss.
func redactTransportError(err error) string {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		host := ""
		if u, parseErr := url.Parse(uerr.URL); parseErr == nil {
			host = u.Host
		}
		if uerr.Err != nil {
			return fmt.Sprintf("%s %s: %s", uerr.Op, host, uerr.Err)
		}
		return fmt.Sprintf("%s %s: unknown error", uerr.Op, host)
	}
	// A non-*url.Error (such as one returned by the redirect policy) may still carry the
	// address, so route everything through redaction.
	return redactURLsInText(err.Error())
}

// redactURLsInText replaces the http(s) addresses appearing in a piece of text with
// their redacted form.
//
// It's the fallback for errors where no structured field is available (redirect-policy
// errors, third-party library custom errors). It recognizes only the http/https prefix
// and splits on whitespace and quotes — an address won't contain either.
func redactURLsInText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		rest := s[i:]
		if strings.HasPrefix(rest, "http://") || strings.HasPrefix(rest, "https://") {
			end := len(rest)
			if j := strings.IndexAny(rest, " \t\n\"'"); j >= 0 {
				end = j
			}
			b.WriteString(redactRequestTarget(rest[:end]))
			i += end
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}
