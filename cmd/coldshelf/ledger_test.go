package main

import (
	"io"
	"testing"
	"time"
)

func TestParsePruneOptionsIsADryRunUnlessYes(t *testing.T) {
	for _, args := range [][]string{{"Drive"}, {"Drive", "--keep-last", "0"}, {"--keep-last", "2"}, {"Drive", "--keep-last", "2", "--keep-within", "-1"}} {
		if _, err := parsePruneOptions(args, io.Discard); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	options, err := parsePruneOptions([]string{"Drive", "--keep-last", "3", "--keep-within", "30"}, io.Discard)
	if err != nil || options.yes || options.options.NoBackup || options.options.KeepLast != 3 || options.options.KeepWithin != 30*24*time.Hour {
		t.Fatalf("options = %#v, %v", options, err)
	}
	options, err = parsePruneOptions([]string{"Drive", "--yes", "--no-backup", "--keep-last", "1"}, io.Discard)
	if err != nil || !options.yes || !options.options.NoBackup {
		t.Fatalf("options = %#v, %v", options, err)
	}
}
