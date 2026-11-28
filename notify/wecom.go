package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// weComMarkdownLimit is the hard limit (in bytes, not characters) for the markdown content
// of a WeCom group robot. It's the tightest limit of all six channels and the main reason
// TruncateBytes exists.
const weComMarkdownLimit = 4096

// weComChannel implements the WeCom group robot.
//
// Platform characteristics:
//   - It authenticates solely by the key in the URL and doesn't support signing — so the
//     webhook address is itself the entire credential.
//   - markdown content is capped at 4096 **bytes**, and being too long gets the whole
//     message rejected (not truncated). A Chinese character is 3 bytes, so the body is only
//     about a thousand characters, and it must be truncated on the client.
//   - Rate-limited to 20 messages/minute, likewise handled by client-side rate limiting.
type weComChannel struct{}

func (weComChannel) Kind() string { return KindWeCom }

func (weComChannel) DefaultRatePerMin() int { return 20 }

// WeCom has only one credential, the Webhook (the key in the URL), and it doesn't support
// signing — the whole address is the entire credential, with no other field needing masking.
func (weComChannel) SecretKeys() []string { return []string{"webhook"} }

// WeCom has only the one Webhook field, which is both the destination and the credential,
// so there's no "credential left behind after a change of address" to speak of.
func (weComChannel) DestinationKeys() []string { return []string{"webhook"} }

func (weComChannel) Validate(cfg map[string]any) error {
	hook := cfgString(cfg, "webhook")
	if hook == "" {
		return errors.New("Missing Webhook address")
	}
	if err := validateHTTPURL(hook); err != nil {
		return fmt.Errorf("Invalid Webhook address: %w", err)
	}
	return nil
}

func (c weComChannel) Send(ctx context.Context, cfg map[string]any, m Message) (int, error) {
	if err := c.Validate(cfg); err != nil {
		return 0, Permanent(err)
	}
	// A digest batch can be long (50 items × one line each + prefixes), so 4096 bytes is
	// easily exceeded. Truncate here rather than rely on a platform error: being rejected
	// means the whole batch is lost, while truncating at least delivers the first several.
	content, kept := markdownBody(m, weComMarkdownLimit)
	payload := map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]any{"content": content},
	}
	raw, err := doJSON(ctx, "POST", cfgString(cfg, "webhook"), nil, payload)
	if err != nil {
		return 0, err
	}
	var res struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return 0, fmt.Errorf("Failed to parse WeCom response: %w (%s)", err, snippet(raw))
	}
	if res.ErrCode != 0 {
		// 45009 means the API call limit was exceeded — the platform's rate-limit window
		// rolls, so retrying after backoff is effective, and it's explicitly classed as
		// retryable. Reaching here means the client's rate_per_min is configured too
		// aggressively; retrying is only a backstop, and the real fix is to lower this
		// channel's rate limit.
		if res.ErrCode == 45009 {
			return 0, fmt.Errorf("WeCom rate-limited %d: %s", res.ErrCode, res.ErrMsg)
		}
		// 93000 means the webhook key is invalid — a permanent failure, retrying won't fix it.
		return 0, Permanent(fmt.Errorf("WeCom returned error %d: %s", res.ErrCode, res.ErrMsg))
	}
	return kept, nil
}
