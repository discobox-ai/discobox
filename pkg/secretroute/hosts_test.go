package secretroute

import (
	"reflect"
	"testing"
)

func TestRouteHosts(t *testing.T) {
	routes := []Route{
		{Hosts: []string{"*.github.com", "github.com"}},
		{Hosts: []string{"github.com"}, Paths: []string{"/x"}},
	}
	if got, want := RouteHosts(routes), []string{"*.github.com", "github.com"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("RouteHosts = %q, want %q", got, want)
	}
}
