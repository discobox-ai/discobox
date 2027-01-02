package sandboxmeta

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/programstatus"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		want    Meta
		wantErr string
	}{
		{name: "empty file is no meta", data: "", want: Meta{Tags: map[string]string{}}},
		{name: "whitespace is no meta", data: " \n\t", want: Meta{Tags: map[string]string{}}},
		{name: "empty object", data: "{}", want: Meta{Tags: map[string]string{}}},
		{
			name: "description and tags",
			data: `{"description": "Fixing the reaper\nand its test", "tags": {"wip": "", "ticket": "ENG-12"}}`,
			want: Meta{Description: "Fixing the reaper\nand its test", Tags: map[string]string{"wip": "", "ticket": "ENG-12"}},
		},
		{
			name: "a name alone",
			data: `{"name": "Daily GH Check In"}`,
			want: Meta{Name: "Daily GH Check In", Tags: map[string]string{}},
		},
		{
			name: "a padded name is read trimmed, and measured trimmed",
			data: `{"name": "  ` + strings.Repeat("n", MaxNameLength) + `  "}`,
			want: Meta{Name: strings.Repeat("n", MaxNameLength), Tags: map[string]string{}},
		},
		{name: "a line break in the name is refused", data: `{"name": "a\nb"}`, wantErr: "one line"},
		{
			name: "an ideographic or no-break space in the name is a space",
			data: `{"name": "\u3000日次\u3000チェック\u00a0x "}`,
			want: Meta{Name: "日次 チェック x", Tags: map[string]string{}},
		},
		{name: "a line separator in the name is refused", data: `{"name": "a\u2028b"}`, wantErr: "one line"},
		{name: "a bidirectional override in the name is refused", data: `{"name": "a\u202eb"}`, wantErr: "invisible format"},
		{name: "an escape in the name is refused", data: `{"name": "a\u001b[2Jb"}`, wantErr: "one line"},
		{
			name: "a name in another script, with an emoji",
			data: `{"name": "日次チェック ✳ café"}`,
			want: Meta{Name: "日次チェック ✳ café", Tags: map[string]string{}},
		},
		{name: "a name too long is refused", data: `{"name": "` + strings.Repeat("n", MaxNameLength+1) + `"}`, wantErr: "longer than"},
		{name: "a list is not meta", data: `["wip"]`, wantErr: "JSON object"},
		{name: "an unknown field is refused", data: `{"title": "x"}`, wantErr: "unknown field"},
		{name: "a non-string tag value is refused", data: `{"tags": {"count": 3}}`, wantErr: "JSON object"},
		{name: "two values are refused", data: `{} {}`, wantErr: "more than one"},
		{name: "one bad key refuses the file", data: `{"tags": {"ok": "", "a=b": ""}}`, wantErr: `cannot contain '='`},
		{name: "a line break in a tag value is refused", data: `{"tags": {"note": "a\nb"}}`, wantErr: "control characters"},
		{name: "a control character in the description is refused", data: `{"description": "a\u0007"}`, wantErr: "control characters"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse([]byte(tt.data))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Parse() error = %v, want it to mention %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Parse() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestParseRefusesAnOversizedFile(t *testing.T) {
	if _, err := Parse(make([]byte, MaxFileSize+1)); err == nil {
		t.Fatal("Parse() of an oversized file succeeded")
	}
}

func TestEncodeRoundTrips(t *testing.T) {
	meta := Meta{Name: "the reaper", Description: "what it is for", Tags: map[string]string{"zeta": "1", "alpha": ""}}
	data, err := Encode(meta)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"name\": \"the reaper\",\n  \"description\": \"what it is for\",\n  \"tags\": {\n    \"alpha\": \"\",\n    \"zeta\": \"1\"\n  }\n}\n"
	if string(data) != want {
		t.Fatalf("Encode() = %q, want %q", data, want)
	}
	back, err := Parse(data)
	if err != nil || !reflect.DeepEqual(back, meta) {
		t.Fatalf("Parse(Encode()) = %v, %v; want %v", back, err, meta)
	}
	if empty, _ := Encode(Meta{}); string(empty) != "{}\n" {
		t.Fatalf("Encode(Meta{}) = %q, want an empty object", empty)
	}
}

func TestValidateKey(t *testing.T) {
	for _, key := range []string{"wip", "team/area", "ticket.id", "日本"} {
		if err := ValidateKey(key); err != nil {
			t.Errorf("ValidateKey(%q) = %v, want nil", key, err)
		}
	}
	for _, key := range []string{"", "a b", "a=b", "a,b", "tab\t", strings.Repeat("k", MaxKeyLength+1)} {
		if err := ValidateKey(key); err == nil {
			t.Errorf("ValidateKey(%q) = nil, want an error", key)
		}
	}
}

func TestValidateLimits(t *testing.T) {
	tags := map[string]string{}
	for i := range MaxTags + 1 {
		tags[strings.Repeat("k", i+1)] = ""
	}
	if err := ValidateTags(tags); err == nil {
		t.Fatal("ValidateTags() of too many tags succeeded")
	}
	if err := ValidateValue("k", strings.Repeat("v", MaxValueLength+1)); err == nil {
		t.Fatal("ValidateValue() of an oversized value succeeded")
	}
	if err := ValidateDescription(strings.Repeat("d", MaxDescriptionLength+1)); err == nil {
		t.Fatal("ValidateDescription() of an oversized description succeeded")
	}
	if err := ValidateValue("k", "ENG-1,ENG-2"); err == nil {
		t.Fatal("ValidateValue() of a value with a comma succeeded; a listing would read it as two tags")
	}
	if err := ValidateValue("k", "spaces and = are fine"); err != nil {
		t.Fatalf("ValidateValue() = %v, want nil", err)
	}
	if err := ValidateDescription("two\nlines\twith a tab"); err != nil {
		t.Fatalf("ValidateDescription() = %v, want nil", err)
	}
}

func TestApply(t *testing.T) {
	current := Meta{Description: "old", Tags: map[string]string{"wip": "", "ticket": "ENG-1"}}
	got, err := Apply(current, Change{SetTags: map[string]string{"ticket": "ENG-2", "owner": "sam"}, RemoveTags: []string{"wip", "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	want := Meta{Description: "old", Tags: map[string]string{"ticket": "ENG-2", "owner": "sam"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Apply() = %v, want %v", got, want)
	}
	if _, ok := current.Tags["owner"]; ok || current.Tags["ticket"] != "ENG-1" {
		t.Fatalf("Apply() modified its input: %v", current)
	}

	description := "new"
	got, err = Apply(current, Change{Description: &description})
	if err != nil || got.Description != "new" || !reflect.DeepEqual(got.Tags, current.Tags) {
		t.Fatalf("Apply() of a description = %v, %v", got, err)
	}
	cleared := ""
	if got, _ = Apply(current, Change{Description: &cleared}); got.Description != "" {
		t.Fatalf("Apply() clearing the description = %q", got.Description)
	}

	named := "\u3000Daily GH\u00a0Check In  "
	got, err = Apply(current, Change{Name: &named})
	if err != nil || got.Name != "Daily GH Check In" || got.Description != "old" || !reflect.DeepEqual(got.Tags, current.Tags) {
		t.Fatalf("Apply() of a name = %v, %v; want it trimmed and the rest kept", got, err)
	}
	// A change that names nothing else leaves a name alone, and an empty one
	// clears it.
	if kept, _ := Apply(got, Change{Description: &description}); kept.Name != "Daily GH Check In" {
		t.Fatalf("Apply() of a description changed the name to %q", kept.Name)
	}
	if unnamed, _ := Apply(got, Change{Name: &cleared}); unnamed.Name != "" {
		t.Fatalf("Apply() clearing the name = %q", unnamed.Name)
	}
	twoLines := "a\nb"

	for _, bad := range []Change{
		{Name: &twoLines},
		{SetTags: map[string]string{"wip": "x"}, RemoveTags: []string{"wip"}},
		{SetTags: map[string]string{"bad key": ""}},
		{RemoveTags: []string{"a=b"}},
	} {
		if _, err := Apply(current, bad); err == nil {
			t.Errorf("Apply(%+v) succeeded", bad)
		}
		if err := bad.Check(); err == nil {
			t.Errorf("Check(%+v) succeeded", bad)
		}
	}
}

func TestFormatting(t *testing.T) {
	if got := FormatTags(map[string]string{"wip": "", "ticket": "ENG-12"}); got != "ticket=ENG-12,wip" {
		t.Fatalf("FormatTags() = %q", got)
	}
	if got := FormatTags(nil); got != "" {
		t.Fatalf("FormatTags(nil) = %q, want empty", got)
	}
	if got := Summary("\n  Fixing the reaper  \nmore detail"); got != "Fixing the reaper" {
		t.Fatalf("Summary() = %q", got)
	}
}

func TestSelectors(t *testing.T) {
	tags := map[string]string{"wip": "", "ticket": "ENG-12"}
	tests := []struct {
		selector string
		want     bool
	}{
		{"wip", true},
		{"wip=", true},
		{"ticket", true},
		{"ticket=ENG-12", true},
		{"ticket=ENG-13", false},
		{"ticket=", false},
		{"owner", false},
	}
	for _, tt := range tests {
		selector, err := ParseSelector(tt.selector)
		if err != nil {
			t.Fatalf("ParseSelector(%q) = %v", tt.selector, err)
		}
		if got := selector.Matches(tags); got != tt.want {
			t.Errorf("%q.Matches() = %v, want %v", tt.selector, got, tt.want)
		}
		if selector.String() != tt.selector {
			t.Errorf("String() = %q, want %q", selector.String(), tt.selector)
		}
	}
	if _, err := ParseSelector("bad key"); err == nil {
		t.Fatal("ParseSelector() of an invalid key succeeded")
	}
	all, err := ParseSelectors([]string{"wip", "ticket=ENG-12"})
	if err != nil {
		t.Fatal(err)
	}
	if !MatchesAll(tags, all) || MatchesAll(map[string]string{"wip": ""}, all) || !MatchesAll(nil, nil) {
		t.Fatal("MatchesAll() did not require every selector")
	}
}

// ParseTag reads back what TagStrings writes, and names the argument it
// refuses.
func TestParseTag(t *testing.T) {
	for _, tt := range []struct{ text, key, value string }{
		{"wip", "wip", ""},
		{"wip=", "wip", ""},
		{"ticket=ENG-12", "ticket", "ENG-12"},
		{"query=a=b c", "query", "a=b c"},
	} {
		key, value, err := ParseTag(tt.text)
		if err != nil || key != tt.key || value != tt.value {
			t.Errorf("ParseTag(%q) = %q, %q, %v; want %q, %q", tt.text, key, value, err, tt.key, tt.value)
		}
	}
	for _, text := range []string{"", "=x", "bad key", "a,b", "ticket=a,b", "ticket=a\nb"} {
		if _, _, err := ParseTag(text); err == nil || !strings.Contains(err.Error(), strconv.Quote(text)) {
			t.Errorf("ParseTag(%q) error = %v, want one naming the argument", text, err)
		}
	}
}

func TestTitle(t *testing.T) {
	cases := []struct{ name, title, fallback, msg, want string }{
		{"", "", "", "", ""},
		{"", "", "brave-otter", "", "brave-otter"},
		{"  Daily check ", "", "brave-otter", "", "Daily check"},
		// A given name replaces the terminal title rather than heading it.
		{"Daily check", "Reaper cleanup", "brave-otter", "", "Daily check"},
		{"", " Reaper cleanup ", "brave-otter", "", "Reaper cleanup"},
		// The msg follows the resolved title, whichever that is.
		{"Daily check", "Reaper cleanup", "brave-otter", "Running the tests", "Daily check: Running the tests"},
		{"", "Reaper cleanup", "brave-otter", " Running the tests ", "Reaper cleanup: Running the tests"},
		{"", "", "brave-otter", "Running the tests", "brave-otter: Running the tests"},
		{"", "", "", "Running the tests", "Running the tests"},
		// Both are a program's free text, made displayable.
		{"Daily check", "", "brave-otter", "fix\x1b the\u202e reaper", "Daily check: fix the reaper"},
		{"Daily check", "", "brave-otter", "\x07", "Daily check"},
		{"", "Reaper\x1b]0;x\x07 \u202ecleanup", "brave-otter", "", "Reaper]0;x cleanup"},
		{"", "\x07", "brave-otter", "Running the tests", "brave-otter: Running the tests"},
		// A title spelled as a discobox ID is no title: a command given that
		// ID acts on the discobox it names, not on this one.
		{"", "sbx_01hqzhp60emtc2nx", "brave-otter", "", "brave-otter"},
		{"", " sbx-01hqzhp60emtc2nx ", "brave-otter", "Running the tests", "brave-otter: Running the tests"},
		{"", "redo sbx_01hqzhp60emtc2nx", "brave-otter", "", "brave-otter"},
	}
	for _, tc := range cases {
		if got := Title(tc.name, tc.title, tc.fallback, tc.msg); got != tc.want {
			t.Errorf("Title(%q, %q, %q, %q) = %q, want %q", tc.name, tc.title, tc.fallback, tc.msg, got, tc.want)
		}
	}
}

// Name is Title without the msg: the part a sandbox event carries, which a
// msg never changes.
func TestName(t *testing.T) {
	cases := []struct{ name, title, fallback, want string }{
		{"", "", "", ""},
		{"", "", "brave-otter", "brave-otter"},
		{"  Daily check ", "Reaper cleanup", "brave-otter", "Daily check"},
		{"", " Reaper cleanup ", "brave-otter", "Reaper cleanup"},
		{"", "\x07", "brave-otter", "brave-otter"},
		{"", "Reaper\x1b]0;x\x07 \u202ecleanup", "brave-otter", "Reaper]0;x cleanup"},
		// A name or title spelled as an ID is none (IsIDReference).
		{"", "sbx_01hqzhp60emtc2nx", "brave-otter", "brave-otter"},
		{"sbx-01hqzhp60emtc2nx", "Reaper cleanup", "brave-otter", "Reaper cleanup"},
		{"", "fix sbx_01hqzhp60emtc2nx later", "brave-otter", "fix sbx_01hqzhp60emtc2nx later"},
	}
	for _, tc := range cases {
		if got := Name(tc.name, tc.title, tc.fallback); got != tc.want {
			t.Errorf("Name(%q, %q, %q) = %q, want %q", tc.name, tc.title, tc.fallback, got, tc.want)
		}
		if got, title := Name(tc.name, tc.title, tc.fallback), Title(tc.name, tc.title, tc.fallback, ""); got != title {
			t.Errorf("Name(%q, %q, %q) = %q, but Title with no msg = %q", tc.name, tc.title, tc.fallback, got, title)
		}
	}
}

// A command given a full discobox ID acts on the discobox with that ID without
// looking at names, so a name spelled as one would show in the listing beside a
// box the ID does not reach: `discobox rm <that name>` archives the other box.
// Such a name is refused when it is given.
func TestNameCannotBeADiscoboxID(t *testing.T) {
	// Every text a command takes as a full ID, as it stands (IsIDReference).
	for _, name := range []string{"sbx_01hqzhp60emtc2nx", "sbx-01hqzhp60emtc2nx", "redo sbx_01hqzhp60emtc2nx", "pool_01hqzhp60emtc2nx"} {
		if err := ValidateName(name); err == nil {
			t.Errorf("ValidateName(%q) = nil, want a discobox ID refused as a name", name)
		}
		if err := (Change{Name: &name}).Check(); err == nil {
			t.Errorf("Change{Name: %q}.Check() = nil, want a discobox ID refused as a name", name)
		}
		if err := (Meta{Name: name}).Validate(); err == nil {
			t.Errorf("Meta{Name: %q}.Validate() = nil, want a discobox ID refused as a name", name)
		}
	}
	// A name that only mentions an ID, or a short one, is still a name.
	for _, name := range []string{"sbx_01hq", "fix sbx_01hqzhp60emtc2nx later"} {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q) = %v, want it allowed", name, err)
		}
	}
}

// A meta file that already holds an ID-shaped name — given before such names
// were refused, or written by the sandbox — is still read, and still takes
// every other change, so the sandbox is not stuck with it; the name is never
// shown, and a change that sets it again is refused.
func TestARecordedIDNameIsReadButNeverShown(t *testing.T) {
	meta, err := Parse([]byte(`{"name": "sbx_01hqzhp60emtc2nx", "tags": {"wip": ""}}`))
	if err != nil {
		t.Fatalf("Parse() = %v, want the file read", err)
	}
	if got := Name(meta.Name, "Reaper cleanup", "brave-otter"); got != "Reaper cleanup" {
		t.Errorf("Name() = %q, want the ID-shaped name passed over for the title", got)
	}
	if got := Name(meta.Name, "", "brave-otter"); got != "brave-otter" {
		t.Errorf("Name() = %q, want the ID-shaped name passed over for the fallback", got)
	}
	tagged, err := Apply(meta, Change{SetTags: map[string]string{"ticket": "ENG-12"}})
	if err != nil {
		t.Fatalf("Apply(tag change) = %v, want it to apply beside the recorded name", err)
	}
	if tagged.Name != meta.Name {
		t.Errorf("Apply(tag change) name = %q, want %q left as it was", tagged.Name, meta.Name)
	}
	renamed := "Daily check"
	if out, err := Apply(meta, Change{Name: &renamed}); err != nil || out.Name != renamed {
		t.Errorf("Apply(rename) = %q, %v; want %q", out.Name, err, renamed)
	}
	again := "sbx-01hqzhp60emtc2nx"
	if _, err := Apply(meta, Change{Name: &again}); err == nil {
		t.Error("Apply(rename to an ID) = nil error, want it refused")
	}
}

func TestParseTags(t *testing.T) {
	got, err := ParseTags([]string{"repo=a/b", "wip", "note=x=y"})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"repo": "a/b", "wip": "", "note": "x=y"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseTags() = %v, want %v", got, want)
	}
	if got, err := ParseTags(nil); got != nil || err != nil {
		t.Fatalf("ParseTags(nil) = %v, %v; want nil, nil", got, err)
	}
	if _, err := ParseTags([]string{"job=a", "job=b"}); err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("ParseTags() of a key given twice = %v, want a refusal", err)
	}
	if _, err := ParseTags([]string{"bad key"}); err == nil {
		t.Fatal("ParseTags() accepted a key with whitespace")
	}
}

