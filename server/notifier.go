package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/notify"
)

// Global settings keys (stored in the settings key/value table, so no new table is needed).
const (
	// settingNotifyEnabled is the master switch for notifications. On by default: it's for
	// stopping the bleeding with one click during maintenance, not a precondition for the feature
	// — the real precondition is "is a channel configured".
	settingNotifyEnabled = "notify_enabled"
	// settingNotifyPublicBaseURL is the external address used to build the finding-detail
	// read-back link (e.g. https://artex.example.com). Left empty, messages carry no link button.
	// The project had no reusable external-address setting, so this adds one.
	settingNotifyPublicBaseURL = "notify_public_base_url"
	// settingNotifyDigestMinutes is the digest-mode period (minutes).
	settingNotifyDigestMinutes = "notify_digest_interval_min"
)

const (
	// notifyTick is the delivery engine's polling interval. 3 seconds caps how real-time the
	// engine can be, and is the main source of latency between "a finding is stored" and "the
	// message lands in the IM".
	notifyTick = 3 * time.Second
	// notifyLease is the lease taken when claiming a delivery. It must be far larger than the
	// worst-case time of a single delivery (the notify package's HTTP client times out at 15
	// seconds), otherwise the same row can end up delivered by two dispatchers at once.
	notifyLease = 3 * time.Minute
	// notifyFanOutPerTick caps how many events are fanned out per tick, so enabling a channel for
	// the first time doesn't expand the entire historical backlog into delivery jobs at once.
	notifyFanOutPerTick = 200
	// notifyDefaultDigestMinutes is the default digest period.
	notifyDefaultDigestMinutes = 30
	// notifyUnlimitedBurstPerTick is the per-tick delivery cap for a channel with no rate limit
	// set. It exists so that "a channel configured as unlimited + one scan finding thousands of
	// findings" can't turn a single loop iteration into a long block.
	notifyUnlimitedBurstPerTick = 50
	// notifyMaxSendsPerChannelPerTick is how many deliveries one channel may send per tick at most.
	//
	// The cap is derived backwards from the **lease duration**: claiming stamps the row with a
	// lease (notifyLease = 3 minutes), so if the serially delivered count in one tick grows enough
	// that the worst-case time exceeds the lease, the last few rows expire before they're sent.
	// Within a single process that's harmless (Run is one serial goroutine and a tick never
	// re-enters), but with **two processes on the same database**, the peer reclaims lease-expired
	// rows and sends them again, increments attempts twice, and marks them failed while the
	// original process is still delivering them.
	//
	// Choosing the value: a 3-minute lease / a 30-second per-send timeout = 6 uses up the lease
	// **exactly** with zero headroom, so it's unusable; 5 keeps the worst case at 150 seconds with
	// 30 seconds to spare. TestNotifyTickBudgetFitsWithinLease pins this relationship — changing
	// notifyLease, notifySendTimeout or this value fails that assertion.
	notifyMaxSendsPerChannelPerTick = 5
	// notifySendTimeout is the per-delivery timeout. It also determines the constant above: their
	// product must not exceed notifyLease, see TestNotifyTickBudgetFitsWithinLease.
	notifySendTimeout = 30 * time.Second
)

// notifyBackoff is the backoff sequence for failed retries, indexed by attempts already made.
// Its 3 chances (the first attempt included) line up with db.MaxNotifyAttempts; change them together.
var notifyBackoff = []time.Duration{
	time.Second,
	5 * time.Second,
	30 * time.Second,
}

// Notifier is the delivery engine for finding notifications.
//
// It runs as its own goroutine alongside Scheduler (see server.New). Deliberately not reusing
// Scheduler's tick: notifications have a real-time requirement (3 seconds) that differs from the
// triggers' business rhythm, and the two must not drag each other down — a stalled notification
// shouldn't affect agent triggering.
type Notifier struct {
	s  *Server
	pg *db.DB

	// mu guards buckets. There are few channels and little contention, so one mutex is enough —
	// a finer-grained structure isn't worth it.
	mu      sync.Mutex
	buckets map[int64]*notifyBucket
}

