// Package sandboxmeta is the shape of a sandbox's meta — its name, its
// description and its tags: the file inside the sandbox that holds them, the
// rules each must satisfy, the selector grammar a listing filters tags by, and
// the name a listing shows, which a set name is and the sandbox's program's
// msg never joins (Name, Activity, ADR 26-11-19-075).
//
// A sandbox's meta lives in the sandbox, in a JSON file at RelativePath under
// the sandbox user's home. That file is the system of record: the agent in the
// sandbox edits it directly, an API write is carried into the sandbox and
// applied to it, and the control plane only keeps a copy of what the sandbox
// last reported, for reading a stopped sandbox and for filtering a listing
// (ADR 0136, and ADR 26-10-12-026 for the name).
//
// It lives in the root module because three modules apply the same rules: the
// sandbox agent reads and writes the file, the server validates what it caches
// and matches listings against it, and the CLI parses the selectors a user
// types. A rule written three times is three rules.
package sandboxmeta

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/discobox-ai/discobox/pkg/programstatus"
	idpkg "github.com/discobox-ai/x/id"
)

// RelativePath is where a sandbox's meta lives, relative to the sandbox user's
// home directory. It sits beside the desktop's feedback directory under
// ~/.discobox, the directory in the home that is Discobox's to name.
const RelativePath = ".discobox/meta.json"

// Limits on meta. They are generous for what a person writes and small enough
// that the whole of it rides every status report without anyone noticing.
const (
	MaxNameLength        = 128
	MaxDescriptionLength = 4096
	MaxTags              = 64
	MaxKeyLength         = 128
	MaxValueLength       = 256
	// MaxFileSize bounds what is read of the file. Meta at every other limit
	// is well inside it; a file past it is not meta.
	MaxFileSize = 64 << 10
)

// Meta is what the file holds.
type Meta struct {
	// Name is what a person or the agent calls the sandbox: one line of
	// display text that is the sandbox's name (Name), in place of the title
	// its program set, and never holds what that program is doing.
	// It identifies nothing — two sandboxes may share one — and an empty one
	// means none has been set (ADR 26-10-12-026). One spelled as an ID is
	// refused when given (ValidateName) and never shown (Name).
	Name string `json:"name,omitempty"`
	// Description says what the sandbox is for, in the words of whoever
	// wrote it. It may run to several lines; a listing shows the first.
	Description string `json:"description,omitempty"`
	// Tags label the sandbox, key to value. A tag with an empty value is a
	// plain label.
	Tags map[string]string `json:"tags,omitempty"`
}

