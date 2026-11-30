//go:build windows

package backup

import (
	"errors"
	"fmt"
	"monodb-backup/notify"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func getOracleList() []string {
	logger.Info("No Oracle schemas configured; exporting the whole database (FULL).")
	return []string{"FULL"}
}

func dumpOracleDB(dbName, dst string) (string, string, error) {
	encrypted := params.ArchivePass != ""
	logger.Info("Oracle backup started. DB/Schema: " + dbName + " - Encrypted: " + strconv.FormatBool(encrypted))

	if !params.Remote.IsRemote {
		err := errors.New("remote must be enabled and filled in for Oracle backups (credentials and host/SERVICE_NAME)")
		logger.Error(err.Error())
		return "", "", err
	}
	userID, err := oracleUserID(params.Remote.Host, params.Remote.Port, params.Remote.User, params.Remote.Password)
	if err != nil {
		logger.Error("Invalid Oracle connection settings: " + err.Error())
		return "", "", err
	}

	name := dumpName(dbName, params.Rotation, "") + ".dmp"
	archiveName := name + ".gz"
	if encrypted {
		archiveName = name + ".7z"
	}
	archivePath := filepath.Join(dst, filepath.FromSlash(archiveName))
	if err := os.MkdirAll(filepath.Dir(archivePath), 0770); err != nil {
		logger.Error("Couldn't create parent directories at backup destination " + dst + ". Name: " + name + " - Error: " + err.Error())
		return "", "", err
	}

	directory := params.Oracle.Directory
	if directory == "" {
		directory = oracleDefaultDirectory
	}

	base := "MONODB_" + strings.ToUpper(sanitizeOracleDumpName(dbName))
	dumpFile, logFile := base+".DMP", base+".LOG"

	parfile, err := os.CreateTemp("", "monodb-expdp-*.par")
	if err != nil {
		logger.Error("Couldn't create expdp parameter file: " + err.Error())
		return "", "", err
	}
	defer os.Remove(parfile.Name())
	_, err = parfile.WriteString(expdpParfile(userID, directory, dumpFile, logFile, dbName))
	if cerr := parfile.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		logger.Error("Couldn't write expdp parameter file: " + err.Error())
		return "", "", err
	}

	cmd := exec.Command("expdp", "parfile="+parfile.Name())
	cmd.Env = append(os.Environ(), "NLS_LANG=AMERICAN_AMERICA.AL32UTF8")
	start := time.Now()
	output, runErr := cmd.CombinedOutput()
	res := parseExpdpOutput(string(output))

	exitCode := expdpExitOK
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			logger.Error("Couldn't run expdp (is the Oracle home's bin folder on PATH?): " + runErr.Error())
			return "", "", runErr
		}
		exitCode = exitErr.ExitCode()
	}

	if exitCode != expdpExitOK && exitCode != expdpExitWithErrors {
		reason := "see output"
		if len(res.Errors) > 0 {
			reason = res.Errors[len(res.Errors)-1]
		}
		err := fmt.Errorf("expdp failed (exit %d): %s", exitCode, reason)
		logger.Error("Couldn't back up Oracle database: " + dbName + " - " + err.Error() +
			" - Log: " + logFile + " in directory " + directory + "\nOutput:\n" + lastLines(string(output), 30))
		return "", "", err
	}
	if len(res.DumpFiles) == 0 {
		err := fmt.Errorf("expdp exited with %d but reported no dump file", exitCode)
		logger.Error("Couldn't back up Oracle database: " + dbName + " - " + err.Error() + "\nOutput:\n" + lastLines(string(output), 30))
		return "", "", err
	}
	rawDump := res.DumpFiles[0]
	if exitCode == expdpExitWithErrors {
		skippedSys, unexpected := splitExpdpErrors(res.Errors)
		if skippedSys > 0 {
			logger.Info("expdp skipped " + strconv.Itoa(skippedSys) + " internal SYS objects that need SYS privileges " +
				"(ORA-31693/ORA-01031). This is expected for FULL exports and doesn't affect application data.")
		}
		if len(res.Errors) == 0 {
			unexpected = []string{"expdp exited with 5 (completed with errors) but printed no ORA- errors; check " +
				logFile + " in directory " + directory}
		}
		if len(unexpected) > 0 {
			logger.Error("Oracle export of " + dbName + " completed with errors; some objects are missing from the dump:\n" +
				strings.Join(firstN(unexpected, 20), "\n"))
			notify.FailedDBList = append(notify.FailedDBList, dbName+" - Export completed with errors, the backup is kept but may be incomplete: "+
				strings.Join(firstN(unexpected, 5), " | "))
			FailedDBNames = append(FailedDBNames, dbName)
		}
	}
	logger.Info("Oracle export of " + dbName + " finished in " + time.Since(start).Round(time.Second).String() + ": " + res.Summary)

	compressStart := time.Now()
	if encrypted {
		err = sevenZipFile(rawDump, archivePath, filepath.Base(filepath.FromSlash(name)))
	} else {
		err = gzipFile(rawDump, archivePath, filepath.Base(filepath.FromSlash(name)))
	}
	if err != nil {
		logger.Error("Couldn't compress Oracle backup " + rawDump + " - Error: " + err.Error())
		return "", "", err
	}
	logger.Info("Compressed Oracle backup to " + archivePath + " in " + time.Since(compressStart).Round(time.Second).String())

	if err := os.Remove(rawDump); err != nil {
		logger.Error("Couldn't delete raw Oracle dump " + rawDump + " - Error: " + err.Error())
	}
	os.Remove(filepath.Join(filepath.Dir(rawDump), logFile))
	return archivePath, archiveName, nil
}

func sevenZipFile(src, dst, innerName string) error {
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	cmd := exec.Command("7z", "a", "-t7z", "-ms=on", "-mhe=on", "-p"+params.ArchivePass, "-si"+innerName, dst)
	cmd.Stdin = in
	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(dst)
		return fmt.Errorf("%w: %s", err, lastLines(string(out), 5))
	}
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\r\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func sanitizeOracleDumpName(name string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' {
			return r
		}
		return '_'
	}, name)
}
