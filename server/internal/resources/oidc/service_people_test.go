package oidc

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

type fakeServers struct {
	older []string
	err   error
}

func (f fakeServers) MembersBelow(context.Context, int) ([]string, error) { return f.older, f.err }

// A people issuer is added only to a server that holds people to their roles
// and shares its database with no server that does not.
func TestAPeopleIssuerIsRefusedWhereItCannotBeHeldToTheRules(t *testing.T) {
	status := func(err error) int {
		var s interface{ StatusCode() int }
		if errors.As(err, &s) {
			return s.StatusCode()
		}
		return 0
	}
	for _, tc := range []struct {
		name    string
		service Service
		want    int
	}{
		{"authRequired off", Service{IrohEndpoint: true, Servers: fakeServers{}}, http.StatusBadRequest},
		{"no iroh endpoint", Service{AuthRequired: true, Servers: fakeServers{}}, http.StatusBadRequest},
		{"an older server shares the database", Service{AuthRequired: true, IrohEndpoint: true, Servers: fakeServers{older: []string{"srv-old"}}}, http.StatusConflict},
		{"every server is current", Service{AuthRequired: true, IrohEndpoint: true, Servers: fakeServers{}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.service.allowPeople(t.Context())
			if got := status(err); got != tc.want || (tc.want == 0 && err != nil) {
				t.Fatalf("allowPeople = %v (status %d), want status %d", err, got, tc.want)
			}
		})
	}
	failing := Service{AuthRequired: true, IrohEndpoint: true, Servers: fakeServers{err: errors.New("no servers table")}}
	if err := failing.allowPeople(t.Context()); err == nil {
		t.Fatal("a server list that could not be read allowed a people issuer")
	}
}
