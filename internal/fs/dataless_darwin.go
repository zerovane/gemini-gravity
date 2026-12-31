package fs

import (
	"fmt"
	"os"
	"syscall"

	"gemini-gravity/internal/config"
)

// sfDataless is Darwin's SF_DATALESS flag (0x40000000) in st_flags indicating an
// unmaterialized iCloud Drive / FileProvider placeholder that blocks open/read until downloaded.
const sfDataless uint32 = 0x40000000

func isStatFlagsDataless(flags uint32) bool {
	return (flags & sfDataless) != 0
}

func isDatalessCloudPlaceholder(info os.FileInfo) bool {
	if info == nil || info.IsDir() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return false
	}
	return isStatFlagsDataless(st.Flags)
}

func datalessPlaceholderError(resolved string) error {
	return fmt.Errorf("file %s is an unmaterialized iCloud cloud placeholder (SF_DATALESS); download it locally first (e.g. via Finder or 'brctl download') to avoid blocking I/O timeouts", config.TildePath(resolved))
}
