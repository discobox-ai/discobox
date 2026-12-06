//go:build !linux && !darwin

package cliinstall

import "errors"

func trustedPath(string, bool) error {
	return errors.New("managed shell installations require Linux or macOS")
}

func clearBootstraps(string) error { return nil }
