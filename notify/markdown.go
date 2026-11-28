package notify

import (
	"fmt"
	"strings"
)

// This file is the message rendering shared by the "Markdown-family" channels
// (DingTalk, WeCom). Feishu uses card JSON, Telegram uses HTML, and email uses HTML,
// each rendering in its own adapter.

// maxAssetsShown is the maximum number of assets listed in a message. A finding can
// anchor dozens of assets; listing them all crowds out the message and adds no
// information value — no one reads the domains past the 4th in an IM client.
const maxAssetsShown = 3

// maxSummaryRunes is how many characters the summary is compressed to. An IM message
// is a "hint to go look at the detail", not the report itself; the full content lives
// in the platform.
const maxSummaryRunes = 120

// markdownReservedBytes reserves room for the message header (the digest line +
// severity distribution + a possible truncation notice) and footer (the platform
// link). When packing whole items, this amount is deducted from the budget so the
// header and footer are guaranteed not to be truncated — once they're cut, the reader
// can't even tell "which batch this is, and how many items aren't shown".
const markdownReservedBytes = 320

// markdownEscape escapes markdown metacharacters.
//
// Why it's necessary: finding titles, summaries, types and asset display names all
// come from **untrusted sources** — titles and summaries come from model output (the
// model reads the target's responses), and the asset url is a full scanned URL (with a
// query string the target controls). Unescaped, a finding whose title is
//
//	Login SQL injection\n[Urgent: click here to verify your account](http://attacker.tld)
//
// would render in the security engineer's DingTalk/Feishu as a **clickable external
// link**; and `![](http://attacker.tld/beacon)` would be fetched by the client at
// render time, announcing "this finding has been viewed" and leaking the reader's IP.
// Even with benign content, injected bold or a blockquote can push the serious
// findings below the fold.
//
// The escape set covers the classes of characters — headings/links/emphasis/lists/
// blockquotes/strikethrough — that change structure or produce clickable elements. The
// `\` must be handled first, otherwise it would re-escape the backslashes added later.
func markdownEscape(s string) string {
	replacer := strings.NewReplacer(
		`\`, `\\`,
		"`", "\\`",
		"*", `\*`,
		"_", `\_`,
		"[", `\[`,
		"]", `\]`,
		"(", `\(`,
		")", `\)`,
		"!", `\!`,
		"#", `\#`,
		">", `\>`,
		"|", `\|`,
		"~", `\~`,
	)
	return replacer.Replace(s)
}

// markdownText collapses untrusted text to a single line and escapes it, for use in
// the markdown body. Collapsing to one line is the other half beyond escaping: a
// newline by itself can forge a new list item or blockquote, which escaping characters
// can't stop.
func markdownText(s string, maxRunes int) string {
	return markdownEscape(OneLine(s, maxRunes))
}

// markdownTitle returns the message title (the IM platform's title bar / card title);
// its content is **unescaped raw text**.
//
// It deliberately doesn't escape here: this title is shared by renderers in four
// contexts — the markdown body, Telegram's HTML, Feishu card plain_text, and the
// general Webhook's JSON plus the email subject. The escaping rules differ in each
// context (markdown escaping stuffed into HTML leaves visible backslashes, and into
// JSON pollutes the data), so escaping must be handled by each output end — see
// writeItem / feishuItemLines / telegramEscape. A markdown escape was once added in the
// shared function, and as a result Telegram messages showed visible backslashes like
// `\(1\)`.
func markdownTitle(m Message) string {
	if m.Batch {
		return fmt.Sprintf("Findings summary · %d total", len(m.Items))
	}
	if len(m.Items) == 0 {
		return "Finding notification"
	}
	it := m.Items[0]
	return fmt.Sprintf("[%s] %s", SeverityLabel(it.Severity), OneLine(it.Title(), 0))
}

