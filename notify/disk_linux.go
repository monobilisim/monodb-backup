package notify

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// diskUsage gives the size of the file system holding path, the bytes used and the bytes
// free for unprivileged users, as df reports them.
func diskUsage(path string) (size, used, avail uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Blocks * bsize, (st.Blocks - st.Bfree) * bsize, st.Bavail * bsize, nil
}

// shareLocation gives the network share path is on as people know it, such as
// \\server\share\folder for a CIFS mount, or "" when path is on a local disk.
func shareLocation(path string) string {
	data, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return ""
	}
	return shareFromMounts(path, string(data))
}

func shareFromMounts(path, mounts string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	path = filepath.Clean(path)
	var target, source, fsType string
	for _, line := range strings.Split(mounts, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		mnt := unescapeMount(fields[1])
		if len(mnt) > len(target) && (mnt == "/" || path == mnt || strings.HasPrefix(path, mnt+"/")) {
			target, source, fsType = mnt, unescapeMount(fields[0]), fields[2]
		}
	}
	rest := strings.TrimPrefix(path, strings.TrimSuffix(target, "/"))
	switch fsType {
	case "cifs", "smb3", "smbfs":
		return strings.ReplaceAll(source+rest, "/", `\`)
	case "nfs", "nfs4":
		return source + rest
	}
	return ""
}

// unescapeMount decodes the octal escapes, such as \040 for a space, of /proc/self/mounts.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
