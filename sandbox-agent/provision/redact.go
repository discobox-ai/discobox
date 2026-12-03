package provision

import (
	"regexp"
	"strings"
)

// Redacted is what a credential-like part of a URL is served as.
const Redacted = "REDACTED"

// urlPattern finds a URL in a log line: a scheme, "://", and what follows up
// to whitespace or a quote.
var urlPattern = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>` + "`" + `]+`)

// credentialParams are the query parameters, lowercased, whose values a
// served log line redacts (ADR 26-11-25-752 §5).
var credentialParams = map[string]bool{
	"token": true, "access_token": true, "refresh_token": true, "id_token": true,
	"sig": true, "signature": true, "key": true, "apikey": true, "api_key": true,
	"secret": true, "client_secret": true, "password": true, "passwd": true,
	"pwd": true, "auth": true, "authorization": true, "credential": true,
	"credentials": true, "session_token": true, "x-amz-signature": true,
	"x-amz-credential": true, "x-amz-security-token": true,
	"x-goog-signature": true, "x-goog-credential": true, "code": true,
}

// credentialSuffixes are endings of a parameter name that make it one:
// github_token, aws_secret, upload_key.
var credentialSuffixes = []string{"_token", "-token", "_key", "-key", "_secret", "-secret", "_signature", "-signature", "_sig", "_password", "-password"}

// credentialParam reports whether a query parameter's name looks like a
// credential's, case-insensitively.
func credentialParam(name string) bool {
	name = strings.ToLower(name)
	if credentialParams[name] {
		return true
	}
	for _, suffix := range credentialSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// RedactLine replaces, in every URL in line, the value of each query
// parameter named like a credential and the password of the URL's user info
// with Redacted (ADR 26-11-25-752 §5). It is best effort: a credential
// printed any other way passes through. The rest of the line is left as it
// is, byte for byte.
func RedactLine(line string) string {
	if !strings.Contains(line, "://") {
		return line
	}
	return urlPattern.ReplaceAllStringFunc(line, redactURL)
}

func redactURL(raw string) string {
	scheme, rest, _ := strings.Cut(raw, "://")
	// User info: up to the first "@" before the path.
	authorityEnd := strings.IndexAny(rest, "/?#")
	if authorityEnd < 0 {
		authorityEnd = len(rest)
	}
	if at := strings.LastIndex(rest[:authorityEnd], "@"); at >= 0 {
		if user, _, hasPassword := strings.Cut(rest[:at], ":"); hasPassword {
			rest = user + ":" + Redacted + rest[at:]
		}
	}
	question := strings.IndexByte(rest, '?')
	if question < 0 {
		return scheme + "://" + rest
	}
	query, fragment := rest[question+1:], ""
	if hash := strings.IndexByte(query, '#'); hash >= 0 {
		query, fragment = query[:hash], query[hash:]
	}
	params := strings.Split(query, "&")
	for i, param := range params {
		name, _, hasValue := strings.Cut(param, "=")
		if hasValue && credentialParam(unescapeName(name)) {
			params[i] = name + "=" + Redacted
		}
	}
	return scheme + "://" + rest[:question+1] + strings.Join(params, "&") + fragment
}

// unescapeName reads a parameter name's percent escapes of the characters a
// credential's name uses, so X%2DAmz%2DSignature is X-Amz-Signature.
func unescapeName(name string) string {
	if !strings.Contains(name, "%") {
		return name
	}
	replacer := strings.NewReplacer("%2D", "-", "%2d", "-", "%5F", "_", "%5f", "_")
	return replacer.Replace(name)
}
