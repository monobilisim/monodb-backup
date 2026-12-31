package backup

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"monodb-backup/notify"
)

var (
	appStartTime       time.Time
	currentDB          string
	currentDBStartTime time.Time
	mu                 sync.Mutex // Mutex to protect access to currentDB and currentDBStartTime
)

var Retrying = false
var FailedDBNames []string

func init() {
	appStartTime = time.Now()
}

func SendHourlyUptimeStatus() {
	mu.Lock()
	db := currentDB
	dbStart := currentDBStartTime
	mu.Unlock()

	totalUptime := time.Since(appStartTime).Round(time.Second)
	message := fmt.Sprintf("Uptime: %s. ", totalUptime)

	if db != "" {
		dbUptime := time.Since(dbStart).Round(time.Second)
		message += fmt.Sprintf("Currently backing up: %s (started %s ago).", db, dbUptime)
	} else {
		message += "Currently idle."
	}

	logger.Info("Hourly Status: ", message)
	if totalUptime.Hours() > float64(params.Notify.UptimeStartLimit) {
		notify.SendAlarm(message, true)
	}
}

// ResetRunState clears what the previous run collected. With runEveryCron the process
// stays up, so without this the reports and the retry list would carry over.
func ResetRunState() {
	Retrying = false
	FailedDBNames = nil
	dueCopies = map[string]string{}
	notify.FailedDBList = nil
	notify.SuccessfulDBList = nil
	notify.StartRun()
}

func getDBList() []string {
	if Retrying {
		var dbList []string
		seen := make(map[string]bool)
		for _, db := range FailedDBNames {
			if !seen[db] {
				seen[db] = true
				dbList = append(dbList, db)
			}
		}
		FailedDBNames = nil
		// The retried dbs are reported afresh; entries about any other db are kept.
		notify.FailedDBList = withoutEntriesFor(notify.FailedDBList, dbList)
		notify.SuccessfulDBList = withoutEntriesFor(notify.SuccessfulDBList, dbList)
		return dbList
	}
	switch params.Database {
	case "postgresql":
		return getPSQLList()
	case "mysql":
		return getMySQLList()
	case "mssql":
		return getMSSQLList()
	case "oracle":
		return getOracleList()
	case "mongodb":
		return getMongoList()
	default:
		return getPSQLList()
	}
}

func dumpAndUpload(db string, pipeWriters []*io.PipeWriter) error {
	switch params.Database {
	case "postgresql":
		return dumpAndUploadPSQL(db, pipeWriters)
	case "mysql":
		return dumpAndUploadMySQL(db, pipeWriters)
	case "mongodb":
		return dumpAndUploadMongo(db, pipeWriters)
	default:
		return dumpAndUploadPSQL(db, pipeWriters)
	}
}

func dumpDB(db string, dst string) (string, string, error) {
	switch params.Database {
	case "postgresql":
		return dumpPSQLDb(db, dst)
	case "mysql":
		return dumpMySQLDb(db, dst)
	case "mssql":
		return dumpMSSQLDB(db, dst)
	case "mongodb":
		return dumpMongoDB(db, dst)
	case "oracle":
		return dumpOracleDB(db, dst)
	default:
		return dumpPSQLDb(db, dst)
	}
}