// Parse reads the file's contents. An empty file, or one holding only
// whitespace, is no meta — the same answer as no file at all. Anything else
// must be a JSON object with no fields but name, description and tags — each
// of them optional — and all of it
// must be valid as recorded meta (ValidateRecorded): a file with one bad tag
// is refused whole rather than read in part, because a partial read would
// report as removed a tag the file still says is there.
func Parse(data []byte) (Meta, error) {
	if len(data) > MaxFileSize {
		return Meta{}, fmt.Errorf("meta file is larger than %d bytes", MaxFileSize)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return Meta{Tags: map[string]string{}}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var meta Meta
	if err := decoder.Decode(&meta); err != nil {
		return Meta{}, fmt.Errorf(`meta file must be a JSON object like {"name": "...", "description": "...", "tags": {"wip": "", "ticket": "ENG-12"}}: %w`, err)
	}
	if decoder.More() {
		return Meta{}, errors.New("meta file holds more than one JSON value")
	}
	if meta.Tags == nil {
		meta.Tags = map[string]string{}
	}
	// The name is read as a change sets it (Apply, NormalizeName): a name
	// padded by whoever wrote the file is the same name, and is held to the
	// same length.
	meta.Name = NormalizeName(meta.Name)
	if err := meta.ValidateRecorded(); err != nil {
		return Meta{}, err
	}
	return meta, nil
}

// Encode is the file form of meta: indented, tags in key order, and ending in
// a newline, so it reads well and diffs cleanly for whoever edits it next.
func Encode(meta Meta) ([]byte, error) {
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// Validate checks all of meta that is being given, as a create gives it: its
// name as ValidateName checks one.
func (m Meta) Validate() error {
	return m.validate(true)
}

// ValidateRecorded checks meta already recorded — the file as the sandbox
// holds it, what the sandbox reports of it, and the seed the server recorded
// when it created the sandbox. It is Validate, except that a
// name spelled as an ID (IsIDReference) is let through: one given before
// names were refused for it, or written into the file by the sandbox itself,
// is no reason to refuse the file and with it every later change to the
// sandbox's meta. Such a name is never shown (Name passes over it), and a
// change that sets the name is held to ValidateName (Apply).
func (m Meta) ValidateRecorded() error {
	return m.validate(false)
}

func (m Meta) validate(given bool) error {
	if err := validateNameText(m.Name); err != nil {
		return err
	}
	if given {
		if err := refuseIDName(m.Name); err != nil {
			return err
		}
	}
	if err := ValidateDescription(m.Description); err != nil {
		return err
	}
	return ValidateTags(m.Tags)
}

// NormalizeName is a name as it is kept: every space in it the plain one, and
// none around it. An input method's space bar types an ideographic space
// (U+3000) and a pasted name may hold a no-break one; either is a space to
// whoever typed it, and is not a rune ValidateName could let through as it is
// — a terminal draws only the plain one reliably, and the listing escapes the
// rest. A change and the file's reader both normalize before they validate.
func NormalizeName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Zs, r) {
			return ' '
		}
		return r
	}, name)
	return strings.TrimSpace(name)
}

// Name is what a sandbox is called: the first of the name it was given (its
// meta's), the window title its primary terminal last set (Claude Code titles
// the window with the session's title), and fallback, the caller's name for a
// box with neither (its handle, else its ID). A name or title spelled as an ID
// (IsIDReference) is passed over: a command given that text acts on the
// sandbox the ID names, never on this one, so it cannot be what this one is
// called. A given name replaces the
// terminal title rather than heading it. It never holds what the program is
// doing (the msg), so it changes only on a rename or a retitle: it is what a
// sandbox event names the box by (ADR 26-12-01-572 §1), and what Title follows
// with the msg. The title is made displayable (programstatus.Displayable),
// since it is a program's free text, posted from inside the sandbox.
func Name(name, title, fallback string) string {
	for _, candidate := range []string{
		strings.TrimSpace(name),
		// Neither a program's title nor a name the sandbox wrote itself, or
		// one recorded before names were refused for it (ValidateRecorded), is
		// held to ValidateName where it is set, so an ID-shaped one is
		// dropped here.
		strings.TrimSpace(programstatus.Displayable(title, programstatus.MaxMsg)),
	} {
		if Shown(candidate) {
			return candidate
		}
	}
	return strings.TrimSpace(fallback)
}

// Shown reports whether Name shows text given as the name or the title: it is
// not empty once trimmed, and not spelled as an ID (IsIDReference). It is the
// one test of it, so a reader that must agree with Name about whether a name
// is shown, such as the server deciding whether a sandbox keeps its window
// title, asks this rather than testing the name itself.
func Shown(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && !IsIDReference(text)
}

// Activity is the msg a sandbox's program last reported over OSC 7501, made
// displayable, as the title is: what it is doing now, shown beside its Name
// and never in it (ADR 26-11-19-075 §3).
func Activity(msg string) string {
	return strings.TrimSpace(programstatus.Displayable(msg, programstatus.MaxMsg))
}

// Title is a sandbox's Name followed by its Activity while it has one, as
// "name: msg" (ADR 26-10-31-618), for a surface that draws the two on one
// line, such as a window title, and for the API's displayName, kept for
// readers of that joined form. The activity only ever
// follows the name, never stands in for it: a harness reports a msg while it
// works or waits on a person and none while idle, so the box keeps one name
// throughout and says what it is doing beside it.
func Title(name, title, fallback, msg string) string {
	resolved := Name(name, title, fallback)
	words := Activity(msg)
	switch {
	case words == "":
		return resolved
	case resolved == "":
		return words
	default:
		return resolved + ": " + words
	}
}

