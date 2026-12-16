package separateaccount

import (
	"errors"
	"strings"
	"testing"
)

const (
	userSID  = "S-1-5-21-1-2-3-1001"
	adminSID = "S-1-5-21-1-2-3-1010"
)

func TestCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		id     identity
		refuse bool
	}{
		{
			name: "a process that is not elevated",
			id:   identity{processSID: adminSID, sessionName: `HOST\user`, sessionSID: userSID},
		},
		{
			name: "classic UAC elevation keeps the signed-in account",
			id:   identity{elevated: true, processSID: userSID, sessionName: `HOST\user`, sessionSID: userSID},
		},
		{
			name: "a SID compares whatever its case",
			id:   identity{elevated: true, processSID: strings.ToLower(userSID), sessionName: `HOST\user`, sessionSID: userSID},
		},
		{
			name: "a session with no signed-in user has nothing to compare with",
			id:   identity{elevated: true, processSID: adminSID, processName: `HOST\admin_user`},
		},
		{
			name: "a process whose own account could not be read",
			id:   identity{elevated: true, sessionName: `HOST\user`, sessionSID: userSID},
		},
		{
			name: "Administrator protection elevates as another account",
			id: identity{
				elevated: true, processSID: adminSID, processName: `HOST\admin_user`,
				sessionName: `HOST\user`, sessionSID: userSID,
			},
			refuse: true,
		},
		{
			name: "the SIDs decide over the names",
			id: identity{
				elevated: true, processSID: adminSID, processName: `HOST\user`,
				sessionName: `HOST\user`, sessionSID: userSID,
			},
			refuse: true,
		},
		{
			name: "a session user with no SID found is compared by name",
			id: identity{
				elevated: true, processSID: adminSID, processName: `CORP\admin_user`,
				sessionName: `CORP\user`,
			},
			refuse: true,
		},
		{
			name: "a name compares whatever its case",
			id:   identity{elevated: true, processSID: userSID, processName: `CORP\User`, sessionName: `corp\user`},
		},
		{
			name: "no SID for the session user and no name for the process",
			id:   identity{elevated: true, processSID: adminSID, sessionName: `CORP\user`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := check(tc.id)
			if !tc.refuse {
				if err != nil {
					t.Fatalf("check() = %v, want nil", err)
				}
				return
			}
			var refusal *Error
			if !errors.As(err, &refusal) {
				t.Fatalf("check() = %v, want *Error", err)
			}
			if refusal.Process != tc.id.processName || refusal.Session != tc.id.sessionName {
				t.Fatalf("refusal names %q and %q, want %q and %q", refusal.Process, refusal.Session, tc.id.processName, tc.id.sessionName)
			}
			for _, want := range []string{tc.id.processName, tc.id.sessionName, "not elevated", AllowEnv + "=1"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not say %q", err, want)
				}
			}
		})
	}
}

func TestAllowed(t *testing.T) {
	for value, want := range map[string]bool{
		"":      false,
		"0":     false,
		"false": false,
		"no":    false,
		"1":     true,
		"true":  true,
		" TRUE": true,
	} {
		if got := allowed(value); got != want {
			t.Errorf("allowed(%q) = %v, want %v", value, got, want)
		}
	}
}

// TestCheckAllowsThisProcess is the check on the machine running the tests:
// no test runner signs in as one account and runs elevated as another.
func TestCheckAllowsThisProcess(t *testing.T) {
	t.Setenv(AllowEnv, "")
	if err := Check(); err != nil {
		t.Fatalf("Check() = %v", err)
	}
}

func TestCheckHonoursTheOverride(t *testing.T) {
	t.Setenv(AllowEnv, "1")
	if err := Check(); err != nil {
		t.Fatalf("Check() = %v with %s=1", err, AllowEnv)
	}
}
