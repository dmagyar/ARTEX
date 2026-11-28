package notify

import (
	"strings"
	"unicode/utf8"
)

const ellipsis = "…"

// TruncateBytes truncates s to no more than max bytes, guaranteeing the result is valid
// UTF-8 and never cuts a character in half.
//
// Why it must cut at a character boundary: WeCom's group-robot markdown has a hard limit
// of 4096 **bytes** (not characters), and a Chinese character is 3 bytes. Slicing by byte
// directly would split a Chinese character in two, producing invalid UTF-8 — the platform
// would either reject the whole message or show a mojibake box. The approach here is to
// back off from the budget position to the nearest rune-start byte (utf8.RuneStart
// identifies a continuation byte as 0b10xxxxxx).
//
// max<=0 means no limit. An ellipsis is appended after truncation, unless max is too
// small to fit the ellipsis.
func TruncateBytes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	budget := max - len(ellipsis)
	suffix := ellipsis
	if budget < 0 {
		// max is shorter than the ellipsis: drop the ellipsis and truncate plainly, so the
		// result doesn't end up exceeding max.
		budget = max
		suffix = ""
	}
	cut := budget
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}

// OneLine collapses multi-line text to a single line: fold all whitespace, then truncate
// by character count. Used for IM message title lines — summaries often contain newlines,
// and dumping them straight into a table/title would wreck the layout. max<=0 means no
// length limit.
func OneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	return TruncateRunes(s, max)
}

// TruncateRunes truncates s to no more than max characters (rather than bytes), appending
// an ellipsis when exceeded. max<=0 means no limit.
//
// The difference from TruncateBytes is the platform's standard: WeCom limits by bytes,
// Telegram by character count. Using the wrong standard won't error, it will only cut the
// message far shorter than expected (a Chinese character is 3 bytes, so cutting 4096 by
// bytes leaves about 1365 characters), which is why both functions must be kept and
// chosen per channel.
func TruncateRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 1 {
		return string(runes[:max])
	}
	return string(runes[:max-1]) + ellipsis
}

// TruncateHTML truncates an HTML fragment by character count, guaranteeing no half-cut
// tag is produced.
//
// Truncating HTML by characters directly cuts out broken tags like `<a href="htt`, which
// the platform parser will either reject the whole message over, or swallow the rest of
// the body as an attribute value. The approach here is: truncate by characters first, then
// check whether the tail has an unclosed `<` — if so, back off to before it.
//
// It doesn't balance tags (completing </b> and the like): Telegram's HTML parser
// auto-closes unclosed tags, and implementing balancing ourselves would have to handle
// quotes in attributes, comments, and self-closing tags — complexity disproportionate to
// the benefit.
func TruncateHTML(s string, max int) string {
	if max <= 0 || len([]rune(s)) <= max {
		return s
	}
	cut := TruncateRunes(s, max)
	// If the tail is a fragment starting with `<` (no `>` after the last `<` seen), back up to before the `<`.
	if lt := strings.LastIndex(cut, "<"); lt >= 0 && !strings.Contains(cut[lt:], ">") {
		cut = cut[:lt]
	}
	// If the tail is a cut-off HTML entity (e.g. `&amp;` cut to `&amp`), back off from it too.
	// An entity fragment can make a parser that only recognizes entities reject the **whole
	// message** — an over-length digest message is already common, and it's not worth losing
	// the entire notification over this.
	if amp := strings.LastIndex(cut, "&"); amp >= 0 && !strings.Contains(cut[amp:], ";") {
		cut = cut[:amp]
	}
	return cut
}

// packItemCount computes how many items fit **completely** within the budget, for
// digest messages to pack whole items.
//
// Why pack whole items rather than render the whole thing then truncate: truncation makes
// the later items vanish into thin air, yet their delivery records would still be marked
// delivered — invisible in the message and in the delivery history, and the findings are
// simply gone. After packing whole items, items that don't fit stay in the database as the
// next batch, and the kept the caller receives is the number of items this message really
// delivered.
//
// Parameters: maxSize<=0 means no limit; reserve is the amount reserved for the message
// header/footer; size does the measuring (platforms differ: WeCom/DingTalk by bytes,
// Telegram by character count — using the wrong standard won't error, it will only squeeze
// a Chinese message down to far below the limit); render renders the idx-th item into its
// actual text — the length varies by content and can't be estimated.
//
// It returns at least 1 (as long as there are items). Even when a single item is extremely
// long, that one is still sent, with the caller's final truncation as the backstop —
// otherwise one over-long finding would stall the whole batch indefinitely.
func packItemCount(items []Item, maxSize, reserve int, footer string, size func(string) int, render func(Item, int) string) int {
	if maxSize <= 0 {
		return len(items)
	}
	budget := maxSize - reserve - size(footer)
	if budget < 0 {
		budget = 0
	}
	used := 0
	for i, it := range items {
		used += size(render(it, i))
		if used > budget && i > 0 {
			return i
		}
	}
	return len(items)
}

// byteSize / runeSize are packItemCount's two measuring standards; giving them names
// avoids a bare func(s string) int closure at call sites, which would make it hard to see
// at a glance which standard is being used.
func byteSize(s string) int { return len(s) }
func runeSize(s string) int { return utf8.RuneCountInString(s) }

// assetLine renders an asset list into one line of display text, omitting the rest and
// noting the total once more than limit assets. A finding can anchor dozens of assets, and
// listing them all would crowd out the message.
func assetLine(assets []string, limit int) string {
	if len(assets) == 0 {
		return ""
	}
	if limit <= 0 || len(assets) <= limit {
		return strings.Join(assets, ", ")
	}
	return strings.Join(assets[:limit], ", ") + " and" + itoa(len(assets)) + " more"
}

// itoa is a short alias for strconv.Itoa, used only to build display text, to avoid
// importing strconv all over the place.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
