package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/go-sql-driver/mysql"

	"monodb-backup/notify"
)

const defaultBinlogWorkDir = "/var/lib/monodb-backup"

// binlogFile is one binary log as SHOW BINARY LOGS lists it.
type binlogFile struct {
	Name string
	Size int64
}

// BackupBinlogs archives the MariaDB binary logs written since the last run. With a dump
// taken with mysql.binlogPosition they allow recovery to any point after that dump.
// It only reports failures, since it is meant to run every few minutes.
func BackupBinlogs() error {
	err := archiveBinlogs()
	if err != nil {
		logger.Error("Binlog backup failed: " + err.Error())
		notify.SetTargets(uploadTargets())
		notify.FailedDBList = append(notify.FailedDBList, "binlog - Error: "+err.Error())
		notify.RecordDB(notify.DBResult{Name: "binlog", DumpError: err.Error()})
		notify.SendSingleEntityAlarm()
	}
	return err
}

func archiveBinlogs() error {
	if params.Database != "mysql" {
		return errors.New("binlog backup needs database: mysql")
	}
	toS3 := usesS3()
	if !toS3 && params.BackupType.Type != "" {
		return errors.New("binlog backup supports s3, minio and local backups, not " + params.BackupType.Type)
	}

	host, logs, err := closeAndListBinlogs()
	if err != nil {
		return err
	}
	workDir := params.MySQL.BinlogWorkDir
	if workDir == "" {
		workDir = defaultBinlogWorkDir
	}
	if err := os.MkdirAll(workDir, 0700); err != nil {
		return err
	}
	statePath := filepath.Join(workDir, "binlog-"+host+".last")
	last, err := readBinlogState(statePath)
	if err != nil {
		return err
	}
	pending, chainErr := pendingBinlogs(logs, last)

	staging, err := os.MkdirTemp(workDir, "binlog-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	for _, log := range pending {
		if err := archiveBinlog(log, host, staging, toS3); err != nil {
			return errors.Join(chainErr, fmt.Errorf("%s: %w", log.Name, err))
		}
		if err := writeBinlogState(statePath, log); err != nil {
			return errors.Join(chainErr, err)
		}
	}
	logger.Info("Archived " + strconv.Itoa(len(pending)) + " binary log(s) of " + host)
	return errors.Join(chainErr, expireBinlogs(host))
}

// closeAndListBinlogs rotates the binary log, so that everything committed so far is in
// a closed file, and returns the server's name and its closed binary logs, oldest first.
func closeAndListBinlogs() (string, []binlogFile, error) {
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd = params.Remote.User, params.Remote.Password
	cfg.Net, cfg.Addr = "tcp", params.Remote.Host+":"+params.Remote.Port
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = db.Close() }()

	var host string
	if err := db.QueryRow("SELECT @@hostname").Scan(&host); err != nil {
		return "", nil, err
	}
	if err := checkBinlogSettings(db); err != nil {
		return "", nil, err
	}
	// NO_WRITE_TO_BINLOG keeps Galera from running the flush on the other nodes too.
	if _, err := db.Exec("FLUSH NO_WRITE_TO_BINLOG BINARY LOGS"); err != nil {
		return "", nil, err
	}
	rows, err := db.Query("SHOW BINARY LOGS")
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return "", nil, err
	}
	var logs []binlogFile
	for rows.Next() {
		var log binlogFile
		fields := []any{&log.Name, &log.Size}
		for len(fields) < len(columns) { // MySQL 8 adds "Encrypted"
			fields = append(fields, new(sql.RawBytes))
		}
		if err := rows.Scan(fields...); err != nil {
			return "", nil, err
		}
		logs = append(logs, log)
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	if len(logs) == 0 {
		return "", nil, errors.New("server has no binary logs")
	}
	return host, logs[:len(logs)-1], nil // the last one is still being written
}

