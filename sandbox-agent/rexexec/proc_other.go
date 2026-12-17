//go:build !linux

package rexexec

import "syscall"

// rex runs only on Linux.

func parentPID(int) int { return 0 }

func processUser(int) (uid, gid uint32, groups []uint32, err error) { return 0, 0, nil, errNotLinux }

// SignalUnit has no units to signal off Linux.
func SignalUnit(string, syscall.Signal) {}

func (r *Runtime) killTree(int) {}

func (r *Runtime) killStrays(int) {}

func groupInUnit(func(int, string) bool, int, string) bool { return false }