// notifyBucket is the token bucket for one channel.
//
// A token bucket rather than a "count per minute, then reset" sliding window, because the
// window's boundary behaviour is awful: sending a full 20 at the end of one window and another 20
// an instant later looks like 40 within a second to the platform and gets rate limited; a token
// bucket refills at a constant rate and avoids that burst by construction.
type notifyBucket struct {
	tokens   float64
	lastFill time.Time
}

func newNotifier(s *Server) *Notifier {
	return &Notifier{s: s, pg: s.m.pg, buckets: map[int64]*notifyBucket{}}
}

// Run loops until ctx ends. Started once by server.New.
func (n *Notifier) Run(ctx context.Context) {
	if n.pg == nil {
		return
	}
	t := time.NewTicker(notifyTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.step(ctx)
		}
	}
}

// step runs one round: fan out new events first, then deliver whatever is due.
//
// A failure in any step is only logged, never allowed to break the loop — a notification
// subsystem fault must never escalate into a process-level problem. Each tick is independent, so
// the next round retries naturally.
func (n *Notifier) step(ctx context.Context) {
	if !n.enabled() {
		return
	}
	if _, _, err := n.pg.FanOutPendingEvents(ctx, notifyFanOutPerTick); err != nil {
		log.Printf("[notify] failed to dispatch event: %v", err)
		return
	}
	channels, err := n.pg.ListNotificationChannels(ctx)
	if err != nil {
		log.Printf("[notify] failed to read channels: %v", err)
		return
	}
	baseURL := n.publicBaseURL()
	for _, ch := range channels {
		if !ch.IsEnabled() {
			continue
		}
		// The token bucket's unit is the **number of messages** (equal to the number of HTTP
		// requests), not the number of findings. In realtime mode the two coincide (one finding per
		// message); in digest mode a whole batch of findings becomes a single message, so it spends
		// just one token.
		//
		// Both modes ask the token bucket first and only then claim within the allowance — the
		// order must not be reversed, or a delivery turned away by rate limiting would already have
		// burned retry attempts.
		now := time.Now()
		if ch.Mode == db.NotifyModeDigest {
			tokens, claimLimit := digestTickPlan()
			if n.takeTokens(ch.ID, ch.RatePerMin, tokens, now) <= 0 {
				continue
			}
			n.stepDigest(ctx, ch, claimLimit, baseURL)
			continue
		}
		allow := n.takeTokens(ch.ID, ch.RatePerMin, notifyMaxSendsPerChannelPerTick, now)
		if allow <= 0 {
			continue
		}
		n.stepRealtime(ctx, ch, allow, baseURL)
	}
}

// digestTickPlan returns the token spend and the batch-size ceiling for a digest channel this tick.
//
// The two return values are **two different units**, which is exactly why this is its own function:
//
//   - tokens is a message count. A batch of findings becomes one message and one HTTP request, so
//     it is always 1. rate_per_min therefore still applies to digest (at most this many digest
//     messages per minute).
//   - claimLimit is the maximum number of findings the batch may hold. It's bounded only by the
//     memory ceiling and has nothing to do with the request budget.
//
// We once passed the per-tick request budget (notifyMaxSendsPerChannelPerTick, derived backwards
// from the lease) straight down as the batch size, in order to make rate_per_min apply to digest.
// The result: a channel with rate_per_min=20 only refills 1 token inside a 3-second tick, so each
// digest message carried just 1 finding — digest degraded into "realtime push with digest
// wording", readers got a stream of "1 new finding in the last 30 minutes", and
// db.MaxDigestBatchSize was never reachable.
//
// This symptom isn't easy to catch in an end-to-end test (existing cases hand stepDigest a
// manually large enough limit, bypassing the allowance math in step), so the decision is collected
// here and pinned directly by TestDigestTickPlanDecouplesBatchSizeFromSendBudget.
func digestTickPlan() (tokens, claimLimit int) {
	return 1, db.MaxDigestBatchSize
}