func Backup() {
	logger.Info("monodb-backup job started.")
	mu.Lock()
	currentDB = ""
	mu.Unlock()

	streamable := (params.Database == "" || params.Database == "postgresql" || params.Database == "mongodb" || (params.Database == "mysql" && !params.BackupAsTables)) && params.ArchivePass == ""

	dateNow = rightNow{
		day:    time.Now().Format("Mon"),
		hour:   time.Now().Format("Mon-15"),
		minute: time.Now().Format("Mon-15_04"),
		now:    time.Now().Format("2006-01-02-150405"),
	}

	databases := params.Databases
	if len(databases) == 0 || Retrying {
		logger.Info("Getting database list...")
		databases = getDBList()
	}

	if len(params.Exclude) != 0 {
		excludeMap := make(map[string]bool)
		for _, item := range params.Exclude {
			excludeMap[item] = true
		}

		tmpDatabases := make([]string, 0, len(databases))
		for _, item := range databases {
			if !excludeMap[item] {
				tmpDatabases = append(tmpDatabases, item)
			}
		}
		databases = tmpDatabases
	}

	notify.SetTargets(uploadTargets())

	if streamable && (params.BackupType.Type == "minio" || params.BackupType.Type == "s3") {
		for _, db := range databases {
			mu.Lock()
			currentDB = db
			currentDBStartTime = time.Now()
			mu.Unlock()
			uploadWhileDumping(db)
		}
		mu.Lock()
		currentDB = ""
		mu.Unlock()
		logger.Info("monodb-backup streamable job finished.")
		return
	}
	for _, db := range databases {
		mu.Lock()
		currentDB = db
		currentDBStartTime = time.Now()
		mu.Unlock()
		var dst string
		if runtime.GOOS == "windows" {
			dst = filepath.Join(params.BackupDestination, db)
		} else {
			dst = strings.TrimSuffix(params.BackupDestination, "/") + "/" + nameWithPath(db)
		}
		fullPath := strings.Split(dst, "/")
		dst = fullPath[0]
		for i := 1; i < len(fullPath)-1; i++ {
			dst = dst + "/" + fullPath[i]
		}
		if params.BackupAsTables && db != "mysql" && params.Database != "mongodb" {
			dumpPaths, names, failedTables, err := dumpDBWithTables(db, dst)
			if err != nil {
				// dumpDBWithTables has already added the error to notify.FailedDBList.
				FailedDBNames = append(FailedDBNames, db)
				notify.RecordDB(notify.DBResult{Name: db, DumpError: err.Error()})
			} else {
				note := ""
				if len(failedTables) == 0 {
					logger.Info("Successfully backed up database:" + db + " with its tables separately, at " + params.BackupDestination + "/" + db)
				} else {
					// Each failed table is already listed in notify.FailedDBList. The db goes in
					// FailedDBNames too, so that a retry dumps it again.
					FailedDBNames = append(FailedDBNames, db)
					logger.Warn("Backed up database:" + db + " with its tables separately, at " + params.BackupDestination + "/" + db + ", but " + strconv.Itoa(len(failedTables)) + " table(s) failed: " + strings.Join(failedTables, ", "))
					note = " (" + strconv.Itoa(len(failedTables)) + " table(s) failed: " + strings.Join(failedTables, ", ") + ")"
				}
				reached := make([]int, len(uploadTargets()))
				for i, filePath := range dumpPaths {
					upload(names[i], db, filePath, reached)
				}
				reportBackedUp(db, note, len(dumpPaths), reached)
				// dumpPaths holds the database's .meta file and one dump per table.
				recordDumped(notify.DBResult{Name: db, Paths: dumpPaths, FailedTables: failedTables, TablesDumped: len(dumpPaths) - 1}, reached)
			}

		} else {
			filePath, name, err := dumpDB(db, dst)
			if err != nil {
				// notify.SendAlarm("Problem during backing up "+db+" - Error: "+err.Error(), true)
				notify.FailedDBList = append(notify.FailedDBList, db+" - Error: "+err.Error())
				FailedDBNames = append(FailedDBNames, db)
				notify.RecordDB(notify.DBResult{Name: db, DumpError: err.Error()})
			} else {
				logger.Info("Successfully backed up database:" + db + " at " + filePath)
				reached := make([]int, len(uploadTargets()))
				upload(name, db, filePath, reached)
				reportBackedUp(db, "", 1, reached)
				recordDumped(notify.DBResult{Name: db, Paths: []string{filePath}}, reached)
			}
		}
		if params.RemoveLocal {
			err := os.RemoveAll(dst)
			if err != nil {
				logger.Error("Couldn't delete dump file at " + params.BackupDestination + "/" + db + " - Error: " + err.Error())
			} else {
				logger.Info("Dump file at " + params.BackupDestination + "/" + db + " successfully deleted.")
			}
		} else {
			if params.Rotation.Keep.Daily > 0 || params.Rotation.Keep.Weekly > 0 || params.Rotation.Keep.Monthly > 0 {
				if err := cleanupLocal(); err != nil {
					logger.Error("Error during local cleanup for " + db + ": " + err.Error())
				}
			}
		}
	}
	mu.Lock()
	currentDB = ""
	mu.Unlock()
	if params.Database == "mssql" {
		_ = mssqlDB.Close()
	}
	logger.Info("monodb-backup non-streamable job finished.")
}