// A box tagged as waiting whose program has ended its turn is blocked on what
// the tag names, from when it was tagged or reported, whichever is later; a
// working or blocked program, or an untagged box, is as its program reported.
func TestAgentStatus(t *testing.T) {
	reported := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	earlier, later := reported.Add(-time.Minute), reported.Add(time.Minute)
	for name, tc := range map[string]struct {
		tags     map[string]string
		state    programstatus.State
		kind     programstatus.Kind
		taggedAt time.Time
		want     programstatus.State
		wantKind programstatus.Kind
		wantAt   time.Time
	}{
		"needs-input idle":       {map[string]string{"needs-input": ""}, programstatus.Idle, "", earlier, programstatus.Blocked, programstatus.NeedsInput, reported},
		"blocked idle":           {map[string]string{"blocked": "waiting on CI"}, programstatus.Idle, "", later, programstatus.Blocked, programstatus.TaggedBlocked, later},
		"needs-input done":       {map[string]string{"needs-input": ""}, programstatus.Done, "", earlier, programstatus.Blocked, programstatus.NeedsInput, reported},
		"both tags":              {map[string]string{"blocked": "", "needs-input": ""}, programstatus.Idle, "", earlier, programstatus.Blocked, programstatus.TaggedBlocked, reported},
		"needs-input working":    {map[string]string{"needs-input": ""}, programstatus.Working, "", later, programstatus.Working, "", reported},
		"needs-input blocked":    {map[string]string{"needs-input": ""}, programstatus.Blocked, programstatus.Permission, later, programstatus.Blocked, programstatus.Permission, reported},
		"blocked error":          {map[string]string{"blocked": ""}, programstatus.Error, "", later, programstatus.Error, "", reported},
		"untagged idle":          {nil, programstatus.Idle, "", later, programstatus.Idle, "", reported},
		"another tag idle":       {map[string]string{"ready": ""}, programstatus.Idle, "", later, programstatus.Idle, "", reported},
		"tag spelled as a value": {map[string]string{"state": "needs-input"}, programstatus.Idle, "", later, programstatus.Idle, "", reported},
	} {
		got := AgentStatus(programstatus.Status{State: tc.state, Kind: tc.kind, App: "claude-code", Msg: "done here", ReportedAt: reported}, tc.tags, tc.taggedAt)
		if got.State != tc.want || got.Kind != tc.wantKind || !got.ReportedAt.Equal(tc.wantAt) {
			t.Errorf("%s: AgentStatus = %s:%s at %v, want %s:%s at %v", name, got.State, got.Kind, got.ReportedAt, tc.want, tc.wantKind, tc.wantAt)
		}
		if got.App != "claude-code" || got.Msg != "done here" {
			t.Errorf("%s: AgentStatus = %+v, want the program's app and msg kept", name, got)
		}
	}
}

// Shown is Name's own test of a name or title, so code that must agree with
// what Name shows can ask it.
func TestShownIsWhatNameShows(t *testing.T) {
	for _, text := range []string{"", "  ", "sbx_2fkah1mmn1wmb8pe", " sbx-2fkah1mmn1wmb8pe ", "fix the reaper", " sbx_01hq ", "fix sbx_2fkah1mmn1wmb8pe later"} {
		shown := Name(text, "", "fallback") != "fallback"
		if got := Shown(text); got != shown {
			t.Errorf("Shown(%q) = %v, but Name shows it: %v", text, got, shown)
		}
	}
	for text, want := range map[string]bool{"": false, "sbx_2fkah1mmn1wmb8pe": false, "fix the reaper": true} {
		if got := Shown(text); got != want {
			t.Errorf("Shown(%q) = %v, want %v", text, got, want)
		}
	}
}