// WaitingKind is what a box's tags say it is waiting on, as the kind its agent
// is blocked with (ADR 26-12-04-064 §1): needs-input while a question to a
// person is open, blocked while it waits on anything else, and blocked when it
// carries both, in the order of programstatus.WaitingKinds, which the
// console's status tags share. It reports false for a box carrying neither.
// The value of either tag is not read.
func WaitingKind(tags map[string]string) (programstatus.Kind, bool) {
	for _, kind := range programstatus.WaitingKinds {
		if _, ok := tags[string(kind)]; ok {
			return kind, true
		}
	}
	return "", false
}

// AgentStatus is the agent state of a box's primary terminal: what its
// program reported, joined with the box's tags (ADR 26-12-04-064 §2). A box
// tagged as waiting (WaitingKind) whose program has ended its turn, idle or
// done, is blocked with the tag as its kind, reported at the later of the
// program's report and taggedAt, when the box was given that tag. Anything
// else is as reported: a working program is working whatever the box was
// tagged earlier, and a blocked one's own kind is the more exact account.
func AgentStatus(status programstatus.Status, tags map[string]string, taggedAt time.Time) programstatus.Status {
	kind, waiting := WaitingKind(tags)
	if !waiting || (status.State != programstatus.Idle && status.State != programstatus.Done) {
		return status
	}
	status.State, status.Kind = programstatus.Blocked, kind
	if taggedAt.After(status.ReportedAt) {
		status.ReportedAt = taggedAt
	}
	return status
}

// ValidateName checks a name. It is one line a listing draws in a column, so
// every rune of it is one a terminal shows: no control characters, line
// breaks and tabs included, and no invisible format characters either — a
// bidirectional override in a name would reorder the row it is drawn on.
// That also refuses a zero-width joiner, and so the emoji built with one.
// Spaces other than the plain one are refused here too, which is why a name
// is normalized first (NormalizeName). Nor is a name spelled as an ID
// (IsIDReference), which would list this sandbox by what reaches another.
//
// It is the rule for a name being given. Meta already recorded is checked by
// ValidateRecorded, which lets an ID-shaped name through.
func ValidateName(name string) error {
	if err := validateNameText(name); err != nil {
		return err
	}
	return refuseIDName(name)
}

// validateNameText is ValidateName without the ID rule: what any name, given
// or recorded, must be to be drawn on a row.
func validateNameText(name string) error {
	switch {
	case !utf8.ValidString(name):
		return errors.New("the name is not valid UTF-8")
	case len(name) > MaxNameLength:
		return fmt.Errorf("the name is longer than %d bytes", MaxNameLength)
	}
	for _, r := range name {
		if !unicode.IsPrint(r) {
			return errors.New("the name is one line of printable characters: it cannot contain control or invisible format characters")
		}
	}
	return nil
}

// refuseIDName refuses a name spelled as an ID (IsIDReference).
func refuseIDName(name string) error {
	if IsIDReference(name) {
		return fmt.Errorf("the name %q is spelled as a discobox ID: a command given it takes it as that ID, so it cannot name a discobox", name)
	}
	return nil
}

// IsIDReference reports whether a command reading text as a reference to a
// sandbox takes it as a full ID, as it stands, before it looks at any name: a
// generated ID's shape (id.IsGenerated), with a hostname's "sbx-" read as
// "sbx_" (id.Canonical). It is the one rule for that, used by the CLI's
// resolvers and by the names a listing shows, so the two cannot disagree: a
// name or title spelled so would list a sandbox by text that reaches another
// one, or reaches none. A short ID is not one: it is matched against names
// first, and a name that is also another sandbox's short ID is refused as
// ambiguous where it is used.
func IsIDReference(text string) bool {
	return idpkg.IsGenerated(idpkg.Canonical(idpkg.PrefixSandbox, text))
}

