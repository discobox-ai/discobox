package cli

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The value of each secret the tests make. A box gets a stand-in for it with
// other digits, so there are enough of them that the two are never the same.
// otherValue has two digits more than firstValue, so that the format the server
// reads from a secret's value shows which of the two the secret has.
const (
	firstValue   = "newvalue-582047193366"
	otherValue   = "newvalue-48291573026481"
	noSecret     = "nosuchsecret"
	noMatchError = "no secret ID matches short ID \"nosuchsecret\""
)

// secretFields are the fields of a secret these tests check.
type secretFields struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Routes []struct {
		Hosts []string `json:"hosts"`
	} `json:"routes"`
}

func TestSecret(t *testing.T) {
	t.Parallel()
	// This one does not call t.Parallel, so it ends before the others here
	// start. While its binding is there, `secret bound` lists it for every box
	// of the project, and the others check what is printed for a box with none.
	t.Run("Binding a secret to the project gives it to every box until it is unbound", func(t *testing.T) {
		first, second := newNamedBox(t, "first"), newNamedBox(t, "second")
		createSecret(t, "sec", "--max-binding-ttl", "3d")
		name, variable := secretName(t, "sec"), secretVar(t, "sec")+"_PW"
		want := fmt.Sprintf("%s is now %s in every discobox of the project, sent to *; it lasts 3 days", name, variable)
		if got := run(t, "secret", "bind", name, "--project-wide", "--as", variable); !strings.HasPrefix(got, want) {
			t.Fatalf("stdout = %q, want it to start %q", got, want)
		}
		for _, args := range [][]string{{"secret", "bound"}, {"secret", "bound", first}, {"secret", "bound", second}} {
			table := run(t, args...)
			if got := cell(t, table, variable, "SECRET"); got != name {
				t.Fatalf("SECRET of %s = %q, want %q", variable, got, name)
			}
			if got, want := cell(t, table, variable, "FROM"), "project"; got != want {
				t.Fatalf("FROM of %s = %q, want %q", variable, got, want)
			}
		}
		want = fmt.Sprintf("%s (%s) taken back from every discobox of the project.\n", name, variable)
		if got := run(t, "secret", "unbind", name, "--project-wide"); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		for _, id := range []string{first, second} {
			if got := run(t, "secret", "bound", id); strings.Contains(got, variable) {
				t.Fatalf("stdout for %s after the unbind = %q, want no %s", id, got, variable)
			}
		}
	})

	t.Run("Creating a secret shows it, and nothing that shows it shows its value", func(t *testing.T) {
		t.Parallel()
		name := secretName(t, "sec")
		created := try(t, "secret", "create", "--name", name, "--token", firstValue, "--route", "api.example.com")
		if created.code != 0 {
			t.Fatalf("exit code = %d, want 0", created.code)
		}
		id := cell(t, created.stdout, "ID", "VALUE")
		if !strings.HasPrefix(id, "sec_") {
			t.Fatalf("ID = %q, want one that starts sec_", id)
		}
		want := map[string]string{"NAME": name, "TYPE": "token", "SENT TO": "api.example.com", "MAX BINDING TTL": "1h"}
		checkFields(t, created.stdout, want)

		got := try(t, "secret", "get", name)
		checkFields(t, got.stdout, want)
		if gotID := cell(t, got.stdout, "ID", "VALUE"); gotID != id {
			t.Fatalf("ID = %q, want %q", gotID, id)
		}
		gotJSON := try(t, "secret", "get", name, "-o", "json")
		var one secretFields
		if err := json.Unmarshal([]byte(gotJSON.stdout), &one); err != nil {
			t.Fatalf("stdout = %q, want JSON: %v", gotJSON.stdout, err)
		}
		checkSecret(t, one, id, name)

		table := try(t, "secret", "ls")
		if got := cell(t, table.stdout, id, "NAME"); got != name {
			t.Fatalf("NAME of %s = %q, want %q", id, got, name)
		}
		// The other tests' secrets are listed too.
		ids := try(t, "secret", "ls", "-q")
		if !regexp.MustCompile(`^(sec_\w+\n)+$`).MatchString(ids.stdout) || !slices.Contains(strings.Fields(ids.stdout), id) {
			t.Fatalf("stdout = %q, want secret IDs alone, with %s among them", ids.stdout, id)
		}
		tableJSON := try(t, "secret", "ls", "-o", "json")
		listed := decodeSecrets(t, tableJSON.stdout)
		index := slices.IndexFunc(listed, func(s secretFields) bool { return s.ID == id })
		if index < 0 {
			t.Fatalf("secrets = %+v, want %s among them", listed, id)
		}
		checkSecret(t, listed[index], id, name)

		for _, res := range []result{created, got, gotJSON, table, ids, tableJSON} {
			if res.code != 0 {
				t.Fatalf("exit code = %d with stdout %q, want 0", res.code, res.stdout)
			}
			checkNoValue(t, res, firstValue)
		}
	})

	t.Run("Creating a secret with a name that is taken is refused", func(t *testing.T) {
		t.Parallel()
		id := createSecret(t, "sec")
		name := secretName(t, "sec")
		checkRefused(t, try(t, "secret", "create", "--name", name, "--token", "other", "--route", "*"),
			fmt.Sprintf("request failed: 409 Conflict: this project already has a secret named %q; pick another name, or update the one it has\n", name))
		if got := ownSecrets(t); len(got) != 1 || got[0].ID != id {
			t.Fatalf("the test's secrets = %+v, want only %s", got, id)
		}
	})

	t.Run("Creating a secret without what it needs says what is missing and makes none", func(t *testing.T) {
		t.Parallel()
		name := secretName(t, "sec")
		checkRefused(t, try(t, "secret", "create", "--name", name, "--token", "abc"),
			"say where the secret may be sent with --route ROUTE, repeated for more, or --route '*' for anywhere; see --help for a route's form\n")
		checkRefused(t, try(t, "secret", "create", "--token", "abc"), "secret name is required\n")
		checkRefused(t, try(t, "secret", "create", "--name", name, "--type", "nope", "--token", "abc"),
			"secret type must be token, oauth, or ssh-key\n")
		checkRefused(t, try(t, "secret", "create", "--name", name, "--route", "*"),
			"request failed: 400 Bad Request: a token secret needs a value: give the token, or use a refresh command that prints it\n")
		if got := ownSecrets(t); len(got) != 0 {
			t.Fatalf("the test's secrets = %+v, want none", got)
		}
	})

	t.Run("Updating a secret's routes changes where it is sent, and clearing them sends it nowhere", func(t *testing.T) {
		t.Parallel()
		createSecret(t, "sec")
		name := secretName(t, "sec")
		want := map[string]string{"SENT TO": "GET api.github.com/repos/**; example.org"}
		checkFields(t, run(t, "secret", "update", name, "--route", "GET api.github.com/repos/**", "--route", "example.org"), want)
		checkFields(t, run(t, "secret", "get", name), want)
		want = map[string]string{"SENT TO": "nowhere"}
		checkFields(t, run(t, "secret", "update", name, "--clear-route"), want)
		checkFields(t, run(t, "secret", "get", name), want)
	})

	t.Run("Updating a secret's name keeps its ID, and the old name no longer finds it", func(t *testing.T) {
		t.Parallel()
		id := createSecret(t, "sec")
		want := map[string]string{"ID": id, "NAME": secretName(t, "renamed")}
		checkFields(t, run(t, "secret", "update", secretName(t, "sec"), "--name", secretName(t, "renamed")), want)
		checkFields(t, run(t, "secret", "get", secretName(t, "renamed")), want)
		checkRefused(t, try(t, "secret", "get", secretName(t, "sec")), "request failed: 404 Not Found: secret not found\n")
	})

	t.Run("Updating a secret's value and longest binding stores them and does not print the value", func(t *testing.T) {
		t.Parallel()
		name := secretName(t, "sec")
		created := run(t, "secret", "create", "--name", name, "--token", firstValue, "--route", "api.example.com")
		checkFields(t, created, map[string]string{
			"SENT TO": "api.example.com", "MAX BINDING TTL": "1h", "FORMAT": "newvalue-{digits:12} (read from the value)",
		})
		want := map[string]string{
			"SENT TO": "*", "MAX BINDING TTL": "72h", "FORMAT": "newvalue-{digits:14} (read from the value)",
		}
		updated := try(t, "secret", "update", name, "--token", otherValue, "--max-binding-ttl", "3d", "--route", "*")
		got := try(t, "secret", "get", name)
		for _, res := range []result{updated, got} {
			if res.code != 0 {
				t.Fatalf("exit code = %d, want 0", res.code)
			}
			checkFields(t, res.stdout, want)
			checkNoValue(t, res, otherValue)
		}
	})

	t.Run("Updating a secret with a wrong lifetime or route is refused and changes nothing", func(t *testing.T) {
		t.Parallel()
		createSecret(t, "sec")
		name := secretName(t, "sec")
		before := run(t, "secret", "get", name, "-o", "json")
		checkRefused(t, try(t, "secret", "update", name, "--max-binding-ttl", "nonsense"),
			"invalid argument \"nonsense\" for \"--max-binding-ttl\" flag: \"nonsense\" is not a lifetime: try 1h, 90m, 3d, 2w, 1mo, or forever\n")
		checkRefusedStart(t, try(t, "secret", "update", name, "--route", "bad route here extra words"),
			"--route: route \"bad route here extra words\": \"route\" is not part of a route")
		if got := run(t, "secret", "get", name, "-o", "json"); got != before {
			t.Fatalf("the secret = %q, want it to stay %q", got, before)
		}
	})

	t.Run("Getting or updating a secret that does not exist, or getting none, is refused", func(t *testing.T) {
		t.Parallel()
		checkRefused(t, try(t, "secret", "get", noSecret), noMatchError+"\n")
		checkRefused(t, try(t, "secret", "update", noSecret, "--token", "x"), noMatchError+"\n")
		checkRefused(t, try(t, "secret", "get"), "accepts 1 arg(s), received 0\n")
	})

	t.Run("Binding a secret to a box puts a stand-in for its value in the box's environment", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		createSecret(t, "sec", "--max-binding-ttl", "3d")
		name, variable := secretName(t, "sec"), secretVar(t, "sec")
		checkBound(t, id)

		want := fmt.Sprintf("%s is now %s in %s, sent to *; it lasts 3 days", name, variable, id)
		first, rest, _ := strings.Cut(run(t, "secret", "bind", name, id), "\n")
		if !strings.HasPrefix(first, want) {
			t.Fatalf("first line = %q, want it to start %q", first, want)
		}
		if want := "A shell already running in " + id + " takes it up with: eval \"$(discobox-access env)\"\n"; rest != want {
			t.Fatalf("second line = %q, want %q", rest, want)
		}
		checkBound(t, id, variable)
		table := run(t, "secret", "bound", id)
		if got := cell(t, table, variable, "SECRET"); got != name {
			t.Fatalf("SECRET of %s = %q, want %q", variable, got, name)
		}
		if got, want := cell(t, table, variable, "SENT TO"), "*"; got != want {
			t.Fatalf("SENT TO of %s = %q, want %q", variable, got, want)
		}

		// The variable reaches the box a moment after the command returns.
		p := me(t)
		wait(t, id, variable+" is set", func() (string, error) {
			out, err := p.Output("exec", id, "--", "sh", "-c", `[ -z "$`+variable+`" ] || echo "`+variable+` is set"`)
			return strings.TrimSpace(out), err
		})
		env := run(t, "exec", id, "--", "env")
		if standIn := regexp.MustCompile(`(?m)^` + variable + `=newvalue-[0-9]{12}$`); !standIn.MatchString(env) {
			t.Fatalf("the box's environment = %q, want a line that matches %s", env, standIn)
		}
		if strings.Contains(env, firstValue) {
			t.Fatalf("the box's environment = %q, want it without the value %q", env, firstValue)
		}
	})

	t.Run("Binding a secret to a box twice needs another variable, and each is unbound by itself", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		createSecret(t, "sec")
		name, variable := secretName(t, "sec"), secretVar(t, "sec")
		run(t, "secret", "bind", name, id)
		checkRefused(t, try(t, "secret", "bind", name, id),
			"request failed: 409 Conflict: that target already has a plain binding for this variable, or already delegates this secret; change or remove that one\n")
		want := fmt.Sprintf("%s is now MY_TOKEN in %s, sent to *; it lasts 30 minutes", name, id)
		if got := run(t, "secret", "bind", name, id, "--as", "MY_TOKEN", "--for", "30m"); !strings.HasPrefix(got, want) {
			t.Fatalf("stdout = %q, want it to start %q", got, want)
		}
		checkBound(t, id, variable, "MY_TOKEN")

		if got, want := run(t, "secret", "unbind", name, id, "--as", "MY_TOKEN"), fmt.Sprintf("%s (MY_TOKEN) taken back from %s.\n", name, id); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		checkBound(t, id, variable)
		if got, want := run(t, "secret", "unbind", name, id), fmt.Sprintf("%s (%s) taken back from %s.\n", name, variable, id); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		checkBound(t, id)
		checkRefused(t, try(t, "secret", "unbind", name, id), fmt.Sprintf("%s is not bound to %s\n", name, id))
	})

	t.Run("Binding a secret for longer than it allows, raw, or to a wrong target is refused", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		createSecret(t, "sec", "--max-binding-ttl", "3d")
		name := secretName(t, "sec")
		checkRefusedStart(t, try(t, "secret", "bind", name, id, "--as", "LONG", "--for", "100d"),
			fmt.Sprintf("request failed: 400 Bad Request: a binding of secret %s may live at most 72h0m0s, and 2400h0m0s was asked for", name))
		checkRefused(t, try(t, "secret", "bind", name, id, "--raw", "env", "--as", "RAWV"),
			fmt.Sprintf("request failed: 403 Forbidden: secret %s does not allow its value to be handed over raw; a person allows it on the secret first\n", name))
		checkRefused(t, try(t, "secret", "bind", name, noShortID), noShortIDError)
		checkRefused(t, try(t, "secret", "bind", noSecret, id), "request failed: 404 Not Found: secret nosuchsecret not found\n")
		checkRefused(t, try(t, "secret", "bind", name), "say what to bind it to: a discobox, --harness HARNESS, or --project-wide\n")
		checkRefused(t, try(t, "secret", "bind", name, id, "--project-wide"), "name one of a discobox, --harness or --project-wide\n")
		checkBound(t, id)
	})

	t.Run("Removing a secret takes it from the box it is bound to", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		secret := createSecret(t, "sec")
		run(t, "secret", "bind", secretName(t, "sec"), id)
		checkBound(t, id, secretVar(t, "sec"))
		if got, want := run(t, "secret", "rm", secretName(t, "sec")), secret+" deleted\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		checkBound(t, id)
	})

	t.Run("Removing several secrets removes the ones that exist and fails for the one that does not", func(t *testing.T) {
		t.Parallel()
		a, b := createSecret(t, "a"), createSecret(t, "b")
		res := try(t, "secret", "rm", secretName(t, "a"), noSecret, secretName(t, "b"), "-o", "json")
		if res.code != 1 {
			t.Fatalf("exit code = %d, want 1", res.code)
		}
		if res.stderr != removeNoSecretError {
			t.Fatalf("stderr = %q, want %q", res.stderr, removeNoSecretError)
		}
		type removed struct {
			Argument string `json:"argument"`
			ID       string `json:"id"`
			Result   string `json:"result"`
			Error    string `json:"error"`
		}
		var got struct {
			Results []removed `json:"results"`
		}
		parseJSON(t, res.stdout, &got)
		want := []removed{
			{Argument: secretName(t, "a"), ID: a, Result: "deleted"},
			{Argument: noSecret, Error: noMatchError},
			{Argument: secretName(t, "b"), ID: b, Result: "deleted"},
		}
		if !slices.Equal(got.Results, want) {
			t.Fatalf("results = %+v, want %+v", got.Results, want)
		}
		if got := ownSecrets(t); len(got) != 0 {
			t.Fatalf("the test's secrets = %+v, want none", got)
		}
	})

	t.Run("Removing a secret that does not exist, or none, is refused", func(t *testing.T) {
		t.Parallel()
		checkRefused(t, try(t, "secret", "rm", noSecret), removeNoSecretError)
		checkRefused(t, try(t, "secret", "rm"), "requires at least 1 arg(s), only received 0\n")
	})
}

