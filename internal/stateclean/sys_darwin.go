package stateclean

import sysunix "golang.org/x/sys/unix"

// renameExcl renames from in fromFd to to in toFd, failing with EEXIST when to exists.
func renameExcl(fromFd int, from string, toFd int, to string) error {
	return sysunix.RenameatxNp(fromFd, from, toFd, to, sysunix.RENAME_EXCL)
}

// bootClock counts time asleep too, as the wall clock does.
const bootClock = sysunix.CLOCK_MONOTONIC
