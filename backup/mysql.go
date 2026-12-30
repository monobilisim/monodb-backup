package backup

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"monodb-backup/notify"

	_ "github.com/go-sql-driver/mysql"
)

func isCommandAvailable(name string) (bool, string) {
	path, err := exec.LookPath(name)
	if err != nil {
		return false, ""
	}
	return true, path
}

var mysqlCommand string = "/usr/bin/mysql"
var dumpCommand string = "/usr/bin/mysqldump"

// preferMariaDBClient makes mysqlCommand the mariadb client if there is one.
func preferMariaDBClient() {
	if mariadb, path := isCommandAvailable("mariadb"); mariadb {
		mysqlCommand = path
	}
}

func getMySQLList() []string {
	preferMariaDBClient()
	mysqlArgs := []string{"-e SHOW DATABASES;"}
	if params.Remote.IsRemote {
		mysqlArgs = append(mysqlArgs, "-h"+params.Remote.Host, "--port="+params.Remote.Port, "-u"+params.Remote.User, "-p"+params.Remote.Password)
	}
	cmd := exec.Command(mysqlCommand, mysqlArgs...)
	out, err := cmd.Output()
	if err != nil {
		notify.SendAlarm("Couldn't get the list of databases - Error: "+string(out), true)
		logger.Fatal("Couldn't get the list of databases - Error: " + string(out))
		return nil
	}

	var dbList []string
	for i, line := range bytes.Split(out, []byte{'\n'}) {
		if len(line) > 0 && i > 0 {
			ln := string(line)
			if ln == "" || ln == "information_schema" || ln == "performance_schema" || ln == "sys" {
				continue
			}
			dbList = append(dbList, ln)
		}
	}
	return dbList
}

// grantTables are the tables of the mysql database that hold users, privileges and roles.
// Which of them exist depends on the server.
const grantTables = "'user','db','tables_priv','columns_priv','procs_priv','proxies_priv','global_grants','role_edges','default_roles','password_history','roles_mapping'"

// dumpSelection returns the dump arguments that select what is backed up of db. Of the
// mysql database that is only the users and their privileges. Since MariaDB 10.4 mysql.user
// is a view without data of its own, so there they are dumped as CREATE USER and GRANT
// statements. connArgs are the connection arguments of the dump.
func dumpSelection(db string, connArgs []string) ([]string, error) {
	if db != "mysql" {
		return []string{db}, nil
	}
	preferMariaDBClient()
	// information_schema hides what the account has no privilege on. Asking for the type of
	// mysql.user, not whether global_priv exists, tells a missing privilege from an old server.
	mysqlArgs := append([]string{"-NBe", "SELECT TABLE_NAME, TABLE_TYPE FROM information_schema.TABLES WHERE TABLE_SCHEMA='mysql' AND TABLE_NAME IN (" + grantTables + ")"}, connArgs...)
	var stderr bytes.Buffer
	cmd := exec.Command(mysqlCommand, mysqlArgs...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, errors.New("couldn't check how the users are stored: " + err.Error() + " " + strings.TrimSpace(stderr.String()))
	}
	selection := []string{"mysql"}
	var userType string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		table, tableType, _ := strings.Cut(strings.TrimSpace(line), "\t")
		if table == "user" {
			userType = tableType
		}
		selection = append(selection, table)
	}
	switch userType {
	case "BASE TABLE":
		return selection, nil
	case "VIEW":
		// The dump compares columns of the mysql.user view with literals of its connection. That
		// fails with "Illegal mix of collations" if both are utf8mb4 with different collations.
		return []string{"--default-character-set=utf8", "--system=users"}, nil
	case "":
		return nil, errors.New("couldn't check how the users are stored: " + params.Remote.User + " has no privilege on mysql.user")
	default:
		return nil, errors.New("couldn't check how the users are stored: mysql.user is a " + userType)
	}
}

// func getTableList(db string) {
// 	dblist := runCommand("-Ne SHOW TABLES FROM " + db)
// 	dblist = runCommand("-Ne SELECT DEFAULT_CHARACTER_SET_NAME, DEFAULT_COLLATION_NAME FROM INFORMATION_SCHEMA.SCHEMATA WHERE SCHEMA_NAME = " + db)

// }