// ValidateDescription checks a description. Line breaks and tabs are allowed;
// other control characters are not, since a listing draws it as text.
func ValidateDescription(description string) error {
	switch {
	case !utf8.ValidString(description):
		return errors.New("the description is not valid UTF-8")
	case len(description) > MaxDescriptionLength:
		return fmt.Errorf("the description is longer than %d bytes", MaxDescriptionLength)
	}
	for _, r := range description {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return errors.New("the description cannot contain control characters other than line breaks and tabs")
		}
	}
	return nil
}

// ValidateTags checks a whole tag set.
func ValidateTags(tags map[string]string) error {
	if len(tags) > MaxTags {
		return fmt.Errorf("a sandbox holds at most %d tags, not %d", MaxTags, len(tags))
	}
	for _, key := range slices.Sorted(maps.Keys(tags)) {
		if err := ValidateKey(key); err != nil {
			return err
		}
		if err := ValidateValue(key, tags[key]); err != nil {
			return err
		}
	}
	return nil
}

// ValidateKey checks one tag key. A key is printable, has no whitespace, and
// uses neither `=` nor `,`: those two are what the selector grammar and the
// listing separate tags with, and a key containing either could not be
// filtered on or read back off a listing.
func ValidateKey(key string) error {
	switch {
	case key == "":
		return errors.New("a tag key cannot be empty")
	case !utf8.ValidString(key):
		return fmt.Errorf("tag key %q is not valid UTF-8", key)
	case len(key) > MaxKeyLength:
		return fmt.Errorf("tag key %q is longer than %d bytes", key, MaxKeyLength)
	}
	for _, r := range key {
		switch {
		case r == '=' || r == ',':
			return fmt.Errorf("tag key %q cannot contain %q", key, r)
		case unicode.IsSpace(r) || !unicode.IsPrint(r):
			return fmt.Errorf("tag key %q cannot contain whitespace or control characters", key)
		}
	}
	return nil
}

// ValidateValue checks one tag value. A value may be empty — a tag with no
// value is a plain label — and may contain spaces and `=`, but not `,`, which
// is what a listing separates tags with, nor line breaks or other control
// characters, since a listing draws it on one line.
func ValidateValue(key, value string) error {
	switch {
	case !utf8.ValidString(value):
		return fmt.Errorf("the value of tag %q is not valid UTF-8", key)
	case len(value) > MaxValueLength:
		return fmt.Errorf("the value of tag %q is longer than %d bytes", key, MaxValueLength)
	}
	for _, r := range value {
		switch {
		case r == ',':
			return fmt.Errorf("the value of tag %q cannot contain ','", key)
		case unicode.IsControl(r):
			return fmt.Errorf("the value of tag %q cannot contain control characters", key)
		}
	}
	return nil
}

// Change is an edit to meta. Whatever it does not name is left as it is,
// including what the sandbox wrote itself.
type Change struct {
	// Name, when set, replaces the name, normalized (NormalizeName): the
	// space around it trimmed, and every space in it the plain one. An empty
	// one clears it.
	Name *string
	// Description, when set, replaces the description; an empty one clears it.
	Description *string
	// SetTags adds or overwrites tags.
	SetTags map[string]string
	// RemoveTags deletes tags. Naming one the meta does not have is not an
	// error; naming one SetTags also names is, because the change does not say
	// which it means.
	RemoveTags []string
}

// Check validates the change on its own, as far as it can be without the meta
// it will apply to.
func (c Change) Check() error {
	_, err := Apply(Meta{}, c)
	return err
}

// Apply returns meta with the change made, and checks the result. meta itself
// is not modified.
func Apply(meta Meta, change Change) (Meta, error) {
	out := Meta{Name: meta.Name, Description: meta.Description, Tags: make(map[string]string, len(meta.Tags)+len(change.SetTags))}
	maps.Copy(out.Tags, meta.Tags)
	if change.Name != nil {
		out.Name = NormalizeName(*change.Name)
	}
	if change.Description != nil {
		out.Description = *change.Description
	}
	for _, key := range change.RemoveTags {
		if err := ValidateKey(key); err != nil {
			return Meta{}, err
		}
		if _, ok := change.SetTags[key]; ok {
			return Meta{}, fmt.Errorf("tag %q is both set and removed", key)
		}
		delete(out.Tags, key)
	}
	maps.Copy(out.Tags, change.SetTags)
	// A name the change sets is being given; one it leaves is recorded, and
	// an ID-shaped one already there does not block a change to the rest.
	if err := out.validate(change.Name != nil); err != nil {
		return Meta{}, err
	}
	return out, nil
}

