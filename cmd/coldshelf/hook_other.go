//go:build !unix

package main

import "os/exec"

// killProcessGroup is a no-op here: on timeout only the hook itself is killed.
func killProcessGroup(*exec.Cmd) {}