//	func runCommand(arguement string) []string {
//		mysqlArgs := []string{arguement}
//		var stderr bytes.Buffer
//		var stdout bytes.Buffer
//		if params.Remote.IsRemote {
//			mysqlArgs = append(mysqlArgs, "-h"+params.Remote.Host, "--port="+params.Remote.Port, "-u"+params.Remote.User, "-p"+params.Remote.Password)
//		}
//		cmd := exec.Command("/usr/bin/mysql", mysqlArgs...)
//		cmd.Stderr = &stderr
//		cmd.Stdout = &stdout
//		err := cmd.Run()
//		if err != nil {
//			// notify.SendAlarm("Couldn't get the list of databases - Error: "+stdout.String()+"\n"+stderr.String()+"\n"+err.Error(), true)
//			logger.Fatal("Couldn't get the list of databases - Error: " + stdout.String() + "\n" + stderr.String() + "\n" + err.Error())
//			return make([]string, 0)
//		}
//		var dbList []string
//		for _, line := range bytes.Split(stdout.Bytes(), []byte{'\n'}) {
//			if len(line) > 0 {
//				ln := string(line)
//				dbList = append(dbList, ln)
//			}
//		}
//		return dbList
//	}
func getTableList(dbName, path string) ([]string, string, error) {
	dsn := params.Remote.User + ":" + params.Remote.Password + "@tcp(" + params.Remote.Host + ":" + params.Remote.Port + ")/"

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		logger.Error(err.Error())
		return make([]string, 0), "", err
	}
	defer func() { _ = db.Close() }()

	rows, err := db.Query("SHOW TABLES FROM " + dbName)
	if err != nil {
		logger.Error(err.Error())
		return make([]string, 0), "", err
	}
	defer func() { _ = rows.Close() }()

	var table string
	var tableList []string
	for rows.Next() {
		if err := rows.Scan(&table); err != nil {
			logger.Error(err.Error())
			return make([]string, 0), "", err
		}
		tableList = append(tableList, table)
	}

	if err := rows.Err(); err != nil {
		logger.Error(err.Error())
		return make([]string, 0), "", err
	}

	newrows, err := db.Query("SELECT DEFAULT_CHARACTER_SET_NAME, DEFAULT_COLLATION_NAME FROM INFORMATION_SCHEMA.SCHEMATA WHERE SCHEMA_NAME = '" + dbName + "'")
	if err != nil {
		logger.Error(err.Error())
		return make([]string, 0), "", err
	}
	defer func() { _ = newrows.Close() }()

	var charSet, collationName string
	for newrows.Next() {
		if err := newrows.Scan(&charSet, &collationName); err != nil {
			logger.Error(err.Error())
			return make([]string, 0), "", err
		}
	}

	if err := newrows.Err(); err != nil {
		logger.Error(err.Error())
		return make([]string, 0), "", err
	}

	filename := path + "/" + dbName + "/" + dbName + ".meta"

	if err := os.WriteFile(filename, []byte(charSet+" "+collationName), 0666); err != nil {
		logger.Error(err.Error())
		return make([]string, 0), "", err
	}

	return tableList, filename, nil
}

func dumpAndUploadMySQL(db string, pipeWriters []*io.PipeWriter) (err error) {
	if db == "mysql" {
		// Abort the upload, so that a failed dump doesn't replace an earlier backup of the users.
		defer func() {
			if err != nil {
				for _, pw := range pipeWriters {
					_ = pw.CloseWithError(err)
				}
			}
		}()
	}
	encrypted := params.ArchivePass != ""
	var format string
	var stderr, dumpStderr bytes.Buffer
	var writers []io.Writer
	for _, pw := range pipeWriters {
		writers = append(writers, pw)
	}

	mariadb, dumpCommandTMP := isCommandAvailable("mariadb-dump")
	if mariadb {
		dumpCommand = dumpCommandTMP
	}

	if encrypted {
		format = "7zip"
	} else if params.Format == "gzip" {
		format = "gzip"
	} else {
		format = "7zip"
	}

	logger.Info("MySQL backup started. DB: " + db + " - Compression algorithm: " + format + " - Encrypted: " + strconv.FormatBool(encrypted))

	var mysqlArgs []string
	if params.Remote.IsRemote {
		mysqlArgs = append(mysqlArgs, "-h"+params.Remote.Host, "--port="+params.Remote.Port, "-u"+params.Remote.User, "-p"+params.Remote.Password)
	} else {
		mysqlArgs = append(mysqlArgs, "-u"+params.Remote.User, "-p"+params.Remote.Password)
	}

	selection, err := dumpSelection(db, mysqlArgs)
	if err != nil {
		logger.Error("Couldn't back up " + db + " - Error: " + err.Error())
		return err
	}
	mysqlArgs = append(mysqlArgs, "--force", "--single-transaction", "--quick", "--skip-lock-tables", "--routines", "--triggers", "--events")
	mysqlArgs = append(mysqlArgs, selection...)
	cmd := exec.Command(dumpCommand, mysqlArgs...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		logger.Error("Couldn't back up " + db + " - Error: " + err.Error())
		return err
	}
	cmd.Stderr = &dumpStderr

	err = cmd.Start()
	if err != nil {
		logger.Error("Couldn't back up " + db + " - Error: " + err.Error())
		return err
	}

	cmd2 := exec.Command("gzip")
	cmd2.Stdin = stdout

	cmd2.Stdout = io.MultiWriter(writers...)
	cmd2.Stderr = &stderr

	err = cmd2.Start()
	if err != nil {
		logger.Error("Couldn't compress " + db + " - Error: " + err.Error() + " - " + stderr.String())
		return err
	}

	err = cmd2.Wait()
	if err != nil {
		logger.Error("Couldn't compress " + db + " - Error: " + err.Error())
		return err
	}
	err = cmd.Wait()
	if err != nil {
		err = errors.New(err.Error() + " - " + strings.TrimSpace(dumpStderr.String()))
		logger.Error("mysqldump process failed for " + db + " - Error: " + err.Error())
		return err
	}
	if message := strings.TrimSpace(dumpStderr.String()); message != "" && !strings.Contains(message, "[Warning] Using a password on the command line interface can be insecure.") {
		logger.Warn("mysqldump reported for " + db + ": " + message)
	}
	return nil
}

