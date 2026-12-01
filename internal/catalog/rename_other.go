//go:build !linux && !darwin && !windows

package catalog

import "errors"

func renameNoReplaceOS(string, string) error { return errors.ErrUnsupported }
