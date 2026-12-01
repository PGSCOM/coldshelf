package main

import (
	"flag"
	"fmt"

	"github.com/CAOShurong/coldshelf/internal/throttle"
	"github.com/CAOShurong/coldshelf/internal/verify"
)

// rateFlag registers --max-rate, parsed with throttle.ParseRate; 0 is
// unlimited.
func rateFlag(flags *flag.FlagSet, usage string) *int64 {
	value := new(int64)
	flags.Func("max-rate", usage+"; default unlimited", func(text string) error {
		rate, err := throttle.ParseRate(text)
		*value = rate
		return err
	})
	return value
}

// verifyProgressLine reports a run's progress, counting files and bytes
// committed before a resume, against the reference totals when known.
func verifyProgressLine(p verify.Progress) string {
	files, bytes := p.PriorFiles+p.Files, p.PriorBytes+p.Bytes
	if p.TotalFiles == 0 {
		return fmt.Sprintf("Checked %d files · read %s", files, humanBytes(bytes))
	}
	return fmt.Sprintf("Checked %d of %d files · read %s of %s", files, p.TotalFiles, humanBytes(bytes), humanBytes(p.TotalBytes))
}