// dumpDBWithTables dumps each table of db into its own file. A table that fails is
// recorded in notify.FailedDBList and skipped; its name is returned in failedTables.
func dumpDBWithTables(db, dst string) (dumpPaths, names, failedTables []string, err error) {
	oldDst := dst
	if err := os.MkdirAll(dst+"/"+db, 0770); err != nil {
		message := "Couldn't create parent direectories at backup destination. dst: " + dst + "/" + db + " - Error: " + err.Error()
		logger.Error(message)
		notify.FailedDBList = append(notify.FailedDBList, db+" - "+message)
		return nil, nil, nil, err
	}
	tableList, metaFile, err := getTableList(db, dst)
	if err != nil {
		message := "Couldn't get the list of tables. Error: " + err.Error()
		logger.Error(message)
		notify.FailedDBList = append(notify.FailedDBList, db+" - "+message)
		return nil, nil, nil, err
	}
	dumpPaths = append(dumpPaths, metaFile)
	names = append(names, filepath.Dir(dumpName(db, params.Rotation, ""))+"/"+db+".meta")
	for _, table := range tableList {
		if db == "mysql" && table != "user" {
			continue
		}
		fPath, name, err := dumpTable(db, table, oldDst) //TODO +
		if err != nil {
			message := "Couldn't dump databases. Error: " + err.Error()
			logger.Error(message)
			notify.FailedDBList = append(notify.FailedDBList, db+" - table: "+table+" - "+message)
			failedTables = append(failedTables, table)
			continue
		}
		dumpPaths = append(dumpPaths, fPath)
		names = append(names, name)
	}
	return dumpPaths, names, failedTables, nil
}

func dumpTable(db, table, dst string) (string, string, error) {
	var name string
	encrypted := params.ArchivePass != ""
	var format string
	if encrypted {
		format = "7zip"
	} else if params.Format == "gzip" {
		format = "gzip"
	} else {
		format = "7zip"
	}

	logger.Info("MySQL backup started. DB: " + db + " Table: " + table + " - Compression algorithm: " + format + " - Encrypted: " + strconv.FormatBool(encrypted))

	var mysqlArgs []string
	if params.Remote.IsRemote {
		mysqlArgs = append(mysqlArgs, "-h"+params.Remote.Host, "--port="+params.Remote.Port, "-u"+params.Remote.User, "-p"+params.Remote.Password)
	} else {
		mysqlArgs = append(mysqlArgs, "-u"+params.Remote.User, "-p"+params.Remote.Password)
	}

	mysqlArgs = append(mysqlArgs, "--single-transaction", "--quick", "--skip-lock-tables", "--routines", "--triggers", "--events", db, table)
	name = dumpName(db, params.Rotation, db+"_"+table)
	return mysqlDump(db, name, dst, encrypted, mysqlArgs)
}

