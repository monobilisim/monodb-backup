package backup

import (
	"os"
	"os/exec"

	"monodb-backup/clog"
	"monodb-backup/config"
)

var logger *clog.CustomLogger = &clog.Logger
var params *config.Params = &config.Parameters

// newSevenZipCmd returns a 7z command that writes its stdin to a new archive at path,
// with args as extra switches. It first deletes any archive an earlier run left at path:
// with rotation the same name comes back every week, and `7z a` adds to an archive that
// exists instead of replacing it, so each week's dump would pile onto the last.
func newSevenZipCmd(path string, args ...string) (*exec.Cmd, error) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	cmdArgs := append([]string{"a", "-t7z"}, args...)
	return exec.Command("7z", append(cmdArgs, "-si", path)...), nil
}
