package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"time"
)

// dingTalkChannel implements the DingTalk custom robot.
//
// Platform characteristics (which drive the trade-offs here):
//   - A single robot is rate-limited to 20 messages/minute; over-sends are silently
//     dropped (HTTP may still return 200), so rate limiting must happen on the
//     client — see DefaultRatePerMin.
//   - Security settings offer three options: signing / custom keyword / IP
//     allowlist. Signing is the only one that doesn't depend on the message
//     content, so only signing is supported (a plain webhook with none of the
//     three enabled is also supported).
//   - Both success and failure return HTTP 200, distinguished by the errcode in the
//     body — not checking errcode would record failed deliveries as successes.
type dingTalkChannel struct{}

func (dingTalkChannel) Kind() string { return KindDingTalk }

func (dingTalkChannel) DefaultRatePerMin() int { return 20 }

// The DingTalk Webhook URL carries an access_token and is itself a credential, so
// it is masked in its entirety.
func (dingTalkChannel) SecretKeys() []string { return []string{"webhook", "secret"} }

// The destination is the DingTalk Webhook URL itself; changing the address must
// also re-declare the signing secret for the new address.
func (dingTalkChannel) DestinationKeys() []string { return []string{"webhook"} }

func (dingTalkChannel) Validate(cfg map[string]any) error {
	hook := cfgString(cfg, "webhook")
	if hook == "" {
		return errors.New("Missing Webhook address")
	}
	if err := validateHTTPURL(hook); err != nil {
		return fmt.Errorf("Invalid Webhook address: %w", err)
	}
	return nil
}

// Send delivers one message. When there is a back-link and it's a single item, it
// uses an ActionCard (with a button); otherwise it uses markdown.
func (c dingTalkChannel) Send(ctx context.Context, cfg map[string]any, m Message) (int, error) {
	hook := cfgString(cfg, "webhook")
	if err := c.Validate(cfg); err != nil {
		return 0, Permanent(err)
	}
	endpoint, err := dingTalkSignedURL(hook, cfgString(cfg, "secret"), time.Now())
	if err != nil {
		return 0, Permanent(err)
	}

	title := markdownTitle(m)
	// DingTalk's markdown body has no explicit byte limit, but we still cap it to
	// avoid evidence fields ballooning unexpectedly.
	text, kept := markdownBody(m, 20000)

	var payload any
	if !m.Batch && len(m.Items) == 1 && m.Items[0].DetailURL != "" {
		payload = map[string]any{
			"msgtype": "actionCard",
			"actionCard": map[string]any{
				"title":          title,
				"text":           text,
				"btnOrientation": "0",
				"singleTitle":    "View details",
				"singleURL":      m.Items[0].DetailURL,
			},
		}
	} else {
		payload = map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]any{"title": title, "text": text},
		}
	}

	raw, err := doJSON(ctx, "POST", endpoint, nil, payload)
	if err != nil {
		return 0, err
	}
	// DingTalk hides business errors inside a 200 response.
	var res struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return 0, fmt.Errorf("Failed to parse DingTalk response: %w (%s)", err, snippet(raw))
	}
	if res.ErrCode != 0 {
		// 301000 is signature verification failure and 310000 is a keyword
		// mismatch — both are configuration errors that retrying won't fix.
		return 0, Permanent(fmt.Errorf("DingTalk returned error %d: %s", res.ErrCode, res.ErrMsg))
	}
	return kept, nil
}

// dingTalkSignedURL appends timestamp and sign parameters to the webhook according
// to the official signing rules.
//
// The rule: string-to-sign = timestamp + "\n" + secret, and the HMAC-SHA256
// **key is also the secret**; the result is base64-encoded and then URL-encoded.
// The timestamp is in milliseconds. When secret is empty it returns the URL
// unchanged, to support robots without signing enabled.
func dingTalkSignedURL(hook, secret string, now time.Time) (string, error) {
	if secret == "" {
		return hook, nil
	}
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "\n" + secret))
	sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	u, err := url.Parse(hook)
	if err != nil {
		// Don't pass err through: url.Parse's error text carries the full URL
		// (including the access_token).
		return "", fmt.Errorf("Failed to parse Webhook address: %s", redactRequestTarget(hook))
	}
	q := u.Query()
	q.Set("timestamp", ts)
	q.Set("sign", sign)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// validateHTTPURL checks that the address is usable and its scheme is supported,
// and applies an internal-network check for literal-IP destinations.
//
// Two subtleties:
//
//  1. **Error messages must be redacted.** url.Parse itself returns a *url.Error,
//     whose Error() carries the **full original URL**, and the URLs for these
//     platforms embed credentials (DingTalk's access_token, WeCom's key,
//     Telegram's bot token, Feishu's hook id). This used to `return err` directly,
//     so the "invalid address format" error leaked the credentials out into the
//     test endpoint's 400 response, the last_error persisted on every delivery,
//     the server logs, and the delivery-history endpoint.
//
//  2. **A literal IP is judged internal directly**, while hostnames are left to the
//     dial stage (blockInternalDial is the actual enforcement point and also covers
//     DNS rebinding). Doing it once here is so the user gets a hint when saving the
//     config rather than only after the first delivery fails.
//
// Restricting the scheme is defensive: things like file:///gopher:// make
// http.Client behave unexpectedly (already blocked by the scheme check, but there's
// no reason to widen that surface).
func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("Address could not be resolved (%s)", redactRequestTarget(raw))
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("Only http/https is supported, got %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("Missing hostname")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && isBlockedDialIP(ip) && !allowLocalTargets() {
		return fmt.Errorf("Refusing to deliver to a loopback/link-local address %s (if you really must deliver to a local service, set %s=1)", ip, AllowLocalTargetsEnv)
	}
	return nil
}
