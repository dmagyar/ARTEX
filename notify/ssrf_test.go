package notify

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

// This file covers two related hardenings:
//   ① the delivery address must not turn the server into a stepping stone to attack the
//      internal network / cloud metadata (SSRF)
//   ② the address-validation error message must not carry out credentials from the address
//
// On the test environment: many cases in this package use httptest fake receivers on
// 127.0.0.1, which the guard would block by default. So TestMain turns on
// AllowLocalTargetsEnv uniformly, while each SSRF case below explicitly clears it to
// assert the default-deny behavior.

func TestMain(m *testing.M) {
	// Let the ordinary cases connect to local fake receivers; SSRF cases clear it
	// themselves temporarily.
	_ = os.Setenv(AllowLocalTargetsEnv, "1")
	os.Exit(m.Run())
}

// TestDialGuardRejectsLoopbackByDefault is the core assertion of the SSRF guard: under
// default config, delivering to a loopback address must be rejected at the connection
// layer.
func TestDialGuardRejectsLoopbackByDefault(t *testing.T) {
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit = true
		_, _ = io.WriteString(w, `{"errcode":0}`)
	}))
	defer srv.Close()

	t.Setenv(AllowLocalTargetsEnv, "") // turn off the escape hatch = default behavior
	_, err := (dingTalkChannel{}).Send(context.Background(),
		map[string]any{"webhook": srv.URL + "/robot/send"}, Message{Items: []Item{{Severity: "high"}}})
	if err == nil {
		t.Fatal("by default, delivering to a loopback address should not be allowed")
	}
	if hit {
		t.Fatal("the request already reached the local server — the guard didn't take effect")
	}
	// The error message should guide the user on how to open it up (a local SMTP relay is
	// a legitimate configuration).
	if !strings.Contains(err.Error(), AllowLocalTargetsEnv) {
		t.Errorf("the refusal message should explain how to explicitly allow it: %v", err)
	}
}

// TestDialGuardAllowsLoopbackWhenOptedIn is the reverse case: once explicitly enabled it
// must work, otherwise legitimate deployments like a local postfix / internal relay get
// wiped out by a blanket rule.
func TestDialGuardAllowsLoopbackWhenOptedIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok"}`)
	}))
	defer srv.Close()

	t.Setenv(AllowLocalTargetsEnv, "1")
	if _, err := (dingTalkChannel{}).Send(context.Background(),
		map[string]any{"webhook": srv.URL + "/robot/send"}, Message{Items: []Item{{Severity: "high"}}}); err != nil {
		t.Fatalf("after explicitly allowing it, delivery should work: %v", err)
	}
}

func TestIsBlockedDialIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.1.2.3", "::1",
		"169.254.169.254", // cloud metadata endpoint — the main reason this function exists
		"169.254.1.1", "fe80::1",
		"0.0.0.0", "::",
		"224.0.0.1", "ff02::1",
		"::ffff:127.0.0.1", // the IPv4-mapped form must be restored before judging, or it's a bypass
		"",
	}
	for _, s := range blocked {
		if !isBlockedDialIP(net.ParseIP(s)) {
			t.Errorf("%s should be rejected", s)
		}
	}
	// RFC1918 private networks are deliberately allowed through: a self-hosted internal
	// Mattermost / SMTP relay is a common legitimate use. This assertion pins down that
	// trade-off — if someone later adds private-network blocking on a whim, this fails,
	// forcing a deliberate decision (instead of silently disabling a batch of deployments).
	allowed := []string{"10.0.0.5", "172.16.3.4", "192.168.1.10", "8.8.8.8", "2606:4700::1111"}
	for _, s := range allowed {
		if isBlockedDialIP(net.ParseIP(s)) {
			t.Errorf("%s should be allowed (private networks are common legitimate delivery targets)", s)
		}
	}
}

// TestValidateHTTPURLRejectsLiteralPrivateTargets covers the up-front hint at config time:
// a literal IP should be rejected at save time, not only when the first delivery fails.
func TestValidateHTTPURLRejectsLiteralPrivateTargets(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "")
	for _, raw := range []string{
		"http://127.0.0.1:8080/hook",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]:8080/hook",
	} {
		if err := validateHTTPURL(raw); err == nil {
			t.Errorf("%s should be rejected at config time", raw)
		}
	}
	// Public and private addresses still pass as usual (private is left to the dial stage,
	// which doesn't block it there).
	for _, raw := range []string{"https://oapi.dingtalk.com/robot/send", "http://10.0.0.9/hook"} {
		if err := validateHTTPURL(raw); err != nil {
			t.Errorf("%s should pass validation: %v", raw, err)
		}
	}
}