// stepRealtime claims and delivers a channel's realtime jobs, one finding per message.
func (n *Notifier) stepRealtime(ctx context.Context, ch *db.NotificationChannel, allow int, baseURL string) {
	deliveries, err := n.pg.ClaimRealtimeDeliveries(ctx, ch.ID, allow, notifyLease)
	if err != nil {
		log.Printf("[notify] failed to claim realtime delivery channel=%d: %v", ch.ID, err)
		return
	}
	if len(deliveries) == 0 {
		return
	}
	channel, cfg, ok := n.adapt(ch)
	if !ok {
		_ = n.pg.FailDeliveries(ctx, deliveryIDs(deliveries), fmt.Sprintf("Channel type %q is not registered", ch.Kind))
		return
	}
	for _, dl := range deliveries {
		msg, err := n.renderSingle(ctx, dl, baseURL)
		if err != nil {
			// A render failure is a local data problem; retrying won't make it better.
			_ = n.pg.FailDeliveries(ctx, []int64{dl.ID}, err.Error())
			continue
		}
		n.send(ctx, channel, cfg, msg, []*db.NotificationDelivery{dl})
	}
}

// stepDigest aggregates a channel's pending deliveries into one message once the batch is due.
func (n *Notifier) stepDigest(ctx context.Context, ch *db.NotificationChannel, allow int, baseURL string) {
	window := n.digestInterval()
	due, err := n.pg.DigestBatchDue(ctx, ch.ID, window)
	if err != nil {
		log.Printf("[notify] failed to evaluate digest batch channel=%d: %v", ch.ID, err)
		return
	}
	if !due {
		return
	}
	deliveries, err := n.pg.ClaimDigestBatch(ctx, ch.ID, allow, notifyLease)
	if err != nil {
		log.Printf("[notify] failed to claim digest batch channel=%d: %v", ch.ID, err)
		return
	}
	if len(deliveries) == 0 {
		return
	}
	channel, cfg, ok := n.adapt(ch)
	if !ok {
		_ = n.pg.FailDeliveries(ctx, deliveryIDs(deliveries), fmt.Sprintf("Channel type %q is not registered", ch.Kind))
		return
	}
	msg, included, err := n.renderBatch(ctx, deliveries, baseURL, int(window.Minutes()))
	if err != nil {
		_ = n.pg.FailDeliveries(ctx, deliveryIDs(deliveries), err.Error())
		return
	}
	// Deliveries whose snapshot was broken and didn't make it into the message must be explicitly
	// failed. Otherwise they'd sit outside included, in neither the message nor the failed list — on
	// a successful send their status would be missed by the later bulk marking and they'd stay
	// stuck in sending until the lease expired and they were reclaimed over and over.
	if skipped := excludeDeliveries(deliveries, included); len(skipped) > 0 {
		reason := "Event snapshot could not be parsed; this finding cannot be rendered into a message"
		if fErr := n.pg.FailDeliveries(ctx, deliveryIDs(skipped), reason); fErr != nil {
			log.Printf("[notify] failed to mark bad-snapshot delivery channel=%s ids=%v: %v", ch.Kind, deliveryIDs(skipped), fErr)
		}
		log.Printf("[notify] skipping %d deliveries whose snapshots could not be parsed channel=%d", len(skipped), ch.ID)
	}
	// Only what made it into the message goes to send: included[i] corresponds exactly to
	// msg.Items[i], and send relies on that correspondence to apply "the channel reported it fit the
	// first K items" to the right delivery rows.
	n.send(ctx, channel, cfg, msg, included)
}

