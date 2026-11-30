package backup

import (
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

const oracleDefaultDirectory = "DATA_PUMP_DIR"

const (
	expdpExitOK         = 0
	expdpExitWithErrors = 5
)

// oracleUserID builds the expdp userid value: user/"password"@host:port/service.
// remote.host must carry the service name as "host/SERVICE_NAME". The password
// is double quoted so characters like @ and / do not break Oracle's parsing.
func oracleUserID(host, port, user, password string) (string, error) {
	h, service, ok := strings.Cut(host, "/")
	if !ok || h == "" || service == "" {
		return "", errors.New(`remote.host must be "host/SERVICE_NAME" for Oracle, e.g. 127.0.0.1/ORCL`)
	}
	if user == "" || password == "" {
		return "", errors.New("remote.user and remote.password are required for Oracle")
	}
	if strings.Contains(password, `"`) {
		return "", errors.New(`Oracle passwords containing a double quote (") are not supported`)
	}
	if port == "" {
		port = "1521"
	}
	return fmt.Sprintf(`%s/"%s"@%s:%s/%s`, user, password, h, port, service), nil
}

// expdpParfile returns the parameter file contents for exporting one schema, or
// the whole database when db is "FULL". Everything goes into the parfile so the
// password never appears on the command line.
func expdpParfile(userID, directory, dumpFile, logFile, db string) string {
	scope := "schemas=" + db
	if strings.EqualFold(db, "FULL") {
		scope = "full=y"
	}
	return strings.Join([]string{
		"userid=" + userID,
		"directory=" + directory,
		"dumpfile=" + dumpFile,
		"logfile=" + logFile,
		"reuse_dumpfiles=y",
		// Export every table as of the same moment so related tables stay consistent.
		"flashback_time=systimestamp",
		scope,
	}, "\r\n") + "\r\n"
}

// expdpResult is what we need from expdp's console output. It relies on English
// messages, so expdp must run with NLS_LANG=AMERICAN_AMERICA.<charset>.
type expdpResult struct {
	DumpFiles []string // full paths listed under "Dump file set for ... is:"
	Errors    []string // ORA-/UDE-/KUP-/LRM- lines
	Summary   string   // final `Job "..." successfully completed ...` line
}

func parseExpdpOutput(out string) expdpResult {
	var r expdpResult
	inDumpSet := false
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		trimmed := strings.TrimSpace(line)
		if inDumpSet {
			// Dump file paths are indented; the first unindented line ends the list.
			if trimmed != "" && line != trimmed {
				r.DumpFiles = append(r.DumpFiles, trimmed)
				continue
			}
			inDumpSet = false
		}
		switch {
		case strings.HasPrefix(trimmed, "Dump file set for"):
			inDumpSet = true
		case strings.HasPrefix(trimmed, "ORA-"), strings.HasPrefix(trimmed, "UDE-"),
			strings.HasPrefix(trimmed, "KUP-"), strings.HasPrefix(trimmed, "LRM-"):
			r.Errors = append(r.Errors, trimmed)
		case strings.HasPrefix(trimmed, `Job "`):
			r.Summary = trimmed
		}
	}
	return r
}

// sysTableSkipped matches expdp skipping the data of an internal SYS object, such as
// the audit trail or network ACLs. FULL exports by a user without SYS privileges
// always report a few of these together with ORA-01031 (insufficient privileges).
// They hold no application data, so they don't make a backup incomplete.
var sysTableSkipped = regexp.MustCompile(`^ORA-31693: Table data object "SYS"\."[^"]+" failed to load/unload`)

// splitExpdpErrors separates the expected SYS privilege errors (each an ORA-31693
// line on a SYS object directly followed by ORA-01031) from everything else.
// It returns how many SYS objects were skipped and the remaining error lines.
func splitExpdpErrors(errs []string) (skippedSys int, unexpected []string) {
	for i := 0; i < len(errs); i++ {
		if sysTableSkipped.MatchString(errs[i]) && i+1 < len(errs) && strings.HasPrefix(errs[i+1], "ORA-01031:") {
			skippedSys++
			i++ // the ORA-01031 cause line belongs to this error
			continue
		}
		unexpected = append(unexpected, errs[i])
	}
	return skippedSys, unexpected
}

func gzipFile(src, dst, innerName string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(dst)
		}
	}()

	zw := gzip.NewWriter(out)
	zw.Name = innerName
	if _, err = io.CopyBuffer(zw, in, make([]byte, 1<<20)); err != nil {
		return err
	}
	return zw.Close()
}
