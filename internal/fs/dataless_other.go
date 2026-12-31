//go:build !darwin

package fs

import (
	"fmt"
	"os"

	"gemini-gravity/internal/config"
)

const sfDataless uint32 = 0x40000000

func isStatFlagsDataless(flags uint32) bool {
	return (flags & sfDataless) != 0
}

func isDatalessCloudPlaceholder(_ os.FileInfo) bool {
	return false
}

func datalessPlaceholderError(resolved string) error {
	return fmt.Errorf("file %s is an unmaterialized cloud placeholder", config.TildePath(resolved))
}