// send delivers and moves state along based on the outcome.
//
// Deliveries in the same batch (possibly dozens in digest mode) share one send outcome: either
// they all arrive, or the whole batch retries. No per-item retries — a digest message is a single
// message, and resending only part of it would scramble the batch semantics.
//
// The one exception is **segmentation caused by the channel's length limit**: when the channel
// reports that it actually fit only the first K items, item K+1 onward must be held for the next
// batch instead of being marked successful along with the rest. Otherwise those truncated findings
// would be in neither the message nor the failed list — gone entirely.
func (n *Notifier) send(ctx context.Context, channel notify.Channel, cfg map[string]any, msg notify.Message, deliveries []*db.NotificationDelivery) {
	// Cap each individual send so one stalled channel can't drag down every remaining channel this round.
	sendCtx, cancel := context.WithTimeout(ctx, notifySendTimeout)
	defer cancel()
	delivered, err := channel.Send(sendCtx, cfg, msg)
	if err == nil && delivered > 0 {
		if delivered > len(deliveries) {
			// The count a channel reports can't exceed the number of deliveries; if it happens, the
			// render layer miscounted. Treat everything as delivered and log the problem — better
			// than writing a mess into the records.
			log.Printf("[notify] channel reported %d delivered, exceeding %d deliveries channel=%s; treating all as delivered",
				delivered, len(deliveries), channel.Kind())
			delivered = len(deliveries)
		}
		sent, rest := deliveries[:delivered], deliveries[delivered:]
		if err := n.pg.MarkDeliveriesSent(ctx, deliveryIDs(sent)); err != nil {
			log.Printf("[notify] failed to mark delivered channel=%s ids=%v: %v", channel.Kind(), deliveryIDs(sent), err)
		}
		if len(rest) > 0 {
			// This message hit the channel's length limit: put the rest straight back in the queue
			// for the next tick to continue. Use DeferDeliveries rather than RescheduleDeliveries —
			// this isn't a failure and must not spend the retry budget (claiming already optimistically
			// incremented it, and that path decrements it back).
			if err := n.pg.DeferDeliveries(ctx, deliveryIDs(rest),
				fmt.Sprintf("This message reached the channel length limit; only the first %d were delivered, the rest remain for the next batch", delivered)); err != nil {
				log.Printf("[notify] failed to enqueue segmented continuation channel=%s ids=%v: %v", channel.Kind(), deliveryIDs(rest), err)
			}
		}
		return
	}
	if err == nil {
		// The channel neither errored nor said how many it delivered. Treat it as a failure (with
		// backoff) so the delivery isn't reclaimed over and over yet never markable.
		err = fmt.Errorf("Channel did not report the number delivered (delivered=%d)", delivered)
	}

	// Failure handling is decided **per item**, not by the batch's maximum attempt count.
	//
	// This used to be `if maxAttempts(deliveries) >= MaxNotifyAttempts`, condemning the whole batch,
	// but the items in a batch don't share an attempt count: an old delivery that already retried
	// twice (attempts=2) would drag brand-new deliveries in the same batch (attempts=1) into failed
	// too — a fresh finding lost permanently without using a single retry, the exact opposite of the
	// intent that old rows shouldn't sink new ones.
	permanent := notify.IsPermanent(err)
	var failIDs, exhaustedIDs []int64
	byDelay := map[time.Duration][]int64{}
	for _, dl := range deliveries {
		switch {
		case permanent:
			failIDs = append(failIDs, dl.ID)
		case dl.Attempts >= db.MaxNotifyAttempts:
			exhaustedIDs = append(exhaustedIDs, dl.ID)
		default:
			delay := notifyBackoff[min(dl.Attempts, len(notifyBackoff)-1)]
			byDelay[delay] = append(byDelay[delay], dl.ID)
		}
	}

	if len(failIDs) > 0 {
		if fErr := n.pg.FailDeliveries(ctx, failIDs, err.Error()); fErr != nil {
			log.Printf("[notify] error marking failed status channel=%s ids=%v: %v", channel.Kind(), failIDs, fErr)
		}
	}
	if len(exhaustedIDs) > 0 {
		reason := fmt.Sprintf("Still failing after %d retries: %s", db.MaxNotifyAttempts, err)
		if fErr := n.pg.FailDeliveries(ctx, exhaustedIDs, reason); fErr != nil {
			log.Printf("[notify] error marking failed status channel=%s ids=%v: %v", channel.Kind(), exhaustedIDs, fErr)
		}
	}
	// Requeue grouped by delay: there are only 3 backoff tiers, so the number of groups is
	// inherently tiny and there's no need to issue one UPDATE per item (that would turn a 500-item
	// batch into 500 round trips).
	for delay, group := range byDelay {
		if rErr := n.pg.RescheduleDeliveries(ctx, group, delay, err.Error()); rErr != nil {
			log.Printf("[notify] failed to requeue delivery channel=%s ids=%v: %v", channel.Kind(), group, rErr)
		}
	}
	if len(failIDs)+len(exhaustedIDs) > 0 {
		log.Printf("[notify] delivery failed channel=%d kind=%s permanent=%d retries-exhausted=%d pending-retry=%d: %s",
			deliveries[0].ChannelID, channel.Kind(), len(failIDs), len(exhaustedIDs), len(byDelay), err)
	}
}