const removeNoSecretError = "failed to delete secret \"nosuchsecret\": " + noMatchError + "\nfailed to delete 1 secret\n"

// secretName is a name for a secret that no other test uses. The cleanup finds
// the test's secrets by it.
func secretName(t *testing.T, name string) string {
	t.Helper()
	return me(t).name + "-" + name
}

// secretVar is the variable the secret called secretName(t, name) is bound as.
func secretVar(t *testing.T, name string) string {
	t.Helper()
	return strings.ToUpper(strings.ReplaceAll(secretName(t, name), "-", "_"))
}

// createSecret makes a secret called secretName(t, name) that may be sent
// anywhere, and returns its ID.
func createSecret(t *testing.T, name string, args ...string) string {
	t.Helper()
	out := run(t, append([]string{"secret", "create", "--name", secretName(t, name), "--token", firstValue, "--route", "*"}, args...)...)
	return cell(t, out, "ID", "VALUE")
}

// checkFields checks these fields of a secret in table, which one of the
// `discobox secret` commands printed.
func checkFields(t *testing.T, table string, want map[string]string) {
	t.Helper()
	for field, value := range want {
		if got := cell(t, table, field, "VALUE"); got != value {
			t.Fatalf("%s = %q, want %q", field, got, value)
		}
	}
}

