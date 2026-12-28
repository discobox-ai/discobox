package sandboxcreate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/secretroute"
)

// secretNameHints are substrings that mark an --env variable name as sensitive,
// so its value is injected as a resolved secret rather than a plain environment
// variable. Use KEY!=VALUE to override.
var secretNameHints = []string{"KEY", "TOKEN", "PASS", "SECRET"}

// EnvAndSecretsFromOptions splits --env and --secret flags into the plain
// environment map and the inline secrets the create stores.
//
//   - --secret KEY[=VALUE|=@FILE][@HOST] stores a secret the create binds to
//     KEY. Its value is $KEY from this shell when nothing follows KEY, FILE's
//     contents (one trailing newline dropped) after =@, or VALUE itself — the
//     last resort, since a value on the command line reaches shell history
//     and the process list. It is sent anywhere (route `*`, ADR 26-10-27-939
//     §2) unless @HOST names where: HOST is what follows the last @, so a
//     value or path holding an @ of its own ends with one (KEY=me@example.com@).
//     An @ straight after = always means a file: a host cannot follow an empty
//     value. An existing secret is bound with --bind, never named here.
//   - --env KEY=VALUE / --env KEY is a plain variable, unless KEY looks sensitive
//     (contains KEY, TOKEN, PASS, or SECRET), in which case it becomes a secret.
//   - --env KEY!=VALUE forces a plain variable even when the name looks sensitive.
func EnvAndSecretsFromOptions(envArgs, secretArgs []string) (map[string]string, []apimodel.SandboxSecretInput, error) {
	env := map[string]string{}
	var secrets []apimodel.SandboxSecretInput
	seen := map[string]bool{}

	claim := func(key string) error {
		if seen[key] {
			return fmt.Errorf("duplicate variable %q across --env/--secret", key)
		}
		seen[key] = true
		return nil
	}

	for _, arg := range secretArgs {
		input, err := inlineSecret(arg)
		if err != nil {
			return nil, nil, err
		}
		if err := claim(input.Env); err != nil {
			return nil, nil, err
		}
		secrets = append(secrets, input)
	}

	for _, arg := range envArgs {
		v, err := parseEnvArg(arg)
		if err != nil {
			return nil, nil, err
		}
		if !v.set {
			continue
		}
		if err := claim(v.key); err != nil {
			return nil, nil, err
		}
		if !v.forcePlain && KeyLooksSecret(v.key) {
			secrets = append(secrets, apimodel.SandboxSecretInput{Env: v.key, Value: v.value})
			continue
		}
		env[v.key] = v.value
	}

	return env, secrets, nil
}

// envArg is one --env argument read: KEY[!][=VALUE].
type envArg struct {
	key, value string
	// forcePlain is the ! that keeps a sensitive-looking name plain.
	forcePlain bool
	// set is false for a bare KEY this shell has no value for.
	set bool
}

func parseEnvArg(arg string) (envArg, error) {
	key, value, set := strings.Cut(arg, "=")
	key = strings.TrimSpace(key)
	out := envArg{forcePlain: strings.HasSuffix(key, "!"), value: value, set: set}
	out.key = strings.TrimSpace(strings.TrimSuffix(key, "!"))
	if out.key == "" {
		return envArg{}, fmt.Errorf("env must be in KEY=VALUE or KEY form")
	}
	if !set {
		out.value, out.set = os.LookupEnv(out.key)
	}
	return out, nil
}

// secretArg is one --secret argument, KEY[=VALUE|=@FILE][@HOST], taken apart.
// A FILE is not read yet: it may be a pipe, which gives its value up once.
type secretArg struct {
	key, host string
	// text is the value, or the FILE that holds it when fromFile is set.
	text     string
	fromFile bool
}