// TestValidateHTTPURLErrorNeverLeaksCredentials is the branch the audit flagged as missing
// from my previous round.
//
// When url.Parse fails it returns a *url.Error whose Error() contains the full original
// address. In the previous round I only redacted the error returned by
// http.Client.Do and missed here; and the "permanent-failure path" cases I added then
// (file://, gopher://, ftp://) actually all parse fine in url.Parse and go down the
// scheme branch, so being all green proved nothing about this path — it was a false
// guarantee.
func TestValidateHTTPURLErrorNeverLeaksCredentials(t *testing.T) {
	cases := []string{
		"http://127.0.0.1/%zz?access_token=" + leakProbeToken,         // illegal percent-encoding
		"https://a.example.com:port/x?access_token=" + leakProbeToken, // non-numeric port
		"http://[::1?access_token=" + leakProbeToken,                  // unbalanced brackets
	}
	for _, raw := range cases {
		// First confirm this input really does make url.Parse fail. Without this step the
		// case might, without anyone noticing, fall through to some other branch (that's
		// exactly how last round's false guarantee arose).
		if _, err := url.Parse(raw); err == nil {
			t.Errorf("%q was supposed to fail to parse, otherwise this case doesn't cover the target branch", raw)
			continue
		}
		err := validateHTTPURL(raw)
		if err == nil {
			t.Errorf("%q should fail validation", raw)
			continue
		}
		assertNoSecret(t, err.Error(), leakProbeToken)
	}
	// Confirm the channel-layer wrapper also doesn't carry the address out.
	t.Setenv(AllowLocalTargetsEnv, "")
	err := (dingTalkChannel{}).Validate(map[string]any{"webhook": cases[0]})
	if err == nil {
		t.Fatal("an illegal address should fail validation")
	}
	assertNoSecret(t, err.Error(), leakProbeToken)
}

// TestEmailDialGuardRejectsLoopbackByDefault covers the SMTP channel's dial guard.
//
// The email channel once used a bare net.Dialer, the only gap in the whole SSRF guard:
// setting host to 169.254.169.254 or 127.0.0.1 connected directly, and when
// smtp.NewClient's handshake failed it wrapped the peer's returned line into the error,
// echoed back through last_error via the delivery-history endpoint — exactly the
// semi-blind-read primitive the other channels had already closed; and the timing
// difference between "connection refused vs timeout" could be used to probe ports.
//
// This package's TestMain turns on AllowLocalTargetsEnv globally (many cases use fake
// receivers on 127.0.0.1), so this case must clear it itself — otherwise it would pass
// whether or not the guard is present, which is exactly why the gap wasn't caught by any
// test originally.
func TestEmailDialGuardRejectsLoopbackByDefault(t *testing.T) {
	f := newFakeSMTP(t)
	cfg := emailCfg(t, f, nil)

	t.Setenv(AllowLocalTargetsEnv, "") // turn off the escape hatch = default behavior
	_, err := (emailChannel{}).Send(context.Background(), cfg, singleMsg())
	if err == nil {
		t.Fatal("by default, delivering email to a loopback address should not be allowed")
	}
	// The connection should never even be established: the guard stops it in the Control
	// hook, so EHLO is never sent.
	if f.sawCommand("EHLO") || f.sawCommand("HELO") {
		t.Fatal("the SMTP session was already established — the guard didn't take effect")
	}
	// The error message should guide the user on how to open it up (a local postfix relay
	// is a legitimate configuration).
	if !strings.Contains(err.Error(), AllowLocalTargetsEnv) {
		t.Errorf("the refusal message should explain how to explicitly allow it: %v", err)
	}
}

// TestEmailDialGuardAllowsLoopbackWhenOptedIn is the paired reverse case: once explicitly
// enabled, delivery must work normally. Self-hosted internal SMTP / a local relay is a
// very common deployment; the guard can't apply a blanket ban.
func TestEmailDialGuardAllowsLoopbackWhenOptedIn(t *testing.T) {
	f := newFakeSMTP(t)
	cfg := emailCfg(t, f, nil)

	t.Setenv(AllowLocalTargetsEnv, "1")
	if _, err := (emailChannel{}).Send(context.Background(), cfg, singleMsg()); err != nil {
		t.Fatalf("after explicitly allowing it, local SMTP should be deliverable: %v", err)
	}
	if !f.sawCommand("EHLO") {
		t.Fatal("no EHLO seen — the session wasn't really established")
	}
}
