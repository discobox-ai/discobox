package tui

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/discobox-ai/discobox/pkg/modelusage"
)

// pad truncates s to w display cells, padding with spaces when it is shorter.
func pad(s string, w int) string {
	return padANSI(truncate(s, w), w)
}

// padANSI pads a string that already carries styling to w display cells.
func padANSI(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if d := w - lipgloss.Width(s); d > 0 {
		return s + strings.Repeat(" ", d)
	}
	return ansi.Truncate(s, w, "…")
}

// fillRows grows a block to rows lines, adding empty ones at the bottom. It is
// how a screen whose content is shorter than the window keeps its full height
// without spreading the gap through the middle of what it draws.
func fillRows(block string, rows int) string {
	lines := strings.Split(block, "\n")
	for len(lines) < rows {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

// hyperlink makes text clickable, by the OSC 8 escape terminals have agreed on
// for it. The sequences occupy no cells, so everything that measures or
// truncates this row goes on measuring the text.
//
// A terminal that does not know OSC 8 shows the text and drops the rest, which
// is the whole reason the label reads as what it is — `8082->8080`, not "open"
// — rather than being a word that only means something where the link works.
func hyperlink(url, text string) string {
	return ansi.SetHyperlink(url) + text + ansi.ResetHyperlink()
}

// truncate shortens text to w display cells without padding.
func truncate(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	return ansi.Truncate(s, w, "…")
}

// truncateMiddle shortens text to w display cells by cutting it out of the
// middle, giving a third of the room to the start and the rest to the end.
//
// It is for a message. An error is wrapped as what was being done, each step
// down from there, and then the cause, so the start says what failed and the
// end says why — and cutting the tail, as truncate does, keeps the half that
// explains nothing.
func truncateMiddle(s string, w int) string {
	if w <= 0 {
		return ""
	}
	width := lipgloss.Width(s)
	if width <= w {
		return s
	}
	if w == 1 {
		return "…"
	}
	head := (w - 1) / 3
	tail := w - 1 - head
	// TruncateLeft keeps a wide character the cut lands inside, which would
	// overrun the room by its other half; cutting one cell further drops it.
	end := ansi.TruncateLeft(s, width-tail, "")
	if lipgloss.Width(end) > tail {
		end = ansi.TruncateLeft(s, width-tail+1, "")
	}
	return ansi.Truncate(s, head, "") + "…" + end
}

// highlight paints a background across a row that already carries foreground
// color of its own.
//
// A style cannot do this: every styled span in the row ends in a reset, and a
// reset clears the background with it, so the color would stop at the first
// one. Re-asserting the background after each reset is what makes
// discobox-review's full-row selection work over colored content.
//
// The palette is 256-color indices throughout, so the sequence is built
// directly. A terminal that cannot color gets nothing back, and the cursor
// shows as its chevron alone.
//
// Both spellings of the reset are re-asserted after: lipgloss writes the short
// one, and text that arrived from anywhere else may carry the long one. Missing
// either leaves the background stopping partway across the row.
func highlight(st *styles, s string, bg string) string {
	if !st.color {
		return s
	}
	seq := "\x1b[48;5;" + bg + "m"
	replacer := strings.NewReplacer(ansiReset, ansiReset+seq, ansiResetShort, ansiResetShort+seq)
	return seq + replacer.Replace(s) + ansiReset
}

const (
	ansiReset      = "\x1b[0m"
	ansiResetShort = "\x1b[m"
)

// trimLeft drops n display cells from the front of plain text.
func trimLeft(s string, n int) string {
	for _, r := range s {
		if n <= 0 {
			break
		}
		n -= ansi.StringWidth(string(r))
		s = s[len(string(r)):]
	}
	return s
}

// usage is what the discobox is costing: its share of the host's cpu, the
// memory it is holding, and the disk it has taken.
//
// The first two empty out when it stops and the third does not. Stopping frees
// cpu and memory; it frees no disk at all, and a stopped discobox is often
// exactly the one whose disk is worth seeing.
//
// Only the cpu is a share. Memory and disk are the amounts themselves, because
// what a row is read for is what this discobox costs beside the one under it,
// and a percentage of the whole machine answers a question about the machine
// instead. The share is still what colors them, so a discobox filling the box
// is noticed without the number having to be read.
//
// A cell nothing has measured is a dot, never a zero: `0%` reads as idle and
// `0 B` as holding nothing, and both are claims about the discobox where a dot
// is a claim about what we know. The two halves are measured on different
// schedules — the counters every report, the disk on the agent's own slower
// sweep — so a discobox can have one and not the other.
func usage(st *styles, s Sandbox) string {
	// The color is the share in every case; only the cpu shows the share as
	// its number.
	cell := func(percent int, text string, w int) string {
		return shareStyle(st, float64(percent)/100).Render(pad(text, w))
	}
	// One layout for measured and unmeasured alike, so a dot sits in the cell
	// its figure would have, under the label naming it. Two layouts is how the
	// dots came to sit under the wrong columns when the cells were resized.
	cpu, memory, disk := "·", "·", "·"
	// CPU and memory are what a discobox is using, which a stopped one is not:
	// it holds neither, and there is no sample of it to report.
	if s.up() && s.Usage.Known {
		cpu = fmt.Sprintf("%d%%", s.Usage.CPUPercent)
		memory = humanBytes(s.Usage.MemoryBytes)
	}
	// Disk is what it is holding, which it holds whether it runs or not — a
	// stopped discobox has given nothing back. Gating this on running was
	// wrong: it hid exactly the figure a stopped discobox still has, and the
	// agent walks a stopped one's trees precisely so it can be shown.
	if s.Usage.DiskKnown {
		disk = humanBytes(s.Usage.DiskBytes)
	}
	return padANSI(cell(s.Usage.CPUPercent, cpu, 4)+" "+
		cell(s.Usage.MemoryPercent, memory, 8)+" "+
		cell(s.Usage.DiskPercent, disk, 8), usageWidth)
}

// tokens is a discobox's model tokens in its row: every token its responses
// processed, compact, under the "tokens" label. A discobox no pool has counted
// draws a dot, as an unmeasured usage cell does, never a zero, which would
// claim it used nothing. Muted, as every figure in the row is.
//
// The row carries the count alone. The cached share that `discobox ls`
// prints beside it would cost the name another six cells on every row; the
// focused discobox's banner carries it, with the rest of the split.
func tokens(st *styles, s Sandbox) string {
	count := "·"
	if s.Tokens.Known {
		count = tokenCount(s.Tokens.Total)
	}
	return st.dimText.Render(pad(count, tokensWidth))
}

// tokensHeader labels the cell tokens draws, in its width.
func tokensHeader(st *styles) string {
	return st.dimText.Render(pad("tokens", tokensWidth))
}

// tokensWidth fits "999.9M" and its label.
const tokensWidth = 6

// tokenCount is the tokens processed in decimal units, as providers count
// them: 950, 41.2K, 3.0M.
func tokenCount(c modelusage.Counts) string {
	value := c.Processed()
	scaled, exp := float64(value), -1
	for scaled >= 999.95 && exp < 3 {
		scaled /= 1000
		exp++
	}
	if exp < 0 {
		return strconv.FormatInt(value, 10)
	}
	return fmt.Sprintf("%.1f%c", scaled, "KMBT"[exp])
}

// cacheShare is the share of the tokens processed that were cache reads: a
// conversation re-sent whole shows here, not as fresh input.
func cacheShare(c modelusage.Counts) string {
	processed := c.Processed()
	if processed <= 0 {
		return "-"
	}
	return fmt.Sprintf("%d%%", c.CacheRead*100/processed)
}

// tokenFields are the focused discobox's tokens in its banner, after its
// resources: the total with its split, the task since its latest send, and
// each plan window of its login as the login's secret holds them, the
// account's and never this discobox's share. They go before the resources
// do, the plan first, since a narrow banner is read for what the discobox is
// using now.
//
// Split, each figure says what its tokens were; without it, only the cached
// share, for a banner with less room.
func tokenFields(st *styles, s Sandbox, now time.Time, split bool) []string {
	if !s.Tokens.Known {
		return nil
	}
	spell := func(c modelusage.Counts) string {
		if split {
			return tokenSplit(c)
		}
		if c.Processed() <= 0 {
			return "0"
		}
		return tokenCount(c) + " (" + cacheShare(c) + " cached)"
	}
	fields := []string{st.dimText.Render("tokens " + spell(s.Tokens.Total))}
	if task := s.Tokens.Task; task != nil {
		fields = append(fields, st.dimText.Render("task "+spell(*task)))
	}
	for _, plan := range s.Tokens.Plans {
		windows := make([]string, 0, len(plan.Windows))
		for _, window := range plan.Windows {
			// A window that has reset since it was observed says nothing of
			// now: it is left out rather than shown as current.
			if !window.ResetsAt.IsZero() && !window.ResetsAt.After(now) {
				continue
			}
			text := fmt.Sprintf("%s %d%%", window.Name, int(window.Utilization*100+0.5))
			if window.ResetsAt.After(now) {
				text += " resets " + shortDuration(window.ResetsAt.Sub(now))
			}
			windows = append(windows, shareStyle(st, window.Utilization).Render(text))
		}
		if len(windows) > 0 {
			// Only as fresh as the last response that carried it, so its age
			// goes with it.
			windows = append(windows, st.dimText.Render(ago(plan.ObservedAt, now)))
			fields = append(fields, st.dimText.Render("plan ")+strings.Join(windows, st.dimText.Render(" · ")))
		}
	}
	return fields
}

// tokenSplit is tokens processed and what they were: "41.2M (93% cached, 1.0M
// in, 1.5M written, 384.0K out)". Fresh input, cache writes and output are
// each counted once; reasoning is inside output and not shown again.
func tokenSplit(c modelusage.Counts) string {
	if c.Processed() <= 0 {
		return "0"
	}
	parts := []string{cacheShare(c) + " cached", tokenCount(modelusage.Counts{Input: c.Input}) + " in"}
	if c.CacheWrite > 0 {
		parts = append(parts, tokenCount(modelusage.Counts{CacheWrite: c.CacheWrite})+" written")
	}
	parts = append(parts, tokenCount(modelusage.Counts{Output: c.Output})+" out")
	return tokenCount(c) + " (" + strings.Join(parts, ", ") + ")"
}

// resourceGroup is one resource said twice: what this discobox is using of it,
// and what the machine has of it beside that — "cpu 12% (4.2/24)".
//
// Grouped by resource rather than by owner, which is how the banner first drew
// it, because the two figures are read against each other: what this discobox
// costs means something only beside what there is, and saying "cpu" twice in
// one row — once per owner — spends the cells that the comparison needs. The
// discobox's own figure leads and the machine's follows in parentheses: the
// window is about this one, and the machine is the frame around it.
type resourceGroup struct {
	// own and machine are already styled, and machine is without its
	// parentheses — the row draws those, because a row too narrow for the
	// machine draws neither.
	own     string
	machine string
}

// resourceGroups is the banner's readouts in the list's own order — the cpu,
// then the memory, then the disk — which is the order they are given up in,
// last first: paneResourceFields drops them from the right.
//
// A group needs the discobox's own figure. The machine's half rides beside it
// rather than on its own, because a bare figure in a banner about one discobox
// reads as that discobox's — so a discobox nothing has measured says nothing
// here, and the machine is read on the list screen, where it has a row.
//
// What has not been measured is left off rather than dotted: the dot in the
// list holds a cell under its label, and here there is neither.
func resourceGroups(st *styles, s Sandbox, r Resources) []resourceGroup {
	var groups []resourceGroup
	// CPU and memory are what a discobox is using, which a stopped one is not.
	if s.up() && s.Usage.Known {
		cpu := resourceGroup{own: shareStyle(st, float64(s.Usage.CPUPercent)/100).Render(fmt.Sprintf("cpu %d%%", s.Usage.CPUPercent))}
		// The machine's cpu is what it has, not a share of it: a percentage
		// beside a percentage would read as the same measurement twice.
		if r.Known && r.CPUCapacity > 0 {
			cpu.machine = shareStyle(st, r.CPUVCPUs/r.CPUCapacity).Render(trimFloat(r.CPUVCPUs) + "/" + trimFloat(r.CPUCapacity))
		}
		mem := resourceGroup{own: shareStyle(st, float64(s.Usage.MemoryPercent)/100).Render("mem " + shortBytes(s.Usage.MemoryBytes))}
		if r.Known && r.MemoryCapacity > 0 {
			mem.machine = shareStyle(st, float64(r.MemoryBytes)/float64(r.MemoryCapacity)).
				Render(shortBytesPair(r.MemoryBytes, r.MemoryCapacity))
		}
		groups = append(groups, cpu, mem)
	}
	// Disk is what it is holding, which it holds whether it runs or not.
	if s.Usage.DiskKnown {
		disk := resourceGroup{own: shareStyle(st, float64(s.Usage.DiskPercent)/100).Render("disk " + shortBytes(s.Usage.DiskBytes))}
		// Free rather than taken, as the machine row has it: what is left is
		// the figure that answers whether the next discobox will fit. The data
		// and cache split the list breaks out is left to the list — it is
		// about reclaiming space, which is not what this row is read for.
		if r.DiskKnown {
			disk.machine = st.dimText.Render(shortBytes(r.DiskFreeBytes) + " free")
		}
		groups = append(groups, disk)
	}

	// The machine's halves go together or not at all. Its cpu and memory become
	// known when the agent has two samples to difference, and its free space
	// comes from a statfs that answers before them
	// (cli.apiDataSource.Resources), so the first report after the agent starts
	// has the disk and neither of the others. A row that framed the disk
	// against the machine while the cpu beside it stood unframed would be
	// making half the comparison these groups exist to make — and the list's
	// machine row, which draws no figure until the whole report is known,
	// cannot produce that shape either.
	for _, group := range groups {
		if group.machine != "" {
			continue
		}
		for i := range groups {
			groups[i].machine = ""
		}
		break
	}
	return groups
}

// shareStyle is how a figure is colored by the share of its whole it is taking,
// so a discobox or a machine running full reads the same wherever it is drawn.
func shareStyle(st *styles, share float64) lipgloss.Style {
	switch {
	case share >= 0.9:
		return st.statusER
	case share >= 0.75:
		return st.statusWA
	default:
		return st.dimText
	}
}

// usageHeader labels the three usage cells, in exactly the widths usage draws
// them in, so the labels sit over their own columns.
func usageHeader(st *styles) string {
	return st.dimText.Render(padANSI(pad("cpu", 4)+" "+pad("mem", 8)+" "+pad("disk", 8), usageWidth))
}

// usageWidth fits "100%" and two byte figures with a space between each.
const usageWidth = 22

// trimFloat writes a CPU count the way a person would say it: whole where it is
// whole, one decimal where it is not, so "24" and "4.2" sit beside each other
// without a trailing ".0" on the one that does not need it.
func trimFloat(v float64) string {
	if v == float64(int64(v)) {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', 1, 64)
}

// humanBytes writes a byte count the way df -h does, in binary units, with one
// decimal place below 10 so "1.2 GiB" and "15 GiB" both fit the same column.
func humanBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	value, exp := scaleBytes(n)
	suffix := [...]string{"B", "KiB", "MiB", "GiB", "TiB"}[exp]
	if value < 10 {
		return fmt.Sprintf("%.1f %s", value, suffix)
	}
	return fmt.Sprintf("%.0f %s", value, suffix)
}

// shortBytes is humanBytes cut to what a banner can afford — "1.2G" for
// "1.2 GiB" — the same number in the same unit, with the unit as its letter and
// the space taken out. The readouts it writes are there only while there is
// room to spare, so every cell one of them keeps is a cell it might not get.
//
// The unit is unambiguous at a letter: these are the binary units everything
// else in the window uses, and nothing in a row this size is going to be read
// as a disk vendor's gigabyte.
func shortBytes(n int64) string {
	value, exp := scaleBytes(n)
	letter := [...]string{"B", "K", "M", "G", "T"}[exp]
	if exp > 0 && value < 10 {
		return fmt.Sprintf("%.1f%s", value, letter)
	}
	return fmt.Sprintf("%.0f%s", value, letter)
}

// scaleBytes reduces a byte count to a value and the unit it is written in, so
// the long spelling and the short one are the same number in the same unit.
func scaleBytes(n int64) (float64, int) {
	const unit = 1024
	value, exp := float64(n), 0
	for value >= unit && exp < 4 {
		value /= unit
		exp++
	}
	return value, exp
}

// humanBytesPair writes a used-of-total pair sharing one unit — "9.0/32 GiB"
// rather than "9.0 GiB/32 GiB". Both halves are scaled by the total, so the
// smaller number is read against the larger without the unit being said twice
// in a band that has no room to say anything twice.
func humanBytesPair(used, total int64) string {
	if total < 1024 {
		return fmt.Sprintf("%d/%d B", used, total)
	}
	u, t, exp := scaleBytesPair(used, total)
	suffix := [...]string{"B", "KiB", "MiB", "GiB", "TiB"}[exp]
	// The used half keeps a decimal wherever it is small enough to need one,
	// which is exactly when the difference between 0.4 and 4 matters most.
	format := "%.0f"
	if u < 10 {
		format = "%.1f"
	}
	return fmt.Sprintf(format+"/%.0f %s", u, t, suffix)
}

// shortBytesPair is humanBytesPair cut the way shortBytes cuts humanBytes:
// "9.0/32G" for "9.0/32 GiB".
func shortBytesPair(used, total int64) string {
	u, t, exp := scaleBytesPair(used, total)
	letter := [...]string{"B", "K", "M", "G", "T"}[exp]
	format := "%.0f"
	if exp > 0 && u < 10 {
		format = "%.1f"
	}
	return fmt.Sprintf(format+"/%.0f%s", u, t, letter)
}

// scaleBytesPair reduces a used-of-total pair to one unit, the total's, so the
// smaller number is read against the larger without the unit being said twice.
func scaleBytesPair(used, total int64) (float64, float64, int) {
	const unit = 1024
	div, exp := float64(1), 0
	for float64(total)/div >= unit && exp < 4 {
		div *= unit
		exp++
	}
	return float64(used) / div, float64(total) / div, exp
}

// since is how long ago something was, in one unit and two characters where it
// can manage it: the column is there to rank rows by recency, not to time them.
func since(t time.Time, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// ago is how long before now t was, as a column says it: "5m ago", "3d ago",
// and "just now" for anything under a minute, which since spells "now" and
// "now ago" would not. Empty for a time nothing recorded.
func ago(t, now time.Time) string {
	switch age := since(t, now); age {
	case "":
		return ""
	case "now":
		return "just now"
	default:
		return age + " ago"
	}
}

// createdText is the column: the sandbox's age with "ago" on it. Creation is
// the one timestamp a user's action put there — nothing yet records real
// access — so the row says how old the discobox is rather than pretending to
// know when it was last touched.
func createdText(s Sandbox, now time.Time) string {
	return ago(s.Created, now)
}

// renderTitle draws a pane title bar with an optional right aligned suffix.
func renderTitle(style lipgloss.Style, left, right string, w int) string {
	inner := max(w-2, 1) // the styles pad one cell on each side
	text := left
	if right != "" && lipgloss.Width(left)+lipgloss.Width(right)+2 <= inner {
		gap := inner - lipgloss.Width(left) - lipgloss.Width(right)
		text = left + strings.Repeat(" ", gap) + right
	}
	return style.Width(w).Render(truncate(text, inner))
}

// spread lays a left and a right fragment out on one row of the given width.
func spread(left, right string, w int) string {
	gap := w - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		return truncate(left, w)
	}
	return left + strings.Repeat(" ", gap) + right
}

// spreadPin lays a left and a right fragment out on one row like spread, but
// with the right pinned there: a row too narrow for both cuts the left back to
// make room rather than dropping the right. For the caller whose right end
// carries the fact and whose left carries a list of keys with a losable tail.
func spreadPin(left, right string, w int) string {
	room := w - lipgloss.Width(right)
	if room < 1 {
		return truncate(right, w)
	}
	return pad(left, room) + right
}

// centerRoom is how wide a middle fragment may be on a spreadCenter row: the
// row less the fragments on either side, less a cell of air against each of
// them so the middle never touches its neighbors.
//
// A caller that composes its middle out of parts asks for the room first and
// drops parts whole to fit it, rather than handing spreadCenter something it
// has to cut mid-word.
func centerRoom(left, right string, w int) int {
	return w - lipgloss.Width(left) - lipgloss.Width(right) - 2
}

// fitFields is which of fields survive a row of at most room columns joined by
// sep, dropping them whole from the right rather than cutting one mid-word: a
// narrow window should lose a field, not show half of one. It answers with the
// fields rather than the joined row, for the caller that has to know where each
// of them landed as well as what the row says — see Model.statusKeys, which
// marks every offer it draws.
//
// The first field always survives. It is the one the rest qualify, so a row
// that cannot hold it has nothing worth saying anyway, and the caller's own
// truncation is what deals with that.
func fitFields(fields []string, sep string, room int) []string {
	for len(fields) > 1 {
		if lipgloss.Width(strings.Join(fields, sep)) <= room {
			return fields
		}
		fields = fields[:len(fields)-1]
	}
	return fields
}

// spreadCenter lays a left, a middle and a right fragment out on one row, with
// the middle centered in the row itself rather than in the gap between the other
// two — so it does not shift as they change length.
//
// A middle with no room for it is shortened, not dropped. It names what is on
// screen, and a name that silently disappears at some widths is worse than a
// shortened one.
func spreadCenter(left, middle, right string, w int) string {
	if middle == "" {
		return spread(left, right, w)
	}
	leftW, rightW := lipgloss.Width(left), lipgloss.Width(right)
	room := centerRoom(left, right, w)
	if room < 4 {
		return spread(left, right, w)
	}
	middle = truncate(middle, room)
	midW := lipgloss.Width(middle)

	start := centerStart(leftW, midW, rightW, w)
	row := left + strings.Repeat(" ", start-leftW) + middle
	return row + strings.Repeat(" ", max(w-lipgloss.Width(row)-rightW, 0)) + right
}

// spreadCenterPin lays a left, a middle and a right fragment out on one row
// like spreadCenter, but with the right pinned and the middle whole: a row too
// narrow for all three cuts the left back, and one too narrow even for that
// drops the middle rather than shortening it.
//
// For the caller whose middle is a button. A shortened sentence still reads; a
// button with its label cut in half is a control nobody presses. See bannerRow.
func spreadCenterPin(left, middle, right string, w int) string {
	middleW, rightW := lipgloss.Width(middle), lipgloss.Width(right)
	// Centered in the row itself, as spreadCenter does it, so the middle holds
	// still as the left changes length — and pushed off center rather than
	// through the left when the left is long enough to reach it. What gives way
	// after that is the left, down to nothing; a row with no room even for that
	// keeps the two ends and drops the middle whole. Which of the three a
	// caller can afford to lose is the caller's own; see bannerRow.
	//
	// The middle keeps two cells of air in front of it whether or not the left
	// was cut to make room: one is close enough to read as part of what it is
	// beside, and a cut left ends in an ellipsis that would otherwise run
	// straight into it. centerStart is asked for a cell more of left than it
	// insists on so an uncut left keeps them; a cut one is cut two short.
	start := centerStart(lipgloss.Width(left)+1, middleW, rightW, w)
	if middle == "" || start < 2 {
		return spreadPin(left, right, w)
	}
	row := pad(left, start-2) + "  " + middle
	return row + strings.Repeat(" ", max(w-lipgloss.Width(row)-rightW, 0)) + right
}

// centerStart is the column where spreadCenter puts its middle. Renderers that
// mark controls inside that middle use this same arithmetic, so the hit map is
// made from where the row was drawn rather than from a parallel layout.
func centerStart(leftW, middleW, rightW, w int) int {
	start := max((w-middleW)/2, leftW+1)
	if start+middleW > w-rightW-1 {
		start = w - rightW - 1 - middleW
	}
	return start
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

// shellQuote quotes an argument the way the command preview needs it: only when
// the argument would otherwise be split or interpreted.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if strings.IndexFunc(s, func(r rune) bool {
		return strings.ContainsRune(" \t\n\"'\\$`*?![]{}()<>|&;#~", r)
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// wrap word wraps while honoring existing newlines, so text already laid out
// in columns — the help, a record's fields — keeps its alignment. Nothing is
// lost to the width: see wrapLine.
func wrap(s string, width int) []string {
	if width < 4 {
		width = 4
	}
	var out []string
	for _, para := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if lipgloss.Width(para) <= width {
			out = append(out, para)
			continue
		}
		out = append(out, wrapLine(para, width)...)
	}
	return out
}

// wrapLine breaks one line too wide for width, and loses none of it.
//
// A word wider than the whole line — a URL, a header value, a token, a JSON
// string — is broken where the line runs out rather than cut: a card that
// drops the end of a value is a card that shows a different value.
//
// The spacing inside the line is kept, and the rows it continues onto hang
// under its second column: what follows the first run of two or more spaces,
// which is where the value of a `label:  value` row starts and the description
// of a key in the help. A line with no second column hangs under its own
// indentation, so indented JSON stays indented. A hang past half the width
// would leave too little to hang, and falls back to less.
func wrapLine(line string, width int) []string {
	indent := len(line) - len(strings.TrimLeft(line, " "))
	hang := indent
	if gap := strings.Index(line[indent:], "  "); gap > 0 {
		if rest := strings.TrimLeft(line[indent+gap:], " "); rest != "" {
			hang = lipgloss.Width(line[:len(line)-len(rest)])
		}
	}
	if hang > width/2 {
		hang = indent
	}
	if hang > width/2 {
		hang = 0
	}
	prefix := strings.Repeat(" ", hang)

	var out []string
	cur, curW := "", 0
	started := false // whether the row in progress holds any text yet
	flush := func() {
		out = append(out, cur)
		cur, curW, started = prefix, hang, false
	}
	space := ""
	for _, tok := range spaceRuns(line) {
		if strings.HasPrefix(tok, " ") {
			space = tok
			continue
		}
		word, w, sw := tok, lipgloss.Width(tok), len(space)
		if !started && len(out) > 0 {
			// A continuation starts at its hang, not after the spaces that
			// happened to fall at the break.
			space, sw = "", 0
		}
		// A word too wide for a fresh row as well is broken where it stands,
		// so a long value starts beside its label rather than under it.
		if curW+sw+w > width && started && w <= width-hang {
			flush()
			space, sw = "", 0
		}
		cur, curW, space = cur+space, curW+sw, ""
		if curW+w > width {
			// Broken in one pass over the word, never by cutting what is left
			// of it again for each row: a body can be a megabyte on one line,
			// and re-cutting it per row is minutes, not milliseconds.
			if room := width - curW; room > 0 {
				cur += ansi.Cut(word, 0, room)
				word = ansi.TruncateLeft(word, room, "")
			}
			flush()
			rows := strings.Split(ansi.Hardwrap(word, width-hang, false), "\n")
			for _, row := range rows[:len(rows)-1] {
				cur += row
				flush()
			}
			word = rows[len(rows)-1]
			w = lipgloss.Width(word)
		}
		cur, curW, started = cur+word, curW+w, true
	}
	if started {
		out = append(out, cur)
	}
	return out
}

// spaceRuns splits a line into runs of spaces and runs of everything else,
// in order, so joining them gives the line back.
func spaceRuns(line string) []string {
	var runs []string
	start := 0
	for i := 1; i <= len(line); i++ {
		if i == len(line) || (line[i] == ' ') != (line[start] == ' ') {
			runs = append(runs, line[start:i])
			start = i
		}
	}
	return runs
}

func itoa(n int) string { return fmt.Sprintf("%d", n) }

// machineText says how much of the machine Discobox has and how much of it is
// in use — never how much a pool has. A pool is how the system is built: one
// machine's worth of capacity that discoboxes are scheduled into. The person
// reading this window has exactly one and has never heard of it, and what they
// want to know before starting another discobox is how much room is left.
//
// Used covers everything Discobox runs, the discoboxes and the machinery beside
// them both — the shared builder above all, which on a machine mid-build is
// most of it. Which half is busy is what `discobox admin pool resources`
// answers; the question here is only whether there is room.
//
// It gives up rather than truncating. A half-drawn figure is worse than none:
// "cpu 4.2/2" is a wrong number, where an absent readout is merely an absent
// one. Parts drop from the right until what is left fits, so a narrow window
// keeps the cpu and loses the disk.
//
// A machine short of memory (Resources.HostMemory) leads, and is the last to
// give way. It shortens by the same rule: the figures of its reason drop
// whole, from the right, down to the bare "⚠ short of memory", which is
// words alone and so the one thing on the row that may be cut.
func machineText(st *styles, r Resources, avail int) string {
	if (!r.Known && r.HostMemory == "") || avail <= 0 {
		return ""
	}
	var parts []string
	if !r.Known {
		return fitMachineParts(st, parts, r.HostMemory, avail)
	}
	// Colored on the same thresholds as the row's usage column (shareStyle), so
	// a full machine reads the same wherever it is drawn.
	if r.CPUCapacity > 0 {
		parts = append(parts, shareStyle(st, r.CPUVCPUs/r.CPUCapacity).
			Render(fmt.Sprintf("cpu %s/%s", trimFloat(r.CPUVCPUs), trimFloat(r.CPUCapacity))))
	}
	if r.MemoryCapacity > 0 {
		parts = append(parts, shareStyle(st, float64(r.MemoryBytes)/float64(r.MemoryCapacity)).
			Render("mem "+humanBytesPair(r.MemoryBytes, r.MemoryCapacity)))
	}
	// Free leads, and what is taken is broken out behind it. Free is the
	// figure that answers whether the next discobox will fit; the split says
	// where the rest went and, more usefully, how much of it is the cache and
	// the builder rather than the discoboxes — which is the half that can be
	// reclaimed without deleting anything somebody made.
	if r.DiskKnown {
		disk := st.dimText.Render("disk " + humanBytes(r.DiskFreeBytes) + " free")
		if r.DiskDataBytes > 0 || r.DiskCacheBytes > 0 {
			disk += st.dimText.Render(fmt.Sprintf(" (%s data, %s cache)",
				humanBytes(r.DiskDataBytes), humanBytes(r.DiskCacheBytes)))
		}
		parts = append(parts, disk)
	}

	// The breakdown is the first thing to give way, before any whole figure
	// goes: a window too narrow for it still has room to say how much is left,
	// which is the part somebody is reading this for.
	width := lipgloss.Width(strings.Join(parts, st.dimText.Render(" · ")))
	if r.HostMemory != "" {
		width += lipgloss.Width("⚠ short of memory: "+r.HostMemory) + lipgloss.Width(" · ")
	}
	if width > avail && r.DiskKnown {
		parts[len(parts)-1] = st.dimText.Render("disk " + humanBytes(r.DiskFreeBytes) + " free")
	}
	return fitMachineParts(st, parts, r.HostMemory, avail)
}

// fitMachineParts drops figures from the right until what is left fits
// behind the warning about hostMemory, when there is one. The warning is the
// last to give way, and then sheds the figures of its reason whole, from the
// right; its bare label is words, and is cut rather than dropped, since a cut
// warning still says what is wrong.
func fitMachineParts(st *styles, figures []string, hostMemory string, avail int) string {
	sep := st.dimText.Render(" · ")
	fits := func(parts []string) (string, bool) {
		text := strings.Join(parts, sep)
		return text, lipgloss.Width(text) <= avail
	}
	if hostMemory == "" {
		for len(figures) > 0 {
			if text, ok := fits(figures); ok {
				return text
			}
			figures = figures[:len(figures)-1]
		}
		return ""
	}
	// The API promises the reason's figures whole, joined by "; ".
	reasons := strings.Split(hostMemory, "; ")
	warning := func(reasons []string) string {
		if len(reasons) == 0 {
			return st.statusWA.Render("⚠ short of memory")
		}
		return st.statusWA.Render("⚠ short of memory: " + strings.Join(reasons, "; "))
	}
	for len(figures) > 0 {
		if text, ok := fits(append([]string{warning(reasons)}, figures...)); ok {
			return text
		}
		figures = figures[:len(figures)-1]
	}
	for ; len(reasons) > 0; reasons = reasons[:len(reasons)-1] {
		if text, ok := fits([]string{warning(reasons)}); ok {
			return text
		}
	}
	return ansi.Truncate(warning(nil), avail, "…")
}
