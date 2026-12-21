//go:build linux

package rexlive_test

import "github.com/discobox-ai/discobox/pkg/execcaller"

// testCaller is who a test's operations are made by.
var testCaller = execcaller.Caller{Kind: execcaller.KindUser, ID: "user_test"}