// pendingBinlogs returns the closed logs that come after last, the log archived most
// recently. The error is set when logs are missing in between: recovery cannot cross that
// point, so a new full backup is needed. The pending logs are still worth archiving.
func pendingBinlogs(logs []binlogFile, last binlogFile) ([]binlogFile, error) {
	if last.Name == "" || len(logs) == 0 {
		return logs, nil
	}
	for i, log := range logs {
		if log == last {
			return logs[i+1:], nil
		}
	}
	lastBase, lastSeq, err := splitBinlogName(last.Name)
	if err != nil {
		return nil, err
	}
	base, seq, err := splitBinlogName(logs[0].Name)
	if err != nil {
		return nil, err
	}
	if base == lastBase && seq == lastSeq+1 {
		return logs, nil
	}
	if base == lastBase && seq > lastSeq {
		return logs, fmt.Errorf("binary logs between %s and %s were purged before they were archived; take a new full backup", last.Name, logs[0].Name)
	}
	return logs, fmt.Errorf("binary logs restarted at %s after %s; take a new full backup", logs[0].Name, last.Name)
}

func splitBinlogName(name string) (string, int, error) {
	dot := strings.LastIndexByte(name, '.')
	seq, err := strconv.Atoi(name[dot+1:])
	if dot < 0 || err != nil {
		return "", 0, errors.New("unexpected binary log name: " + name)
	}
	return name[:dot], seq, nil
}

func archiveBinlog(log binlogFile, host, staging string, toS3 bool) error {
	raw := filepath.Join(staging, log.Name)
	defer func() { _ = os.Remove(raw) }()
	if err := fetchBinlog(log, staging); err != nil {
		return err
	}
	created, err := binlogCreated(raw)
	if err != nil {
		return err
	}
	// A server that starts over reuses log names; the time keeps the old archives.
	name := log.Name + "-" + created.UTC().Format("20060102T150405Z")
	packed, err := compressBinlog(raw, filepath.Join(staging, name))
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(packed) }()

	key := "Binlog/" + host + "/" + filepath.Base(packed)
	if toS3 {
		if err := uploadBinlog(packed, key); err != nil {
			return err
		}
	}
	if toS3 && params.RemoveLocal {
		return nil
	}
	return copyFile(packed, filepath.Join(params.BackupDestination, key))
}

