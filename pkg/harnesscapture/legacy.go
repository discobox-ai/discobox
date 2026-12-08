package harnesscapture

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// UpgradeLegacyJSON converts persisted delivery data without executing legacy
// templates. Only the shipped trust suffixes and exact credential references
// are recognized. Unknown executable content is refused rather than discarded.
func UpgradeLegacyJSON(data []byte) ([]byte, error) {
	next, refused, err := UpgradeLegacyJSONLeniently(data)
	if err != nil {
		return nil, err
	}
	if len(refused) > 0 {
		return nil, refused[0].Err
	}
	return next, nil
}

// LegacyRefusal is a templated file the upgrade could not convert.
type LegacyRefusal struct {
	Path string
	Err  error
}

// UpgradeLegacyJSONLeniently converts every templated file it can, as
// UpgradeLegacyJSON does, and names each one it cannot in refused instead of
// failing. A refused file keeps its content verbatim and loses the retired
// template flag, so it is the literal text every reader of the document
// already takes it for. err is only a document that is not JSON.
func UpgradeLegacyJSONLeniently(data []byte) (next []byte, refused []LegacyRefusal, err error) {
	if !strings.Contains(string(data), `"template"`) && !strings.Contains(string(data), `"templateSuffix"`) {
		return data, nil, nil
	}
	var root any
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return nil, nil, err
	}
	var upgrade func(any) any
	upgrade = func(v any) any {
		switch obj := v.(type) {
		case []any:
			result := make([]any, 0, len(obj))
			for _, child := range obj {
				if next := upgrade(child); next != nil || child == nil {
					result = append(result, next)
				}
			}
			return result
		case map[string]any:
			if content, ok := obj["content"].(string); ok && obj["template"] == true {
				path, _ := obj["path"].(string)
				converted, seed, err := convertLegacyFile(path, content)
				switch {
				case err != nil:
					refused = append(refused, LegacyRefusal{Path: path, Err: err})
				case seed:
					return nil
				default:
					obj["content"] = converted
				}
				delete(obj, "template")
			}
			// Metadata's old Codex suffix has no meaning in literal settings.
			delete(obj, "templateSuffix")
			for k, child := range obj {
				obj[k] = upgrade(child)
			}
		}
		return v
	}
	root = upgrade(root)
	next, err = json.Marshal(root)
	if err != nil {
		return nil, nil, err
	}
	return next, refused, nil
}

// convertLegacyFile converts one templated file's content to literal
// settings, or says it is a shipped Claude seed, which carries nothing a user
// chose and is dropped.
func convertLegacyFile(path, content string) (converted string, seed bool, err error) {
	if path == ".claude.json" && slices.Contains(legacyClaudeSeeds, content) {
		return "", true, nil
	}
	if path == ".codex/config.toml" {
		for _, suffix := range legacyCodexTrust {
			if strings.HasSuffix(strings.TrimSpace(content), strings.TrimSpace(suffix)) {
				content = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(content), strings.TrimSpace(suffix)))
				break
			}
		}
		if strings.Contains(content, "{{") {
			return "", false, errors.New("unrecognized legacy harness settings template")
		}
		if content != "" {
			content += "\n"
		}
		return content, false, nil
	}
	var doc any
	if json.Unmarshal([]byte(content), &doc) != nil {
		return "", false, errors.New("legacy harness credential template is not JSON")
	}
	var convert func(any) (any, error)
	convert = func(v any) (any, error) {
		switch x := v.(type) {
		case string:
			if m := legacySecret.FindStringSubmatch(x); len(m) == 2 {
				return map[string]any{"$secret": m[1]}, nil
			}
			if strings.Contains(x, "{{") {
				return nil, errors.New("unrecognized legacy harness credential template")
			}
		case map[string]any:
			for k, c := range x {
				n, e := convert(c)
				if e != nil {
					return nil, e
				}
				x[k] = n
			}
		case []any:
			for k, c := range x {
				n, e := convert(c)
				if e != nil {
					return nil, e
				}
				x[k] = n
			}
		}
		return v, nil
	}
	doc, err = convert(doc)
	if err != nil {
		return "", false, err
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", false, err
	}
	return string(b) + "\n", false, nil
}

var legacySecret = regexp.MustCompile(`^\{\{\s*\.secrets\.([A-Z_][A-Z0-9_]*)\s*\}\}$`)

const legacySourceTrust = `{{- range .sources }}{{- if eq .slug "primary" }}
[projects.{{ .target | json }}]
trust_level = "trusted"
{{- end }}{{- end }}`
const legacyWorkingTrust = `[projects.{{ .workingDir | json }}]
trust_level = "trusted"`

var legacyCodexTrust = []string{
	"{{- if .workingDir }}\n" + legacyWorkingTrust + "\n{{- else }}" + legacySourceTrust + "{{- end }}",
	"{{- if .workingDir }}\n\n" + legacyWorkingTrust + "\n{{- end }}",
	"{{- if .workingDir }}\n" + legacyWorkingTrust + "\n{{- end }}",
	legacySourceTrust, legacyWorkingTrust,
}

// legacyClaudeSeeds is every .claude.json seed a release shipped: v0.1.0
// through v0.6.0-alpha.3, v0.6.0 through v0.18.1, and the v0.19.0 release
// candidates. The seed carries nothing a user chose, so it is dropped.
var legacyClaudeSeeds = []string{
	"{\n  \"hasCompletedOnboarding\": true\n  {{- if .secrets.ANTHROPIC_API_KEY }},\n  \"primaryApiKey\": {{ .secrets.ANTHROPIC_API_KEY | json }}\n  {{- end }}\n  {{- range .sources }}{{- if eq .slug \"primary\" }},\n  \"projects\": {\n    {{ .target | json }}: {\n      \"hasTrustDialogAccepted\": true\n    }\n  }\n  {{- end }}{{- end }}\n}",
	"{\n  \"hasCompletedOnboarding\": true\n  {{- if .secrets.ANTHROPIC_API_KEY }},\n  \"primaryApiKey\": {{ .secrets.ANTHROPIC_API_KEY | json }}\n  {{- end }},\n  \"projects\": {\n    {{ .workingDir | json }}: {\n      \"hasTrustDialogAccepted\": true\n    }\n  }\n}",
	"{\n  \"hasCompletedOnboarding\": true,\n  \"hasSeenAutoDefaultNudge\": true\n  {{- if .secrets.ANTHROPIC_API_KEY }},\n  \"primaryApiKey\": {{ .secrets.ANTHROPIC_API_KEY | json }}\n  {{- end }},\n  \"projects\": {\n    {{ .workingDir | json }}: {\n      \"hasTrustDialogAccepted\": true\n    }\n  }\n}",
}