func parseSecretArg(arg string) (secretArg, error) {
	key, rest, hasValue := strings.Cut(arg, "=")
	fromFile := hasValue && strings.HasPrefix(rest, "@")
	if fromFile {
		rest = rest[1:]
	}
	if !hasValue {
		// KEY or KEY@HOST: the host is still what follows the last @.
		key, rest = splitHostless(key)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return secretArg{}, fmt.Errorf("secret must be KEY (from this shell), KEY=@FILE or KEY=VALUE, each with an optional @HOST; bind a stored secret with --bind SECRET[:VAR]")
	}
	out := secretArg{key: key, text: rest, fromFile: fromFile}
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		host, err := inlineSecretHost(rest[at+1:])
		if err != nil {
			return secretArg{}, fmt.Errorf("--secret %s: %w; a value or path holding an @ ends with one, as in %s=me@example.com@", key, err, key)
		}
		out.text, out.host = rest[:at], host
	}
	if !hasValue {
		// Refused here, before the name goes anywhere: what this shell does
		// not have may be a value typed where its name belongs.
		value, ok := os.LookupEnv(key)
		if !ok {
			return secretArg{}, fmt.Errorf("--secret %s: %s is not set in this shell; export it, or read it from a file with %s=@FILE", key, key, key)
		}
		out.text = value
	}
	return out, nil
}

// inlineSecret reads one --secret argument, its value included, into the
// inline secret a create stores.
func inlineSecret(arg string) (apimodel.SandboxSecretInput, error) {
	s, err := parseSecretArg(arg)
	if err != nil {
		return apimodel.SandboxSecretInput{}, err
	}
	value := s.text
	if s.fromFile {
		path := s.text
		if home, err := os.UserHomeDir(); err == nil && (path == "~" || strings.HasPrefix(path, "~/")) {
			path = filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return apimodel.SandboxSecretInput{}, fmt.Errorf("--secret %s: read %s: %w", s.key, s.text, err)
		}
		value = strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	}
	if value == "" {
		return apimodel.SandboxSecretInput{}, fmt.Errorf("--secret %s: the value is empty", s.key)
	}
	input := apimodel.SandboxSecretInput{Env: s.key, Value: value}
	if s.host != "" {
		input.SetHost(apiclientgen.NewOptString(s.host))
	}
	return input, nil
}

// splitHostless splits KEY@HOST into the key and "@HOST", the shape the rest
// of the argument would have had after a value.
func splitHostless(arg string) (key, rest string) {
	if at := strings.LastIndex(arg, "@"); at >= 0 {
		return arg[:at], arg[at:]
	}
	return arg, ""
}

// inlineSecretHost reads the host after an inline secret's last @: empty is
// none, sent anywhere. A host is a name with a dot in it, localhost, or `*`,
// and is exact: `*.suffix` is the hosts beneath suffix. A word with no dot is far likelier the tail of a password than a host, and
// is refused rather than taken for one.
func inlineSecretHost(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", nil
	}
	route, err := secretroute.Normalize(secretroute.Route{Hosts: []string{text}})
	if err != nil {
		return "", fmt.Errorf("%q after the last @ is not a host", text)
	}
	host := route.Hosts[0]
	if host != secretroute.AnyHost && host != "localhost" && !strings.Contains(host, ".") {
		return "", fmt.Errorf("%q after the last @ is not a host", text)
	}
	return host, nil
}

// KeyLooksSecret reports whether an --env variable's name marks it as
// sensitive: it contains KEY, TOKEN, PASS or SECRET, in any case.
func KeyLooksSecret(key string) bool {
	upper := strings.ToUpper(key)
	for _, hint := range secretNameHints {
		if strings.Contains(upper, hint) {
			return true
		}
	}
	return false
}

// InlineSecretLine says where an inline secret will be sent, in the words a
// create prints: "DB_PASS: stored, sent to corp.example", or "sent anywhere".
// It is what shows a value's @ read as a host.
func InlineSecretLine(secret apimodel.SandboxSecretInput) string {
	if host, ok := secret.Host.Get(); ok && host != "" {
		return secret.Env + ": stored, sent to " + host
	}
	return secret.Env + ": stored, sent anywhere"
}
