package installer

import "os"

// Windows volume mount points and junctions are reparse points. The
// inventory rejects those before looking below any directory.
func mountID(*os.Root, string) (uint64, error) { return 0, nil }
