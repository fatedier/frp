//go:build unix

package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// On rootful Linux Docker hosts, the container runs as root. Prefer explicit
// BENCH_UID/BENCH_GID (needed when writing into root-owned sticky directories
// like /tmp), and otherwise match the output directory's ownership.
func matchDirOwner(path string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	rawUID, uidOK := os.LookupEnv("BENCH_UID")
	rawGID, gidOK := os.LookupEnv("BENCH_GID")
	if uidOK || gidOK {
		if !uidOK || !gidOK {
			return fmt.Errorf("BENCH_UID and BENCH_GID must both be set")
		}
		uid, err := strconv.Atoi(rawUID)
		if err != nil || uid < 0 {
			return fmt.Errorf("invalid BENCH_UID %q", rawUID)
		}
		gid, err := strconv.Atoi(rawGID)
		if err != nil || gid < 0 {
			return fmt.Errorf("invalid BENCH_GID %q", rawGID)
		}
		if uid == 0 && gid == 0 {
			return nil
		}
		return os.Chown(path, uid, gid)
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (stat.Uid == 0 && stat.Gid == 0) {
		return nil
	}
	return os.Chown(path, int(stat.Uid), int(stat.Gid))
}