// checkSecret checks the JSON of a token secret for api.example.com.
func checkSecret(t *testing.T, got secretFields, id, name string) {
	t.Helper()
	if got.ID != id || got.Name != name || got.Type != "token" {
		t.Fatalf("secret = %+v, want ID %q, name %q, and type token", got, id, name)
	}
	if len(got.Routes) != 1 || !slices.Equal(got.Routes[0].Hosts, []string{"api.example.com"}) {
		t.Fatalf("routes = %+v, want one to api.example.com", got.Routes)
	}
}

func checkNoValue(t *testing.T, res result, value string) {
	t.Helper()
	if strings.Contains(res.stdout+res.stderr, value) {
		t.Fatalf("stdout = %q, stderr = %q, want neither to have the value %q", res.stdout, res.stderr, value)
	}
}

// decodeSecrets reads what `discobox secret ls -o json` printed.
func decodeSecrets(t *testing.T, out string) []secretFields {
	t.Helper()
	var listed struct{ Secrets []secretFields }
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("stdout = %q, want JSON: %v", out, err)
	}
	return listed.Secrets
}

// ownSecrets are the secrets of this test alone.
func ownSecrets(t *testing.T) []secretFields {
	t.Helper()
	return slices.DeleteFunc(decodeSecrets(t, run(t, "secret", "ls", "-o", "json")), func(s secretFields) bool {
		return !strings.HasPrefix(s.Name, secretName(t, ""))
	})
}

// checkBound checks that the test's secret "sec" is bound to the box as each
// of these variables and no other. A server that is not the test's alone can
// have bindings on the project or the harness, which are listed for the box too,
// and are left out here.
func checkBound(t *testing.T, id string, variables ...string) {
	t.Helper()
	if len(variables) == 0 {
		got, want := run(t, "secret", "bound", id), "Nothing is bound to "+id+".\n"
		others := strings.HasPrefix(got, "VARIABLE ") && !strings.Contains(got, secretName(t, "sec"))
		if got != want && !others {
			t.Fatalf("stdout = %q, want %q, or a table without the test's secret", got, want)
		}
		return
	}
	out := run(t, "secret", "bound", id, "-o", "json")
	var listed struct {
		BoundSecrets []struct{ EnvVar, SecretName string }
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("stdout = %q, want JSON: %v", out, err)
	}
	var got []string
	for _, bound := range listed.BoundSecrets {
		if bound.SecretName == secretName(t, "sec") {
			got = append(got, bound.EnvVar)
		}
	}
	slices.Sort(got)
	slices.Sort(variables)
	if !slices.Equal(got, variables) {
		t.Fatalf("variables = %q, want %q", got, variables)
	}
}