// checkBinlogSettings fails when the binary logs can't be complete, and warns when single
// rows can't be recovered from them.
func checkBinlogSettings(db *sql.DB) error {
	var name, value string
	err := db.QueryRow("SHOW GLOBAL VARIABLES WHERE Variable_name IN ('log_slave_updates', 'log_replica_updates') AND Value = 'OFF'").Scan(&name, &value)
	if err == nil {
		// Without the privilege to see this it is left to the README.
		if replica, err := isReplica(db); err == nil && replica {
			return errors.New("the server is a replica with " + name + " = OFF, so its binary logs lack the changes of its primary")
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := db.QueryRow("SHOW GLOBAL VARIABLES LIKE 'binlog_format'").Scan(&name, &value); err == nil && value != "ROW" {
		logger.Warn("binlog_format is " + value + ": deletes that were logged as statements can't be found or undone, only restored to a point in time. Set it to ROW")
	}
	return nil
}

func isReplica(db *sql.DB) (bool, error) {
	var errs []error
	for _, query := range []string{"SHOW ALL SLAVES STATUS", "SHOW REPLICA STATUS", "SHOW SLAVE STATUS"} { // MariaDB, MySQL 8.0.22+, older
		rows, err := db.Query(query)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		found := rows.Next()
		return found, errors.Join(rows.Err(), rows.Close())
	}
	return false, errors.Join(errs...)
}

func fetchBinlog(log binlogFile, dir string) error {
	name := mysqlTool("mariadb-binlog")
	if hasMySQLTools() && !programHas(name, "--raw") { // before 5.6
		return copyServerBinlog(log, dir)
	}
	cmd := exec.Command(name, "--no-defaults", "--read-from-remote-server", "--raw",
		"--host="+params.Remote.Host, "--port="+params.Remote.Port, "--user="+params.Remote.User,
		"--result-file="+dir+"/", log.Name)
	cmd.Env = append(os.Environ(), "MYSQL_PWD="+params.Remote.Password)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return checkFetched(log, dir)
}

func checkFetched(log binlogFile, dir string) error {
	info, err := os.Stat(filepath.Join(dir, log.Name))
	if err != nil {
		return err
	}
	if info.Size() != log.Size {
		return fmt.Errorf("fetched %d bytes, server has %d", info.Size(), log.Size)
	}
	return nil
}

// copyServerBinlog copies a binary log from the server's own directory on this machine. MySQL 5.5
// doesn't tell where that is, so it is that of the log that the server process has open.
func copyServerBinlog(log binlogFile, dir string) error {
	const hint = "mysqlbinlog of this version can't fetch binary logs, so monodb-backup has to run as root on the database server"
	db, err := openLive()
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	var pidFile, dataDir string
	if err := db.QueryRow("SELECT @@pid_file, @@datadir").Scan(&pidFile, &dataDir); err != nil {
		return err
	}
	if !filepath.IsAbs(pidFile) {
		pidFile = filepath.Join(dataDir, pidFile)
	}
	pid, err := os.ReadFile(pidFile)
	if err != nil {
		return fmt.Errorf("%s: %w", hint, err)
	}
	open := filepath.Join("/proc", strings.TrimSpace(string(pid)), "fd")
	files, err := os.ReadDir(open)
	if err != nil {
		return fmt.Errorf("%s: %w", hint, err)
	}
	base, _, err := splitBinlogName(log.Name)
	if err != nil {
		return err
	}
	for _, f := range files {
		path, err := os.Readlink(filepath.Join(open, f.Name()))
		if err != nil {
			continue
		}
		if other, _, err := splitBinlogName(filepath.Base(path)); err == nil && other == base {
			if err := copyFile(filepath.Join(filepath.Dir(path), log.Name), filepath.Join(dir, log.Name)); err != nil {
				return err
			}
			return checkFetched(log, dir)
		}
	}
	return errors.New(hint + ": the server has no " + base + " log open")
}

// binlogCreated reads when a binary log was started from its first event, which follows
// the 4-byte magic number and starts with a Unix timestamp.
func binlogCreated(path string) (time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = f.Close() }()
	var head [8]byte
	if _, err := io.ReadFull(f, head[:]); err != nil {
		return time.Time{}, err
	}
	if !bytes.Equal(head[:4], []byte("\xfebin")) {
		return time.Time{}, errors.New("not a binary log, or an encrypted one")
	}
	return time.Unix(int64(binary.LittleEndian.Uint32(head[4:])), 0), nil
}

// compressBinlog packs src and returns the path of the archive: dst with .7z appended
// when archivePass is set, and with .gz otherwise.
func compressBinlog(src, dst string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()

	if params.ArchivePass != "" {
		dst += ".7z"
		cmd, err := newSevenZipCmd(dst, "-ms=on", "-mhe=on", "-p"+params.ArchivePass)
		if err != nil {
			return "", err
		}
		cmd.Stdin = in
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("7z: %w: %s", err, out)
		}
		return dst, nil
	}

	dst += ".gz"
	out, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	zw := gzip.NewWriter(out)
	_, err = io.Copy(zw, in)
	return dst, errors.Join(err, zw.Close(), out.Close())
}

func uploadBinlog(path, key string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(params.CtxCancel)*time.Hour)
	defer cancel()
	for _, target := range uploaders {
		dst := key
		if target.instance.Path != "" {
			dst = target.instance.Path + "/" + key
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, err = target.uploader.Upload(ctx, &s3.PutObjectInput{
			Bucket: aws.String(target.instance.Bucket),
			Key:    aws.String(dst),
			Body:   f,
		})
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("upload to %s: %w", s3TargetName(target.instance), err)
		}
		logger.Info("Uploaded " + dst + " to " + s3TargetName(target.instance))
	}
	return nil
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0770); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

func readBinlogState(path string) (binlogFile, error) {
	var last binlogFile
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return last, nil
	}
	if err != nil {
		return last, err
	}
	if _, err := fmt.Sscan(string(data), &last.Name, &last.Size); err != nil {
		return last, fmt.Errorf("unreadable binlog state %s: %w", path, err)
	}
	return last, nil
}

func writeBinlogState(path string, log binlogFile) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%s %d\n", log.Name, log.Size)), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