func uploadWhileDumping(db string) {
	logger.Info("Backup started for " + db)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(params.CtxCancel)*time.Hour)
	defer cancel()
	var name string
	if db == "mysql" {
		name = nameWithPath(dumpName(db+"_users", params.Rotation, ""))
	} else {
		name = nameWithPath(dumpName(db, params.Rotation, ""))
	}
	switch params.Database {
	case "postgresql":
		name = name + ".dump"
	case "mysql":
		name = name + ".sql.gz"
	case "mongodb":
		name = name + ".archive.gz"
	default:
		name = name + ".dump"
	}
	var pipeWriters []*io.PipeWriter
	var uploadDone []chan error
	var counters []*countingReader
	for i, instance := range uploaders {
		dumpPath := instance.instance.Path + "/" + name
		pipeReader, pipeWriter := io.Pipe()
		pipeWriters = append(pipeWriters, pipeWriter)
		uploadDone = append(uploadDone, make(chan error))
		counter := &countingReader{r: pipeReader}
		counters = append(counters, counter)
		go func(i int, instance uploaderStruct) {

			err := uploadFileToS3(ctx, "", dumpPath, db, counter, &instance)
			_ = pipeWriter.Close()
			uploadDone[i] <- err
			close(uploadDone[i])
		}(i, instance)
	}

	err := dumpAndUpload(db, pipeWriters)
	if err != nil {
		logger.Error("Error during dump of " + db + " - Error: " + err.Error())
		for _, writer := range pipeWriters {
			_ = writer.Close()
		}
		notify.FailedDBList = append(notify.FailedDBList, db+" - Dump Error: "+err.Error())
		FailedDBNames = append(FailedDBNames, db)
		notify.RecordDB(notify.DBResult{Name: db, DumpError: err.Error()})
		return
	}

	for _, writer := range pipeWriters {
		_ = writer.Close()
	}

	result := notify.DBResult{Name: db, Files: 1}
	for i, channel := range uploadDone {
		sent := notify.Upload{Target: s3TargetName(uploaders[i].instance), Total: 1}
		select {
		case uploadErr := <-channel:
			if uploadErr != nil {
				logger.Error(strconv.Itoa(i+1) + ") " + db + " - " + "Couldn't upload to S3: " + uploaders[i].instance.Endpoint + "  - Error: " + uploadErr.Error())
				notify.FailedDBList = append(notify.FailedDBList, db+" to "+s3TargetName(uploaders[i].instance)+" - Error: "+uploadErr.Error())
				FailedDBNames = append(FailedDBNames, db)
			} else {
				sent.Done = 1
				message := strconv.Itoa(i+1) + ") " + db + " - " + "Successfully uploaded to S3: " + uploaders[i].instance.Endpoint
				logger.Info(message)
				notify.SuccessfulDBList = append(notify.SuccessfulDBList, db+" to "+s3TargetName(uploaders[i].instance))
			}
		case <-ctx.Done():
			logger.Error(strconv.Itoa(i+1) + ") " + db + " - Upload timed out or was cancelled")
			notify.FailedDBList = append(notify.FailedDBList, db+" to "+s3TargetName(uploaders[i].instance)+" - Error: timeout")
			FailedDBNames = append(FailedDBNames, db)
		}
		result.Uploads = append(result.Uploads, sent)
		result.Bytes = max(result.Bytes, counters[i].n.Load())
	}
	notify.RecordDB(result)
}

// withoutEntriesFor returns the report entries that are not about any of dbs. An
// entry starts with its db's name, followed by a space or nothing.
func withoutEntriesFor(entries, dbs []string) []string {
	var kept []string
	for _, entry := range entries {
		about := false
		for _, db := range dbs {
			if entry == db || strings.HasPrefix(entry, db+" ") {
				about = true
				break
			}
		}
		if !about {
			kept = append(kept, entry)
		}
	}
	return kept
}

// uploadTargets names where backups are sent, in the order upload counts them. It is
// empty when backups are only kept locally.
func uploadTargets() []string {
	var targets []string
	switch params.BackupType.Type {
	case "s3", "minio":
		for _, u := range uploaders {
			targets = append(targets, s3TargetName(u.instance))
		}
	case "sftp", "rsync":
		if len(params.BackupType.Info) > 0 {
			for _, target := range params.BackupType.Info[0].Targets {
				targets = append(targets, target.Host+":"+target.Path)
			}
		}
	}
	return targets
}

