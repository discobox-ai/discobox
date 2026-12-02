package sandboxservices

import "testing"

func TestDesktopURLCarriesTheTokenEscaped(t *testing.T) {
	for _, test := range []struct {
		host, token, want string
	}{
		{"localhost", "a/b+c", "http://localhost:6901/?token=a%2Fb%2Bc"},
		{"fd00::5", "t", "http://[fd00::5]:6901/?token=t"},
		{"[::1]", "t", "http://[::1]:6901/?token=t"},
		{"localhost", "a&b \x1b]8;;\x07", "http://localhost:6901/?token=a%26b+%1B%5D8%3B%3B%07"},
		// A desktop that reported no token, as an older agent's does.
		{"localhost", "", "http://localhost:6901/"},
	} {
		if got := DesktopURL("http", test.host, 6901, test.token); got != test.want {
			t.Errorf("DesktopURL(%q, %q) = %q, want %q", test.host, test.token, got, test.want)
		}
	}
}