// excludeDeliveries returns the entries in all that aren't in keep (compared by pointer identity).
// It finds the deliveries that "didn't make it into the message" — they must be explicitly
// disposed of, not left in a grey area.
func excludeDeliveries(all, keep []*db.NotificationDelivery) []*db.NotificationDelivery {
	inKeep := make(map[*db.NotificationDelivery]bool, len(keep))
	for _, dl := range keep {
		inKeep[dl] = true
	}
	var out []*db.NotificationDelivery
	for _, dl := range all {
		if !inKeep[dl] {
			out = append(out, dl)
		}
	}
	return out
}

// adapt fetches the channel implementation and parses its configuration.
// ok=false means the type isn't registered, and the delivery should fail outright rather than retry forever.
func (n *Notifier) adapt(ch *db.NotificationChannel) (notify.Channel, map[string]any, bool) {
	channel, ok := notify.Get(ch.Kind)
	if !ok {
		return nil, nil, false
	}
	var cfg map[string]any
	if len(ch.Config) > 0 {
		// When config parsing fails, hand back an empty map: the channel's own Validate will report
		// which field is missing, and that error guides the user to a fix far better than a JSON
		// parse error would.
		_ = json.Unmarshal(ch.Config, &cfg)
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	return channel, cfg, true
}

// renderSingle renders a single-finding message.
func (n *Notifier) renderSingle(ctx context.Context, dl *db.NotificationDelivery, baseURL string) (notify.Message, error) {
	snap, err := parseSnapshot(dl)
	if err != nil {
		return notify.Message{}, err
	}
	item, err := n.itemFor(ctx, snap, baseURL)
	if err != nil {
		return notify.Message{}, err
	}
	return notify.Message{Items: []notify.Item{item}, HomeURL: baseURL}, nil
}

// renderBatch renders the digest message. It parses snapshots one at a time — one broken entry
// only skips that entry, rather than dragging the whole digest down with it.
//
// The returned included **corresponds exactly, one-to-one, with msg.Items** (delivery i ↔ item i).
// This correspondence is a hard requirement: the caller uses "the channel reported it fit the first
// K items" to decide which K deliveries to mark delivered. If this function skipped a broken
// snapshot without also dropping that delivery from included, the indices would shift — bad items
// that should have failed would be marked delivered while good ones got judged as undelivered.
// The broken ones are explicitly failed by the caller; see stepDigest.
func (n *Notifier) renderBatch(ctx context.Context, deliveries []*db.NotificationDelivery, baseURL string, windowMinutes int) (notify.Message, []*db.NotificationDelivery, error) {
	items := make([]notify.Item, 0, len(deliveries))
	included := make([]*db.NotificationDelivery, 0, len(deliveries))
	for _, dl := range deliveries {
		snap, err := parseSnapshot(dl)
		if err != nil {
			// A broken snapshot goes neither into the message nor into included — disposing of it is
			// the caller's job (explicitly marked failed, not smuggled through among "delivered").
			log.Printf("[notify] skipping an unparseable snapshot in the digest batch delivery=%d: %v", dl.ID, err)
			continue
		}
		item, err := n.itemFor(ctx, snap, baseURL)
		if err != nil {
			return notify.Message{}, nil, err
		}
		items = append(items, item)
		included = append(included, dl)
	}
	if len(items) == 0 {
		return notify.Message{}, nil, fmt.Errorf("All %d deliveries in the digest batch were unparseable", len(deliveries))
	}
	return notify.Message{
		Items:         items,
		Batch:         true,
		WindowMinutes: windowMinutes,
		HomeURL:       baseURL,
	}, included, nil
}

// itemFor renders an event snapshot into a pending push item, resolving asset names and the detail read-back link along the way.
func (n *Notifier) itemFor(ctx context.Context, snap notify.Snapshot, baseURL string) (notify.Item, error) {
	assets, err := n.pg.NotificationAssetNames(ctx, snap.AssetIDs)
	if err != nil {
		// Failing to resolve an asset name must not block the push: a missing name is far less
		// serious than no notification at all — the message just has one less asset line.
		log.Printf("[notify] failed to parse asset name finding=%d: %v", snap.FindingID, err)
	}
	item := notify.Item{
		FindingID:  snap.FindingID,
		Name:       snap.Name,
		VulnClass:  snap.VulnClass,
		Severity:   snap.Severity,
		Summary:    snap.Summary,
		Assets:     assets,
		FromStatus: snap.FromStatus,
		ToStatus:   snap.ToStatus,
	}
	if baseURL != "" {
		// See the detail-page route in web/src/app/(main)/function/findings/detail/page.tsx,
		// which reads the finding id from the query parameter id.
		item.DetailURL = fmt.Sprintf("%s/function/findings/detail?id=%d", baseURL, snap.FindingID)
	}
	return item, nil
}

// takeTokens takes **at most want** tokens from the channel's token bucket and returns how many
// it actually got.
//
// One token = one message (one HTTP request). In realtime mode callers pass however many they
// want; in digest mode a whole batch of findings sends only one message, so pass 1.
//
// Bucket capacity is that channel's per-minute cap, refilled at a constant rate. ratePerMin<=0
// means no rate limiting, and returns a finite but large enough value so a single loop iteration
// can't be dragged out by an unbounded backlog.
//
// The want cap is required: without it the only option is to drain the bucket entirely, and
// callers have their own per-tick cap, so tokens taken beyond need go unused and vanish before the
// next refill — the accumulated burst capacity would never be reachable, and even "no pending
// deliveries at all this round" would still be charged.
func (n *Notifier) takeTokens(channelID int64, ratePerMin, want int, now time.Time) int {
	if want <= 0 {
		return 0
	}
	if ratePerMin <= 0 {
		return min(want, notifyUnlimitedBurstPerTick)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	b := n.buckets[channelID]
	if b == nil {
		b = &notifyBucket{tokens: float64(ratePerMin), lastFill: now}
		n.buckets[channelID] = b
	}
	// Refill by real elapsed time, at a rate of ratePerMin/60 per second.
	if elapsed := now.Sub(b.lastFill).Seconds(); elapsed > 0 {
		b.tokens = minF(float64(ratePerMin), b.tokens+elapsed*float64(ratePerMin)/60)
		b.lastFill = now
	}
	// Add a tiny epsilon before truncating: token counts accumulate as floats, so filling in two
	// steps can turn 0.5 + 0.5 into 0.9999999999, and a bare int() would truncate that to 0 — a
	// bucket that is mathematically full yet hands out no token. 1e-9 is far smaller than one
	// token, so it won't mask a genuine shortfall.
	take := min(int(b.tokens+1e-9), want)
	if take <= 0 {
		return 0
	}
	b.tokens -= float64(take)
	return take
}

// enabled reads the master switch.
func (n *Notifier) enabled() bool {
	return n.pg.GetBool(settingNotifyEnabled, true)
}

// publicBaseURL returns the external address used for read-back links, with any trailing slash trimmed.
func (n *Notifier) publicBaseURL() string {
	v, ok, err := n.pg.GetSetting(settingNotifyPublicBaseURL)
	if err != nil || !ok {
		return ""
	}
	return trimTrailingSlash(v)
}

// digestInterval returns the digest period, falling back to the default when invalid or unset.
func (n *Notifier) digestInterval() time.Duration {
	v, ok, err := n.pg.GetSetting(settingNotifyDigestMinutes)
	if err != nil || !ok {
		return time.Duration(notifyDefaultDigestMinutes) * time.Minute
	}
	m := 0
	if _, err := fmt.Sscanf(v, "%d", &m); err != nil || m <= 0 {
		return time.Duration(notifyDefaultDigestMinutes) * time.Minute
	}
	return time.Duration(m) * time.Minute
}

// parseSnapshot parses the snapshot of the event a delivery corresponds to.
func parseSnapshot(dl *db.NotificationDelivery) (notify.Snapshot, error) {
	var snap notify.Snapshot
	if len(dl.Snapshot) == 0 {
		return snap, fmt.Errorf("Event snapshot of delivery %d is empty", dl.ID)
	}
	if err := json.Unmarshal(dl.Snapshot, &snap); err != nil {
		return snap, fmt.Errorf("Failed to parse the event snapshot of delivery %d: %w", dl.ID, err)
	}
	if snap.Kind == "" {
		// The event row is authoritative for the event type; the copy in the snapshot may have been written by an older version.
		snap.Kind = dl.EventKind
	}
	return snap, nil
}

func deliveryIDs(deliveries []*db.NotificationDelivery) []int64 {
	out := make([]int64, 0, len(deliveries))
	for _, dl := range deliveries {
		out = append(out, dl.ID)
	}
	return out
}

func trimTrailingSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

func minF(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}
