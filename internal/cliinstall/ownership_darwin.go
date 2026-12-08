package cliinstall

// noAccessACL is false on macOS, as install.sh's posix_acl_fs is: neither
// reads macOS's own ACLs, and its users share the staff group rather than
// having private groups, so the private group allowance never applies there.
func noAccessACL(string) bool { return false }