func dumpMySQLDb(db, dst string) (string, string, error) {
	var name string
	encrypted := params.ArchivePass != ""
	var format string

	if encrypted {
		format = "7zip"
	} else if params.Format == "gzip" {
		format = "gzip"
	} else {
		format = "7zip"
	}

	logger.Info("MySQL backup started. DB: " + db + " - Compression algorithm: " + format + " - Encrypted: " + strconv.FormatBool(encrypted))

	var mysqlArgs []string
	if params.Remote.IsRemote {
		mysqlArgs = append(mysqlArgs, "-h"+params.Remote.Host, "--port="+params.Remote.Port, "-u"+params.Remote.User, "-p"+params.Remote.Password)
	} else {
		mysqlArgs = append(mysqlArgs, "-u"+params.Remote.User, "-p"+params.Remote.Password)
	}

	selection, err := dumpSelection(db, mysqlArgs)
	if err != nil {
		logger.Error("Couldn't back up " + db + " - Error: " + err.Error())
		return "", "", err
	}
	mysqlArgs = append(mysqlArgs, "--single-transaction", "--quick", "--skip-lock-tables", "--routines", "--triggers", "--events")
	mysqlArgs = append(mysqlArgs, selection...)

	if db == "mysql" {
		name = dumpName(db+"_users", params.Rotation, "")
	} else {
		name = dumpName(db, params.Rotation, "")
	}
	if err := os.MkdirAll(filepath.Dir(dst+"/"+name), 0770); err != nil {
		logger.Error("Couldn't create parent directories at backup destination. Name: " + name + " - Error: " + err.Error())
		return "", "", err
	}
	return mysqlDump(db, name, dst, encrypted, mysqlArgs)

}

func mysqlDump(db, name, dst string, encrypted bool, mysqlArgs []string) (string, string, error) {
	var cmd *exec.Cmd
	var cmd2 *exec.Cmd
	var stderr bytes.Buffer
	var mysqldumpStderr bytes.Buffer
	var format string

	mariadb, dumpCommandTMP := isCommandAvailable("mariadb-dump")
	if mariadb {
		dumpCommand = dumpCommandTMP
	}

	if encrypted {
		format = "7zip"
	} else if params.Format == "gzip" {
		format = "gzip"
	} else {
		format = "7zip"
	}

	var dumpPath string
	cmd = exec.Command(dumpCommand, mysqlArgs...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		logger.Error("Couldn't back up " + db + " - Error: " + err.Error())
		return "", "", err
	}
	cmd.Stderr = &mysqldumpStderr

	err = cmd.Start()
	if err != nil {
		logger.Error("Couldn't back up " + db + " - Error: " + err.Error())
		return "", "", err
	}

	if !encrypted && format == "gzip" {
		name = name + ".sql.gz"
		dumpPath = dst + "/" + name
		cmd2 = exec.Command("gzip")
		cmd2.Stdin = stdout

		if err := os.MkdirAll(filepath.Dir(dumpPath), 0770); err != nil {
			logger.Error("Couldn't create parent direectories at backup destination. dst: " + dst + " - Error: " + err.Error())
			return "", "", err
		}

		f, err := os.Create(dumpPath)
		if err != nil {
			logger.Error("Couldn't back up " + db + " - Error: " + err.Error())
			return "", "", err
		}

		defer func() {
			err := f.Close()
			if err != nil {
				logger.Error("Couldn't close file " + f.Name() + " - Error: " + err.Error())
			}
		}()

		cmd2.Stdout = f
		cmd2.Stderr = &stderr

		err = cmd2.Start()
		if err != nil {
			logger.Error("Couldn't compress " + db + " - Error: " + err.Error() + " - " + stderr.String())
			return "", "", err
		}

		err = cmd2.Wait()
		if err != nil {
			logger.Error("Couldn't compress " + db + " - Error: " + err.Error())
			return "", "", err
		}
	} else {
		name = name + ".sql.7z"
		dumpPath = dst + "/" + name
		sevenZipArgs := []string{"-ms=on"}
		if encrypted {
			sevenZipArgs = append(sevenZipArgs, "-mhe=on", "-p"+params.ArchivePass)
		}
		cmd2, err = newSevenZipCmd(dumpPath, sevenZipArgs...)
		if err != nil {
			logger.Error("Couldn't remove old archive " + dumpPath + " - Error: " + err.Error())
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return "", "", err
		}

		cmd2.Stdin = stdout
		cmd2.Stderr = &stderr

		err = cmd2.Run()
		if err != nil {
			logger.Error("Couldn't compress " + db + " - Error: " + err.Error() + " - " + stderr.String())
			return "", "", err
		}
	}
	err = cmd.Wait()
	if err != nil {
		logger.Error("mysqldump process failed for " + db + " - Error: " + err.Error() + " - " + mysqldumpStderr.String())
		return "", "", err
	}

	if mysqldumpStderr.Len() > 0 {
		outputStr := mysqldumpStderr.String()
		if !strings.Contains(outputStr, "[Warning] Using a password on the command line interface can be insecure.") {
			logger.Error("Couldn't back up " + db + " - Error: " + outputStr)
			return dumpPath, name, errors.New(outputStr)
		}
	}
	return dumpPath, name, nil
}