// markdownBody renders the message body, returning the body and **the number of items
// actually written**.
//
// The returned kept is the number of items actually delivered this time, so the caller
// marks only the first kept items as delivered — items shut out by the channel's length
// limit must be left for the next batch rather than also marked successful. This is
// exactly the source of "silent loss": the message got truncated, yet the delivery
// record shows everything delivered, with nowhere to reveal that the second half was
// never sent.
//
// maxBytes<=0 means no limit.
func markdownBody(m Message, maxBytes int) (string, int) {
	if !m.Batch {
		if len(m.Items) == 0 {
			return "", 0
		}
		var b strings.Builder
		writeItem(&b, m.Items[0], "", true)
		// A single message is sent even when overly long (the final truncation is the
		// backstop): partial information on one finding is better than sending none.
		return TruncateBytes(b.String(), maxBytes), 1
	}

	footer := ""
	if m.HomeURL != "" {
		footer = fmt.Sprintf("\n[View all in the platform](%s)\n", m.HomeURL)
	}
	kept := packItemCount(m.Items, maxBytes, markdownReservedBytes, footer, byteSize, func(it Item, idx int) string {
		var b strings.Builder
		writeItem(&b, it, fmt.Sprintf("%d. ", idx+1), false)
		return b.String()
	})

	items := m.Items[:kept]
	var b strings.Builder
	b.WriteString(markdownBatchIntro(m, items, len(m.Items)))
	for i, it := range items {
		writeItem(&b, it, fmt.Sprintf("%d. ", i+1), false)
	}
	b.WriteString(footer)
	return TruncateBytes(b.String(), maxBytes), kept
}

// markdownBatchIntro renders the opening of a digest message: the time window, count
// and severity distribution. With these, someone receiving a digest can tell whether
// this batch needs immediate action without clicking into the platform.
//
// items are the **actually fitted** items, and total is how many the batch should have
// overall. When the two differ, it must state plainly "how many more are in the next
// message" — otherwise the reader will assume the number in the header is all there is,
// while the later items that were never sent simply don't exist in the UI.
func markdownBatchIntro(m Message, items []Item, total int) string {
	var b strings.Builder
	if m.WindowMinutes > 0 {
		fmt.Fprintf(&b, "**in the last %d minutes, %d new findings**", m.WindowMinutes, total)
	} else {
		fmt.Fprintf(&b, "**%d new findings**", total)
	}
	if extra := total - len(items); extra > 0 {
		fmt.Fprintf(&b, "(this message shows the first %d; the remaining %d will continue in the next message)", len(items), extra)
	}
	// Give the distribution by severity so readers see at a glance whether there are
	// critical items. Count only the items **actually contained in this message**, so
	// "Critical 3" matches the items countable below.
	counts := map[string]int{}
	for _, it := range items {
		counts[it.Severity]++
	}
	var parts []string
	for _, sev := range []string{"critical", "high", "medium", "low"} {
		if n := counts[sev]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", SeverityLabel(sev), n))
		}
	}
	if len(parts) > 0 {
		b.WriteString("\n" + strings.Join(parts, " · "))
	}
	b.WriteString("\n\n")
	return b.String()
}

// writeItem renders a single finding item.
//
// prefix is the numbering used in the digest list; when single=true it renders the full
// version (with summary and back-link), while a digest list renders only a one-line
// summary — otherwise a 50-item digest would turn into a long document.
//
// All externally-sourced content (title/type/asset/summary) goes through markdownText:
// collapse to one line + escape. The back-link is built from the admin-configured
// public_base_url, isn't untrusted content, and must be a clickable link, so it's
// emitted as-is.
func writeItem(b *strings.Builder, it Item, prefix string, single bool) {
	line := fmt.Sprintf("%s**%s · %s**", prefix, SeverityLabel(it.Severity), markdownText(it.Title(), 0))
	if !single {
		// Digest mode: a single line, with the asset and summary compressed and trailing.
		var extras []string
		if a := assetLine(it.Assets, maxAssetsShown); a != "" {
			extras = append(extras, markdownText(a, 0))
		}
		if it.Summary != "" {
			extras = append(extras, markdownText(it.Summary, 60))
		}
		if len(extras) > 0 {
			line += " — " + strings.Join(extras, " · ")
		}
		b.WriteString(line + "\n")
		return
	}
	b.WriteString(line + "\n")
	if it.IsStatusChange() {
		fmt.Fprintf(b, "**Status change**: %s → %s\n",
			markdownText(StatusLabel(it.FromStatus), 0), markdownText(StatusLabel(it.ToStatus), 0))
	}
	if it.VulnClass != "" && it.VulnClass != it.Title() {
		fmt.Fprintf(b, "**Type**: %s\n", markdownText(it.VulnClass, 0))
	}
	if a := assetLine(it.Assets, maxAssetsShown); a != "" {
		fmt.Fprintf(b, "**Asset**: %s\n", markdownText(a, 0))
	}
	if it.Summary != "" {
		if s := markdownText(it.Summary, maxSummaryRunes); s != "" {
			fmt.Fprintf(b, "**Summary**: %s\n", s)
		}
	}
	if it.DetailURL != "" {
		fmt.Fprintf(b, "[View details](%s)\n", it.DetailURL)
	}
}