// TagStrings is a tag set as a listing spells it: `key=value`, or `key` alone
// for a tag with no value, in key order.
func TagStrings(tags map[string]string) []string {
	out := make([]string, 0, len(tags))
	for _, key := range slices.Sorted(maps.Keys(tags)) {
		if value := tags[key]; value != "" {
			out = append(out, key+"="+value)
		} else {
			out = append(out, key)
		}
	}
	return out
}

// ParseTag reads one tag as TagStrings spells it: `key=value`, or `key` alone
// for a plain label. The value runs from the first `=`, so it may hold more.
func ParseTag(text string) (key, value string, err error) {
	key, value, _ = strings.Cut(text, "=")
	if err := ValidateKey(key); err != nil {
		return "", "", fmt.Errorf("tag %q: %w", text, err)
	}
	if err := ValidateValue(key, value); err != nil {
		return "", "", fmt.Errorf("tag %q: %w", text, err)
	}
	return key, value, nil
}

// ParseTags reads tags as ParseTag reads each, into one set. A key given twice
// is refused, because the texts do not say which value they mean. No texts is
// a nil set.
func ParseTags(texts []string) (map[string]string, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	tags := make(map[string]string, len(texts))
	for _, text := range texts {
		key, value, err := ParseTag(text)
		if err != nil {
			return nil, err
		}
		if _, ok := tags[key]; ok {
			return nil, fmt.Errorf("tag %q is set more than once", key)
		}
		tags[key] = value
	}
	return tags, nil
}

// FormatTags is TagStrings joined with commas: the form one listing column
// holds.
func FormatTags(tags map[string]string) string {
	return strings.Join(TagStrings(tags), ",")
}

// Summary is the description as a listing shows it: its first non-blank line.
func Summary(description string) string {
	for line := range strings.SplitSeq(description, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// Selector matches a tag set: `key` matches a set that has the key, whatever
// its value, and `key=value` one where the key has exactly that value.
type Selector struct {
	Key   string
	Value string
	// HasValue distinguishes `key=` — the key with an empty value, which is a
	// plain label — from `key`, which matches any value.
	HasValue bool
}

// ParseSelector reads `key` or `key=value`.
func ParseSelector(text string) (Selector, error) {
	key, value, hasValue := strings.Cut(strings.TrimSpace(text), "=")
	if err := ValidateKey(key); err != nil {
		return Selector{}, fmt.Errorf("tag selector %q: %w", text, err)
	}
	if err := ValidateValue(key, value); err != nil {
		return Selector{}, fmt.Errorf("tag selector %q: %w", text, err)
	}
	return Selector{Key: key, Value: value, HasValue: hasValue}, nil
}

// ParseSelectors reads every selector in texts.
func ParseSelectors(texts []string) ([]Selector, error) {
	out := make([]Selector, 0, len(texts))
	for _, text := range texts {
		selector, err := ParseSelector(text)
		if err != nil {
			return nil, err
		}
		out = append(out, selector)
	}
	return out, nil
}

// String is the selector as ParseSelector reads it.
func (s Selector) String() string {
	if s.HasValue {
		return s.Key + "=" + s.Value
	}
	return s.Key
}

// Matches reports whether tags satisfies the selector.
func (s Selector) Matches(tags map[string]string) bool {
	value, ok := tags[s.Key]
	return ok && (!s.HasValue || value == s.Value)
}

// MatchesAll reports whether tags satisfies every selector. No selectors
// match everything.
func MatchesAll(tags map[string]string, selectors []Selector) bool {
	for _, selector := range selectors {
		if !selector.Matches(tags) {
			return false
		}
	}
	return true
}