// upload sends one dump file to every upload target and counts each target it reached
// in reached, indexed like uploadTargets. A failed upload is added to the failure
// report and to FailedDBNames, so that a retry backs the db up again.
func upload(name, db, filePath string, reached []int) {
	targets := uploadTargets()
	fail := func(i int, message string) {
		notify.FailedDBList = append(notify.FailedDBList, db+" - "+name+" to "+targets[i]+" - Error: "+message)
		FailedDBNames = append(FailedDBNames, db)
	}
	switch params.BackupType.Type {
	case "s3", "minio":
		for i, err := range uploadToS3(filePath, name, db) {
			if err != nil {
				fail(i, err.Error())
			} else {
				reached[i]++
			}
		}
	case "sftp":
		for i, target := range params.BackupType.Info[0].Targets {
			if err := SendSFTP(filePath, name, db, target); err != nil {
				fail(i, err.Error())
			} else {
				reached[i]++
			}
		}
	case "rsync":
		for i, target := range params.BackupType.Info[0].Targets {
			if message, err := SendRsync(filePath, name, db, target); err != nil {
				fail(i, message)
			} else {
				reached[i]++
			}
		}
	}
}

// recordDumped adds a database whose dump files are in r.Paths to the run report, with how
// many of them each upload target got, as counted in reached.
func recordDumped(r notify.DBResult, reached []int) {
	for i, target := range uploadTargets() {
		r.Uploads = append(r.Uploads, notify.Upload{Target: target, Done: reached[i], Total: len(r.Paths)})
	}
	notify.RecordDB(r)
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// reportBackedUp adds db to the success report: one line per upload target that got
// its files, or a single line when backups are only kept locally. A target that got
// none of them is left out, since its failures are already in the failure report.
// note, if any, follows the db's name.
func reportBackedUp(db, note string, files int, reached []int) {
	targets := uploadTargets()
	if len(targets) == 0 {
		notify.SuccessfulDBList = append(notify.SuccessfulDBList, db+note)
		return
	}
	for i, target := range targets {
		switch {
		case reached[i] == 0:
		case reached[i] < files:
			notify.SuccessfulDBList = append(notify.SuccessfulDBList, db+note+" to "+target+" ("+strconv.Itoa(reached[i])+" of "+strconv.Itoa(files)+" files)")
		default:
			notify.SuccessfulDBList = append(notify.SuccessfulDBList, db+note+" to "+target)
		}
	}
}

func cleanupLocal() error {
	root := strings.TrimSuffix(params.BackupDestination, "/")

	cleanupDir := func(dir string, keep int, period string) error {
		if keep == 0 {
			return nil
		}
		path := filepath.Join(root, dir)
		entries, err := os.ReadDir(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}

		var backups []BackupFile
		var recurseDirs []string

		for _, e := range entries {
			if e.IsDir() {
				recurseDirs = append(recurseDirs, e.Name())
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}

			backups = append(backups, BackupFile{
				Name: e.Name(),
				Time: info.ModTime(),
				Path: filepath.Join(path, e.Name()),
			})
		}

		for _, subDir := range recurseDirs {
			subPath := filepath.Join(path, subDir)
			subEntries, err := os.ReadDir(subPath)
			if err != nil {
				continue
			}

			for _, se := range subEntries {
				if se.IsDir() {
					continue
				}
				info, err := se.Info()
				if err != nil {
					continue
				}

				backups = append(backups, BackupFile{
					Name: se.Name(),
					Time: info.ModTime(),
					Path: filepath.Join(subPath, se.Name()),
				})
			}
		}

		var toDelete []BackupFile

		re := regexp.MustCompile(`(.+)-(week_\d+|Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec|Mon|Tue|Wed|Thu|Fri|Sat|Sun)`)

		grouped := make(map[string][]BackupFile)
		for _, f := range backups {
			filename := f.Name

			dbName := ""
			matches := re.FindStringSubmatch(filename)
			if len(matches) > 1 {
				dbName = matches[1]
			} else {
				dbName = filename
			}
			grouped[dbName] = append(grouped[dbName], f)
		}

		for _, group := range grouped {
			toDelete = append(toDelete, getFilesToDelete(group, period, keep)...)
		}
		for _, f := range toDelete {
			err := os.Remove(f.Path)
			if err != nil {
				logger.Error("Failed to delete old local backup " + f.Path + ": " + err.Error())
			} else {
				logger.Info("Deleted old local backup: " + f.Path)
			}
		}
		return nil
	}

	if params.Rotation.Keep.Daily > 0 {
		if err := cleanupDir("Daily", params.Rotation.Keep.Daily, "daily"); err != nil {
			return err
		}
	}
	if params.Rotation.Keep.Weekly > 0 {
		if err := cleanupDir("Weekly", params.Rotation.Keep.Weekly, "weekly"); err != nil {
			return err
		}
	}
	if params.Rotation.Keep.Monthly > 0 {
		if err := cleanupDir("Monthly", params.Rotation.Keep.Monthly, "monthly"); err != nil {
			return err
		}
	}

	return nil
}
